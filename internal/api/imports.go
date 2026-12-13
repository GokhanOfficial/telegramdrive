package api

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type importCounts struct {
	Total     int `json:"total"`
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
}

type importSession struct {
	ID          int64        `json:"id,string"`
	Mode        string       `json:"mode"`
	Account     int64        `json:"account_id,string"`
	BotUsername string       `json:"bot_username"`
	Parent      int64        `json:"target_parent_id,string"`
	Path        string       `json:"target_path"`
	Encrypt     bool         `json:"encrypt"`
	Title       string       `json:"source_chat_title"`
	State       string       `json:"state"`
	Expires     *time.Time   `json:"expires_at"`
	LastError   string       `json:"last_error"`
	Created     time.Time    `json:"created_at"`
	Updated     time.Time    `json:"updated_at"`
	Counts      importCounts `json:"counts"`
	root        bool
}

type importItem struct {
	ID       int64  `json:"id,string"`
	Session  int64  `json:"session_id,string"`
	Message  int64  `json:"source_message_id,string"`
	Filename string `json:"filename"`
	MIME     string `json:"mime"`
	Size     int64  `json:"size"`
	State    string `json:"state"`
	Node     *int64 `json:"node_id,string"`
	Error    string `json:"error"`
}

func (s *server) importSources(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	enabled, locked, err := s.vaultStatus(ctx)
	if err != nil {
		failed(w, r, err)
		return
	}
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT id,kind,label,COALESCE(telegram_username,'') FROM accounts
 WHERE owner_user_id=? AND enabled=TRUE ORDER BY id`), owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	type source struct {
		ID       int64  `json:"id,string"`
		Label    string `json:"label"`
		Username string `json:"username"`
	}
	bots, accounts := []source{}, []source{}
	for rows.Next() {
		var a source
		var kind string
		if err := rows.Scan(&a.ID, &kind, &a.Label, &a.Username); err != nil {
			failed(w, r, err)
			return
		}
		if kind == "bot" {
			bots = append(bots, a)
		} else {
			accounts = append(accounts, a)
		}
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"encryption_enabled": enabled, "vault_locked": locked, "bots": bots, "accounts": accounts})
}

func (s *server) checkImportAccount(ctx context.Context, q queryer, owner, account int64, kind string) error {
	var id int64
	return q.QueryRowContext(ctx, s.db.Rebind(`SELECT id FROM accounts WHERE id=? AND owner_user_id=? AND kind=? AND enabled=TRUE`), account, owner, kind).Scan(&id)
}

func (s *server) browseImport(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	account, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || account <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid account ID")
		return
	}
	if err := s.checkImportAccount(ctx, s.db, owner, account, "user"); err != nil {
		failed(w, r, err)
		return
	}
	storage, ok := s.storage.(tg.ImportStorage)
	if !ok {
		problem(w, http.StatusNotImplemented, "unsupported", "Telegram imports are unavailable")
		return
	}
	q := r.URL.Query()
	limit := 50
	if q.Has("limit") {
		limit, err = strconv.Atoi(q.Get("limit"))
	}
	if err != nil || limit < 1 || limit > 100 {
		problem(w, http.StatusBadRequest, "invalid_limit", "Expected a limit between 1 and 100")
		return
	}
	if r.PathValue("chatId") == "" {
		dialogs, err := storage.ListDialogs(ctx, tg.AccountID(account), limit)
		if err != nil {
			telegramProblem(w, err)
			return
		}
		result := make([]map[string]any, 0, len(dialogs))
		for _, d := range dialogs {
			result = append(result, map[string]any{"chat_id": strconv.FormatInt(d.ChatID, 10), "access_hash": strconv.FormatInt(d.AccessHash, 10), "kind": d.Kind, "title": d.Title, "username": d.Username})
		}
		respond(w, http.StatusOK, map[string]any{"dialogs": result})
		return
	}
	chat, err := strconv.ParseInt(r.PathValue("chatId"), 10, 64)
	var hash, offset int64
	if err == nil && q.Has("access_hash") {
		hash, err = strconv.ParseInt(q.Get("access_hash"), 10, 64)
	}
	if err == nil && q.Has("offset_id") {
		offset, err = strconv.ParseInt(q.Get("offset_id"), 10, 32)
	}
	if err != nil || chat == 0 || offset < 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid chat, access hash or offset")
		return
	}
	files, err := storage.ListChatFiles(ctx, tg.AccountID(account), chat, hash, offset, limit)
	if err != nil {
		telegramProblem(w, err)
		return
	}
	result := make([]map[string]any, 0, len(files))
	for _, f := range files {
		result = append(result, map[string]any{"message_id": strconv.FormatInt(f.MessageID, 10), "chat_id": strconv.FormatInt(f.ChatID, 10), "access_hash": strconv.FormatInt(f.AccessHash, 10), "filename": f.Filename, "mime": f.MIME, "size": f.Size, "date": time.Unix(f.Date, 0).UTC()})
	}
	respond(w, http.StatusOK, map[string]any{"files": result})
}

type importRequest struct {
	Account int64  `json:"account_id,string"`
	Parent  *int64 `json:"target_parent_id,string"`
	Encrypt *bool  `json:"encrypt"`
	Chat    int64  `json:"chat_id,string"`
	Hash    int64  `json:"access_hash,string"`
	Title   string `json:"chat_title"`
	Files   []struct {
		Message  int64  `json:"message_id,string"`
		Filename string `json:"filename"`
		MIME     string `json:"mime"`
		Size     int64  `json:"size"`
	} `json:"files"`
}

func validImportFile(f tg.ImportFile) bool {
	return f.ChatID != 0 && f.MessageID > 0 && f.MessageID <= math.MaxInt32 && f.Size > 0 && f.Size <= int64(tg.PremiumMaxPieces)*tg.PieceSize && caption.ValidateName(f.Filename) == nil && len(f.MIME) <= 255 && !strings.ContainsAny(f.MIME, "\r\n\x00")
}

func (s *server) startImport(mode string) sessionHandler {
	return func(w http.ResponseWriter, r *http.Request, u user, _ string) {
		var body importRequest
		if !decodeLimited(w, r, &body, 512<<10) {
			return
		}
		if body.Account <= 0 || body.Parent == nil || *body.Parent < 0 || len(body.Title) > 1024 || strings.ContainsRune(body.Title, 0) ||
			(mode == "account" && (body.Chat == 0 || len(body.Files) < 1 || len(body.Files) > 200)) ||
			(mode == "bot" && (len(body.Files) != 0 || body.Chat != 0 || body.Title != "" || body.Hash != 0)) {
			problem(w, http.StatusBadRequest, "invalid_import", "Invalid import source, destination or selection")
			return
		}
		files := make([]tg.ImportFile, 0, len(body.Files))
		for _, item := range body.Files {
			f := tg.ImportFile{ChatID: body.Chat, AccessHash: body.Hash, MessageID: item.Message, Filename: item.Filename, MIME: item.MIME, Size: item.Size}
			if !validImportFile(f) {
				problem(w, http.StatusBadRequest, "invalid_import", "Invalid file metadata")
				return
			}
			files = append(files, f)
		}
		ctx := r.Context()
		owner, _ := strconv.ParseInt(u.ID, 10, 64)
		storage, ok := s.storage.(tg.ImportStorage)
		if !ok {
			problem(w, http.StatusNotImplemented, "unsupported", "Telegram imports are unavailable")
			return
		}
		enabled, _, err := s.vaultStatus(ctx)
		if err != nil {
			failed(w, r, err)
			return
		}
		encrypt := enabled
		if body.Encrypt != nil {
			encrypt = *body.Encrypt
		}
		if encrypt && !enabled {
			problem(w, http.StatusConflict, "encryption_disabled", "Configure drive encryption first")
			return
		}
		kind, state := "user", "queued"
		var expires *time.Time
		now := time.Now().UTC()
		if mode == "bot" {
			kind, state = "bot", "listening"
			if err := s.checkImportAccount(ctx, s.db, owner, body.Account, kind); err != nil {
				failed(w, r, err)
				return
			}
			if _, _, err := s.ancestors(ctx, s.db, owner, *body.Parent); err != nil {
				failed(w, r, err)
				return
			}
			// Connect the bot before returning its listening window to the client.
			if _, err := storage.PollBotInbox(ctx, tg.AccountID(body.Account), now.Unix()); err != nil {
				telegramProblem(w, err)
				return
			}
			until := now.Add(5 * time.Minute)
			expires = &until
		}
		var id int64
		var session importSession
		err = s.db.InTx(ctx, func(tx *sql.Tx) error {
			if err := s.lockTree(ctx, tx, owner); err != nil {
				return err
			}
			if err := s.checkImportAccount(ctx, tx, owner, body.Account, kind); err != nil {
				return err
			}
			if _, _, err := s.ancestors(ctx, tx, owner, *body.Parent); err != nil {
				return err
			}
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO import_sessions
 (user_id,mode,account_id,target_parent_id,target_is_root,encrypt,source_chat_id,source_chat_title,state,expires_at,created_at,updated_at)
 VALUES (?,?,?,NULLIF(CAST(? AS BIGINT),0),?,?,NULLIF(CAST(? AS BIGINT),0),?,?,?,?,?) RETURNING id`),
				owner, mode, body.Account, *body.Parent, *body.Parent == 0, encrypt, body.Chat, body.Title, state, expires, now, now).Scan(&id); err != nil {
				return err
			}
			if err := s.queueImportFiles(ctx, tx, owner, id, files); err != nil {
				return err
			}
			session, err = s.loadImport(ctx, tx, owner, id)
			return err
		})
		if err != nil {
			failed(w, r, err)
			return
		}
		respond(w, http.StatusCreated, session)
	}
}

