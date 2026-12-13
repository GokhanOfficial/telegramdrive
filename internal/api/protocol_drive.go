package api

import (
	"context"
	"database/sql"
	"errors"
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

func (s *server) childNode(ctx context.Context, q queryer, owner, parent int64, name string) (node, error) {
	return scanNode(q.QueryRowContext(ctx, s.db.Rebind(`SELECT `+nodeFields+` FROM nodes n
		WHERE n.user_id = ? AND COALESCE(n.parent_id, 0) = ? AND n.name = ? AND n.trashed_at IS NULL`),
		owner, parent, name))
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
	if !create || len(path) == 0 {
		return d.parent(ctx, tx, path)
	}
	var parent int64
	for _, name := range path[:len(path)-1] {
		n, err := d.s.childNode(ctx, tx, d.owner, parent, name)
		if errors.Is(err, sql.ErrNoRows) {
			n, _, err = d.s.makeDirectory(ctx, tx, d.owner, parent, name, true)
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

func (d protocolDrive) walkChildren(ctx context.Context, parent int64, visit func(node) error) error {
	// Read in bounded batches and release SQL resources before writing to
	// the client. IDs provide a stable cursor even during concurrent edits.
	const batch = 200
	for cursor := int64(0); ; {
		rows, err := d.s.db.QueryContext(ctx, d.s.db.Rebind(`SELECT `+nodeFields+` FROM nodes n
			WHERE n.user_id = ? AND COALESCE(n.parent_id, 0) = ? AND n.trashed_at IS NULL AND n.id > ?
			ORDER BY n.id LIMIT ?`), d.owner, parent, cursor, batch)
		if err != nil {
			return err
		}
		items := make([]node, 0, batch)
		for rows.Next() {
			n, err := scanNode(rows)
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
			return replaced, node{}, errCopyPending
		}
		if queued.top {
			copied = *n
		}
	}
	return replaced, copied, nil
}
