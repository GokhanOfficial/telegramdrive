package api

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
)

// protocolDrive binds path operations to the authenticated owner. Adapters
// supply decoded, validated path components relative to that owner's root.
type protocolDrive struct {
	s        *server
	owner    int64
	username string
}

var (
	errMissingParent = errors.New("parent collection does not exist")
	errPrecondition  = errors.New("destination already exists or changed")
	errCollection    = errors.New("operation is not supported on a collection")
)

func nodeID(n node) int64 {
	id, _ := strconv.ParseInt(n.ID, 10, 64)
	return id
}

func childFilter(owner, parent int64) (string, []any) {
	const base = " FROM nodes n WHERE n.user_id = ? AND n.trashed_at IS NULL AND n.parent_id "
	if parent == 0 {
		return base + "IS NULL", []any{owner}
	}
	return base + "= ?", []any{owner, parent}
}

func (s *server) childNode(ctx context.Context, q queryer, owner, parent int64, name string) (node, error) {
	filter, args := childFilter(owner, parent)
	return scanNode(q.QueryRowContext(ctx, s.db.Rebind("SELECT "+s.nodeFields()+filter+" AND n.name = ?"), append(args, name)...))
}

func (d protocolDrive) lookup(ctx context.Context, q queryer, path []string) (node, error) {
	n := node{ID: "0", Kind: "dir", Status: "stored"}
	if len(path) == 0 {
		err := q.QueryRowContext(ctx, d.s.db.Rebind("SELECT created_at FROM users WHERE id = ?"), d.owner).Scan(&n.Created)
		n.Modified = n.Created
		return n, err
	}
	for _, name := range path {
		if n.Kind != "dir" {
			return node{}, sql.ErrNoRows
		}
		var err error
		n, err = d.s.childNode(ctx, q, d.owner, nodeID(n), name)
		if err != nil {
			return node{}, err
		}
	}
	return n, nil
}

func (d protocolDrive) parent(ctx context.Context, tx *sql.Tx, path []string) (int64, string, error) {
	if len(path) == 0 {
		return 0, "", errCollection
	}
	n, err := d.lookup(ctx, tx, path[:len(path)-1])
	if errors.Is(err, sql.ErrNoRows) || (err == nil && n.Kind != "dir") {
		return 0, "", errMissingParent
	}
	return nodeID(n), path[len(path)-1], err
}

// writeParent can create implicit directories in the caller's tree transaction.
func (d protocolDrive) writeParent(ctx context.Context, tx *sql.Tx, path []string, create bool) (int64, string, error) {
	return d.createParent(ctx, tx, path, create, nil)
}

// createParent is writeParent that appends the IDs of directories it creates
// to created, when set.
func (d protocolDrive) createParent(ctx context.Context, tx *sql.Tx, path []string, create bool, created *[]int64) (int64, string, error) {
	if !create || len(path) == 0 {
		return d.parent(ctx, tx, path)
	}
	var parent int64
	for _, name := range path[:len(path)-1] {
		n, err := d.s.childNode(ctx, tx, d.owner, parent, name)
		if errors.Is(err, sql.ErrNoRows) {
			var made bool
			n, made, err = d.s.makeDirectory(ctx, tx, d.owner, parent, name, true)
			if err == nil && made && created != nil {
				*created = append(*created, nodeID(n))
			}
		}
		if err != nil {
			return 0, "", err
		}
		if n.Kind != "dir" {
			return 0, "", errMissingParent
		}
		parent = nodeID(n)
	}
	return parent, path[len(path)-1], nil
}