const importSelect = `SELECT s.id,s.mode,s.account_id,CASE WHEN s.mode='bot' THEN COALESCE(a.telegram_username,'') ELSE '' END,
 COALESCE(s.target_parent_id,0),s.target_is_root,s.encrypt,s.source_chat_title,s.state,s.expires_at,s.last_error,s.created_at,s.updated_at,
 COUNT(i.id),COUNT(CASE WHEN i.state='queued' THEN 1 END),COUNT(CASE WHEN i.state='running' THEN 1 END),
 COUNT(CASE WHEN i.state='completed' THEN 1 END),COUNT(CASE WHEN i.state='failed' THEN 1 END)
 FROM import_sessions s JOIN accounts a ON a.id=s.account_id AND a.owner_user_id=s.user_id
 LEFT JOIN import_items i ON i.session_id=s.id AND i.user_id=s.user_id WHERE s.user_id=? `
const importGroup = ` GROUP BY s.id,a.telegram_username `

func scanImport(row interface{ Scan(...any) error }) (importSession, error) {
	var v importSession
	c := &v.Counts
	err := row.Scan(&v.ID, &v.Mode, &v.Account, &v.BotUsername, &v.Parent, &v.root, &v.Encrypt, &v.Title, &v.State, &v.Expires, &v.LastError, &v.Created, &v.Updated, &c.Total, &c.Queued, &c.Running, &c.Completed, &c.Failed)
	return v, err
}

