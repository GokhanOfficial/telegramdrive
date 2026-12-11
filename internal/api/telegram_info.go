package api

import (
	"database/sql"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

type telegramPart struct {
	No      int    `json:"no"`
	Total   int    `json:"total"`
	Name    string `json:"file_name"`
	Size    int64  `json:"size"`
	Stored  int64  `json:"stored_size"`
	Channel struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		TelegramID int64  `json:"telegram_id"`
	} `json:"channel"`
	Message  int         `json:"message_id"`
	Account  *accountRef `json:"account"`
	Caption  string      `json:"caption"`
	Pending  bool        `json:"caption_pending"`
	PostedAt time.Time   `json:"posted_at"`
	EditedAt *time.Time  `json:"edited_at"`
}

func (s *server) nodeTelegram(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid node ID")
		return
	}
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	n, err := s.activeNode(ctx, s.db, owner, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	if n.Kind == "dir" {
		failed(w, r, sql.ErrNoRows)
		return
	}
	parent, _ := strconv.ParseInt(*n.Parent, 10, 64)
	if _, _, err := s.ancestors(ctx, s.db, owner, parent); err != nil {
		failed(w, r, err)
		return
	}
	parts, err := s.downloadParts(ctx, id)
	if err != nil {
		failed(w, r, err)
		return
	}
	out := make([]telegramPart, 0, len(parts))
	for i, p := range parts {
		t := telegramPart{No: i + 1, Total: len(parts), Size: p.size, Stored: p.stored, Message: p.ref.MessageID}
		t.Channel.ID, t.Channel.TelegramID = strconv.FormatInt(p.channelID, 10), p.ref.Channel
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT c.title, p.caption_rev_applied < n.caption_rev
			FROM channels c JOIN file_parts p ON p.channel_id = c.id
			JOIN nodes n ON n.id=p.node_id WHERE p.node_id = ? AND p.part_no = ?`), id, i+1).
			Scan(&t.Channel.Title, &t.Pending)
		if err != nil {
			failed(w, r, err)
			return
		}
		t.Account, err = s.partAccount(ctx, owner, uploadPart{Account: p.account})
		if err != nil {
			failed(w, r, err)
			return
		}
		err = s.withChannelAccount(ctx, p.channelID, p.account, true, func(account tg.AccountID) error {
			messages, err := s.storage.GetMessages(ctx, account, p.ref.Channel, []int{p.ref.MessageID})
			if err != nil {
				return err
			}
			if len(messages) != 1 || !messages[0].HasDocument {
				return tg.ErrNotFound
			}
			message := messages[0]
			t.Name, t.Caption, t.PostedAt, t.EditedAt = message.FileName, message.Caption, message.Date.UTC(), message.EditedAt
			if t.Account == nil {
				t.Account, err = s.partAccount(ctx, owner, uploadPart{Account: new(int64(account))})
			}
			return err
		})
		if err != nil {
			telegramProblem(w, err)
			return
		}
		out = append(out, t)
	}
	respond(w, http.StatusOK, map[string]any{"node_id": n.ID, "parts": out})
}