// removeCreatedDirs deletes, deepest first, the directories a failed stream
// created that are still empty and not the parent of a pending upload.
func (d protocolDrive) removeCreatedDirs(ctx context.Context, dirs []int64) error {
	return d.change(ctx, func(tx *sql.Tx) error {
		for i := len(dirs) - 1; i >= 0; i-- {
			if _, err := tx.ExecContext(ctx, d.s.db.Rebind(`DELETE FROM nodes WHERE id = ? AND user_id = ? AND kind = 'dir'
				AND NOT EXISTS (SELECT 1 FROM nodes c WHERE c.parent_id = ?)
				AND NOT EXISTS (SELECT 1 FROM upload_sessions us WHERE us.parent_id = ? AND us.state = 'uploading')`),
				dirs[i], d.owner, dirs[i], dirs[i]); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d protocolDrive) walkChildren(ctx context.Context, parent int64, visit func(node) error) error {
	// Read in bounded batches and release SQL resources before writing to
	// the client. IDs provide a stable cursor even during concurrent edits.
	const batch = 200
	filter, args := childFilter(d.owner, parent)
	query := d.s.db.Rebind(`SELECT n.id,n.uid,n.name,n.kind,n.size,COALESCE(n.mime,''),n.created_at,n.modified_at` + filter +
		" AND n.id > ? ORDER BY n.id LIMIT ?")
	for cursor := int64(0); ; {
		rows, err := d.s.db.QueryContext(ctx, query, append(args, cursor, batch)...)
		if err != nil {
			return err
		}
		items := make([]node, 0, batch)
		for rows.Next() {
			var n node
			err := rows.Scan(&n.ID, &n.UID, &n.Name, &n.Kind, &n.Size, &n.MIME, &n.Created, &n.Modified)
			if err != nil {
				rows.Close()
				return err
			}
			items = append(items, n)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, n := range items {
			if err := visit(n); err != nil {
				return err
			}
			cursor = nodeID(n)
		}
		if len(items) < batch {
			return nil
		}
	}
}

func (d protocolDrive) change(ctx context.Context, fn func(*sql.Tx) error) error {
	return d.s.db.InTx(ctx, func(tx *sql.Tx) error {
		if err := d.s.lockTree(ctx, tx, d.owner); err != nil {
			return err
		}
		return fn(tx)
	})
}

func (d protocolDrive) mkdir(ctx context.Context, path []string) error {
	return d.change(ctx, func(tx *sql.Tx) error {
		parent, name, err := d.parent(ctx, tx, path)
		if err != nil {
			return err
		}
		_, _, err = d.s.makeDirectory(ctx, tx, d.owner, parent, name, false)
		return err
	})
}

func (d protocolDrive) remove(ctx context.Context, path []string) error {
	if len(path) == 0 {
		return errCollection
	}
	return d.change(ctx, func(tx *sql.Tx) error {
		n, err := d.lookup(ctx, tx, path)
		if err != nil {
			return err
		}
		return d.s.trashTree(ctx, tx, d.owner, nodeID(n), time.Now().UTC())
	})
}

// destination checks preconditions under the tree lock. The returned ID
// identifies the exact entry that may be replaced.
func (d protocolDrive) destination(ctx context.Context, tx *sql.Tx, parent int64, name string, overwrite bool) (int64, error) {
	n, err := d.s.childNode(ctx, tx, d.owner, parent, name)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !overwrite {
		return 0, errPrecondition
	}
	return nodeID(n), nil
}

func (d protocolDrive) move(ctx context.Context, src, dst []string, overwrite bool) (bool, error) {
	if len(src) == 0 || len(dst) == 0 {
		return false, errCollection
	}
	var replaced bool
	err := d.change(ctx, func(tx *sql.Tx) error {
		n, err := d.lookup(ctx, tx, src)
		if err != nil {
			return err
		}
		parent, name, err := d.parent(ctx, tx, dst)
		if err != nil {
			return err
		}
		if err := distinctPaths(src, dst); err != nil {
			return err
		}
		id, err := d.destination(ctx, tx, parent, name, overwrite)
		if err != nil {
			return err
		}
		if id != 0 {
			if err := d.s.trashTree(ctx, tx, d.owner, id, time.Now().UTC()); err != nil {
				return err
			}
			replaced = true
		}
		_, err = d.s.relocate(ctx, tx, d.owner, nodeID(n), parent, name)
		return err
	})
	return replaced, err
}

// A destination may neither contain the source nor be contained by it.
func distinctPaths(src, dst []string) error {
	for i := range min(len(src), len(dst)) {
		if src[i] != dst[i] {
			return nil
		}
	}
	return errCycle
}

func validateProtocolPath(path []string) error {
	if len(path) == 0 {
		return nil
	}
	size := 0
	for _, name := range path {
		if err := caption.ValidateName(name); err != nil {
			return err
		}
		size += len(name) + 1
	}
	if size > caption.MaxStoredPathLen {
		return caption.ErrPathTooLong
	}
	return nil
}

func (d protocolDrive) copy(ctx context.Context, src, dst []string, overwrite, shallow, s3Object bool) (bool, node, error) {
	if len(src) == 0 || len(dst) == 0 {
		return false, node{}, errCollection
	}
	var result preparedCopies
	var replaced bool
	err := d.change(ctx, func(tx *sql.Tx) error {
		n, err := d.lookup(ctx, tx, src)
		if err != nil {
			return err
		}
		if s3Object && n.Kind != "file" {
			return sql.ErrNoRows
		}
		parent, name, err := d.writeParent(ctx, tx, dst, s3Object)
		if err != nil {
			return err
		}
		if err := distinctPaths(src, dst); err != nil {
			return err
		}
		id, err := d.destination(ctx, tx, parent, name, overwrite)
		if err != nil {
			return err
		}
		options := copyOptions{name: name, shallow: shallow}
		if id != 0 {
			if s3Object {
				dstNode, err := d.s.activeNode(ctx, tx, d.owner, id)
				if err != nil {
					return err
				}
				if dstNode.Kind != "file" {
					return errCollection
				}
			}
			replaced = true
			if n.Kind == "dir" {
				// As in phase 1, collection metadata is committed before
				// the individual Telegram copies. File replacement below
				// keeps the old entry until the copy can be published.
				if err := d.s.trashTree(ctx, tx, d.owner, id, time.Now().UTC()); err != nil {
					return err
				}
			} else {
				options.replace = &id
			}
		}
		return d.s.prepareCopies(ctx, tx, d.owner, parent, []int64{nodeID(n)}, options, &result)
	})
	if err != nil {
		return false, node{}, err
	}
	var copied node
	for _, queued := range result.pending {
		n, err := d.s.completeCopy(ctx, queued.upload)
		if err != nil || n == nil {
			// A client repeats the copy of a single file, and must not find the
			// destination taken by this one. If the source is gone, repeating
			// is futile, but the worker may find the same content elsewhere.
			if len(result.pending) == 1 && queued.top && !errors.Is(err, errCopySourceGone) {
				if err := d.s.dropCopy(ctx, queued.upload); err != nil {
					slog.WarnContext(ctx, "unable to cancel a pending copy", "upload_id", queued.upload.ID)
				}
			}
			return replaced, node{}, errCopyPending
		}
		if queued.top {
			copied = *n
		}
	}
	return replaced, copied, nil
}