func (s *server) resolveImportPath(ctx context.Context, q queryer, owner int64, v *importSession) error {
	if v.Parent == 0 {
		if v.root {
			v.Path = "/"
		}
		return nil
	}
	_, path, err := s.ancestors(ctx, q, owner, v.Parent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	v.Path = path
	return err
}

func (s *server) loadImport(ctx context.Context, q queryer, owner, id int64) (importSession, error) {
	v, err := scanImport(q.QueryRowContext(ctx, s.db.Rebind(importSelect+" AND s.id=?"+importGroup), owner, id))
	if err == nil {
		err = s.resolveImportPath(ctx, q, owner, &v)
	}
	return v, err
}

func (s *server) listImports(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(importSelect+importGroup+"ORDER BY s.created_at DESC,s.id DESC LIMIT 50"), owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	sessions := []importSession{}
	for rows.Next() {
		v, err := scanImport(rows)
		if err != nil {
			failed(w, r, err)
			return
		}
		sessions = append(sessions, v)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	for i := range sessions {
		if err := s.resolveImportPath(ctx, s.db, owner, &sessions[i]); err != nil {
			failed(w, r, err)
			return
		}
	}
	respond(w, http.StatusOK, map[string]any{"sessions": sessions})
}

func (s *server) importDetail(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(u.ID, 10, 64)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid import ID")
		return
	}
	session, err := s.loadImport(ctx, s.db, owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	if r.Method == http.MethodPost {
		if session.State != "listening" && session.State != "queued" {
			problem(w, http.StatusConflict, "import_active", "Only listening or queued imports can be cancelled")
			return
		}
		now := time.Now().UTC()
		err = s.db.InTx(ctx, func(tx *sql.Tx) error {
			if err := tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE import_sessions SET state='cancelled',updated_at=? WHERE id=? AND user_id=? AND state IN ('listening','queued') RETURNING id`), now, id, owner).Scan(&id); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, s.db.Rebind(`UPDATE import_items SET state='skipped',updated_at=? WHERE session_id=? AND user_id=? AND state='queued'`), now, id, owner)
			return err
		})
		if errors.Is(err, sql.ErrNoRows) {
			problem(w, http.StatusConflict, "import_active", "Import state changed")
			return
		}
		if err == nil {
			session, err = s.loadImport(ctx, s.db, owner, id)
		}
		if err != nil {
			failed(w, r, err)
			return
		}
		respond(w, http.StatusOK, session)
		return
	}
	if session.State == "listening" {
		if err := s.pollImport(ctx, owner, id); err != nil {
			failed(w, r, err)
			return
		}
		session, err = s.loadImport(ctx, s.db, owner, id)
		if err != nil {
			failed(w, r, err)
			return
		}
	}
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT id,session_id,source_message_id,filename,mime,size,state,node_id,error FROM import_items WHERE session_id=? AND user_id=? ORDER BY id`), id, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	items := []importItem{}
	for rows.Next() {
		var i importItem
		if err := rows.Scan(&i.ID, &i.Session, &i.Message, &i.Filename, &i.MIME, &i.Size, &i.State, &i.Node, &i.Error); err != nil {
			failed(w, r, err)
			return
		}
		items = append(items, i)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"session": session, "items": items})
}
