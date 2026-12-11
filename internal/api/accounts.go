package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	tdtg "github.com/gotd/td/tg"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

type accountStatus struct {
	ID                 string     `json:"id"`
	Kind               string     `json:"kind"`
	Label              string     `json:"label"`
	Username           *string    `json:"username"`
	Premium            bool       `json:"premium"`
	Enabled            bool       `json:"enabled"`
	PausedUntil        *time.Time `json:"paused_until"`
	UsedToday          int64      `json:"used_today"`
	DailyQuota         int64      `json:"daily_quota"`
	ActiveParts        int        `json:"active_parts"`
	ChannelsAccessible int        `json:"channels_accessible"`
	ChannelsTotal      int        `json:"channels_total"`
	HasCustomAPI       bool       `json:"has_custom_api_credentials"`
	CustomAppID        *int       `json:"custom_app_id,omitempty"`
}

type channelRef struct {
	ID         string `json:"id"`
	TelegramID int64  `json:"telegram_id"`
	Title      string `json:"title"`
}

type adminAccount struct {
	accountStatus
	TelegramID         *int64       `json:"telegram_id"`
	RPS                float64      `json:"rps"`
	MaxConcurrentParts int          `json:"max_concurrent_parts"`
	LastError          *string      `json:"last_error"`
	Created            time.Time    `json:"created_at"`
	MissingChannels    []channelRef `json:"missing_channels"`
	OwnerUserID        string       `json:"owner_user_id"`
	OwnerUsername      string       `json:"owner_username"`
}

type accountChannelRef struct {
	id  int64
	ref channelRef
}

type accountChannelSnapshot struct {
	usernames    map[int64]*string
	customAppIDs map[int64]int
	channels     map[int64][]accountChannelRef
	grants       map[int64]map[int64]bool
}

func (s *server) loadAccountChannelSnapshot(ctx context.Context, ownerFilter int64) (accountChannelSnapshot, error) {
	snap := accountChannelSnapshot{
		usernames:    make(map[int64]*string),
		customAppIDs: make(map[int64]int),
		channels:     make(map[int64][]accountChannelRef),
		grants:       make(map[int64]map[int64]bool),
	}
	uRows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT id, telegram_username, session_enc FROM accounts WHERE (? OR owner_user_id = ?)`), ownerFilter == 0, ownerFilter)
	if err != nil {
		return snap, err
	}
	defer uRows.Close()
	for uRows.Next() {
		var id int64
		var uname *string
		var sealed []byte
		if err := uRows.Scan(&id, &uname, &sealed); err != nil {
			return snap, err
		}
		if creds, err := s.credentials.open(sealed); err == nil {
			clear(creds.Session)
			if creds.AppID > 0 && creds.AppHash != "" {
				snap.customAppIDs[id] = creds.AppID
			}
		}
		snap.usernames[id] = uname
	}
	if err := uRows.Err(); err != nil {
		return snap, err
	}

	cRows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT id, telegram_id, title, COALESCE(owner_user_id, 0)
		FROM channels WHERE active = TRUE AND (? OR owner_user_id = ?) ORDER BY id`), ownerFilter == 0, ownerFilter)
	if err != nil {
		return snap, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var ch accountChannelRef
		var owner int64
		if err := cRows.Scan(&ch.id, &ch.ref.TelegramID, &ch.ref.Title, &owner); err != nil {
			return snap, err
		}
		if owner == 0 {
			continue
		}
		ch.ref.ID = strconv.FormatInt(ch.id, 10)
		snap.channels[owner] = append(snap.channels[owner], ch)
	}
	if err := cRows.Err(); err != nil {
		return snap, err
	}
	if len(snap.channels) == 0 {
		return snap, nil
	}

	gRows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT ac.account_id, ac.channel_id FROM account_channels ac
		JOIN channels c ON c.id = ac.channel_id JOIN accounts a ON a.id = ac.account_id
		WHERE ac.is_admin = TRUE AND c.active = TRUE AND a.owner_user_id = c.owner_user_id
		AND (? OR c.owner_user_id = ?)`), ownerFilter == 0, ownerFilter)
	if err != nil {
		return snap, err
	}
	defer gRows.Close()
	for gRows.Next() {
		var acctID, chID int64
		if err := gRows.Scan(&acctID, &chID); err != nil {
			return snap, err
		}
		if snap.grants[acctID] == nil {
			snap.grants[acctID] = make(map[int64]bool)
		}
		snap.grants[acctID][chID] = true
	}
	return snap, gRows.Err()
}

func (snap accountChannelSnapshot) apply(id, owner int64, st *accountStatus) []channelRef {
	st.Username = snap.usernames[id]
	if appID, ok := snap.customAppIDs[id]; ok {
		st.HasCustomAPI, st.CustomAppID = true, &appID
	}
	channels := snap.channels[owner]
	st.ChannelsTotal = len(channels)
	missing := make([]channelRef, 0)
	accessible := 0
	granted := snap.grants[id]
	for _, ch := range channels {
		if granted[ch.id] {
			accessible++
		} else {
			missing = append(missing, ch.ref)
		}
	}
	st.ChannelsAccessible = accessible
	return missing
}

func (s *server) accountView(a accounts.AccountStatus) accountStatus {
	s.activeMu.Lock()
	active := s.activeParts[a.ID]
	s.activeMu.Unlock()
	result := accountStatus{ActiveParts: active, ID: strconv.FormatInt(a.ID, 10), Kind: a.Kind, Label: a.Label, Premium: a.Premium,
		Enabled: a.Enabled, UsedToday: a.UsedToday, DailyQuota: a.DailyQuota}
	if !a.PausedUntil.IsZero() {
		result.PausedUntil = &a.PausedUntil
	}
	return result
}

func (s *server) accountStatus(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	ctx := r.Context()
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	list, err := s.accounts.ListOwned(ctx, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	snap, err := s.loadAccountChannelSnapshot(ctx, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	result := make([]accountStatus, 0, len(list))
	for _, entry := range list {
		view := s.accountView(entry)
		snap.apply(entry.ID, owner, &view)
		result = append(result, view)
	}
	respond(w, http.StatusOK, map[string]any{"accounts": result, "server_api_configured": s.serverAPIConfigured()})
}

func (s *server) adminAccount(ctx context.Context, data accounts.AccountStatus, snap accountChannelSnapshot) (adminAccount, error) {
	result := adminAccount{accountStatus: s.accountView(data)}
	result.MissingChannels = snap.apply(data.ID, data.OwnerUserID, &result.accountStatus)
	if data.OwnerUserID != 0 {
		result.OwnerUserID = strconv.FormatInt(data.OwnerUserID, 10)
	}
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT a.telegram_id, COALESCE(a.rps, 25),
		a.max_concurrent_parts, a.last_error, a.created_at, COALESCE(u.username, '')
		FROM accounts a LEFT JOIN users u ON u.id = a.owner_user_id WHERE a.id = ?`), data.ID).
		Scan(&result.TelegramID, &result.RPS, &result.MaxConcurrentParts, &result.LastError,
			&result.Created, &result.OwnerUsername)
	return result, err
}

func (s *server) adminAccounts(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	list, err := s.accounts.ListOwned(ctx, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	snap, err := s.loadAccountChannelSnapshot(ctx, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	result := make([]adminAccount, 0, len(list))
	for _, entry := range list {
		account, err := s.adminAccount(ctx, entry, snap)
		if err != nil {
			failed(w, r, err)
			return
		}
		result = append(result, account)
	}
	respond(w, http.StatusOK, map[string]any{"accounts": result, "server_api_configured": s.serverAPIConfigured()})
}

func (s *server) writeAccount(w http.ResponseWriter, r *http.Request, status int, id int64) {
	ctx := r.Context()
	list, err := s.accounts.List(ctx)
	if err != nil {
		failed(w, r, err)
		return
	}
	for _, entry := range list {
		if entry.ID != id {
			continue
		}
		snap, err := s.loadAccountChannelSnapshot(ctx, entry.OwnerUserID)
		if err != nil {
			failed(w, r, err)
			return
		}
		account, err := s.adminAccount(ctx, entry, snap)
		if err != nil {
			failed(w, r, err)
			return
		}
		respond(w, status, account)
		return
	}
	failed(w, r, sql.ErrNoRows)
}

func (s *server) addAccount(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Kind    string `json:"kind"`
		Label   string `json:"label"`
		Token   string `json:"token"`
		Session string `json:"session_string"`
		Owner   string `json:"owner_user_id"`
		telegramAPIInput
	}
	if !decode(w, r, &body) {
		return
	}
	if len(body.Label) > 128 || (body.Kind != "bot" && body.Kind != "user") ||
		(body.Kind == "bot" && (body.Token == "" || body.Session != "" || len(body.Token) > 256)) ||
		(body.Kind == "user" && (body.Token != "" || body.Session == "")) {
		problem(w, http.StatusBadRequest, "invalid_account", "Provide a bot token or a user session")
		return
	}
	appID, appHash, ok := s.validateTelegramAPI(w, body.telegramAPIInput)
	if !ok {
		return
	}
	owner, ok := s.accountOwner(w, r, u, body.Owner)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	creds := storedCredential{BotToken: body.Token, AppID: appID, AppHash: appHash}
	var fingerprint string
	if body.Kind == "user" {
		var err error
		creds.Session, fingerprint, err = gotd.ImportUserSession(ctx, body.Session)
		if err != nil {
			problem(w, http.StatusBadRequest, "invalid_session", "Invalid Telegram user session")
			return
		}
		defer clear(creds.Session)
	} else {
		fingerprint = fmt.Sprintf("%x", sha256.Sum256([]byte(body.Token)))
	}
	var duplicate bool
	if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT EXISTS (SELECT 1 FROM accounts WHERE credential_fingerprint = ?)"),
		fingerprint).Scan(&duplicate); err != nil {
		failed(w, r, err)
		return
	}
	if duplicate {
		problem(w, http.StatusConflict, "account_exists", "Telegram account is already registered")
		return
	}
	var info tg.SelfInfo
	var sealed []byte
	var err error
	if s.config.Telegram.Backend == "fake" && body.Kind == "bot" {
		hash := sha256.Sum256([]byte(body.Token))
		id := tg.AccountID(binary.BigEndian.Uint64(hash[:8]) >> 1)
		info, err = s.storage.Self(ctx, id)
		if err == nil {
			sealed, err = s.credentials.seal(creds)
		}
	} else {
		info, sealed, err = s.probeAccount(ctx, creds)
	}
	if err != nil {
		telegramProblem(w, err)
		return
	}
	if (body.Kind == "bot" && !info.Bot) || (body.Kind == "user" && (info.Bot || !info.Premium)) {
		problem(w, http.StatusBadRequest, "ineligible_account", "User sessions must have active Telegram Premium")
		return
	}
	s.persistAccount(w, r, owner, body.Kind, body.Label, fingerprint, sealed, info)
}

func (s *server) persistAccount(w http.ResponseWriter, r *http.Request, owner int64, kind, label, fingerprint string, sealed []byte, info tg.SelfInfo) {
	ctx := r.Context()
	if label == "" {
		label = info.Username
	}
	var id int64
	err := s.db.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO accounts
		(kind, label, session_enc, is_premium, telegram_id, telegram_username, created_at, credential_fingerprint, owner_user_id)
		VALUES (?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?) ON CONFLICT DO NOTHING RETURNING id`),
		kind, label, sealed, info.Premium, info.ID, info.Username, time.Now().UTC(), fingerprint, owner).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		problem(w, http.StatusConflict, "account_exists", "Telegram account is already registered")
		return
	}
	if err != nil {
		failed(w, r, err)
		return
	}
	syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	_, _ = s.syncChannelAccess(syncCtx, owner, id, 0)
	cancel()
	s.writeAccount(w, r, http.StatusCreated, id)
}

func (s *server) probeAccount(ctx context.Context, creds storedCredential) (tg.SelfInfo, []byte, error) {
	c := s.credentials
	id := tg.AccountID(-c.nextProbe.Add(1))
	c.mu.Lock()
	c.probes[id] = creds
	c.mu.Unlock()
	defer func() {
		s.forget(id)
		c.mu.Lock()
		delete(c.probes, id)
		c.mu.Unlock()
	}()
	info, err := s.storage.Self(ctx, id)
	if err != nil {
		return info, nil, err
	}
	c.mu.Lock()
	creds = c.probes[id]
	c.mu.Unlock()
	sealed, err := c.seal(creds)
	return info, sealed, err
}

func telegramProblem(w http.ResponseWriter, err error) {
	var flood tg.FloodWait
	switch {
	case tdtg.IsAPIIDInvalid(err), tdtg.IsConnectionAPIIDInvalid(err):
		invalidTelegramAPI(w)
	case errors.As(err, &flood):
		w.Header().Set("Retry-After", strconv.Itoa(flood.Seconds))
		problem(w, http.StatusTooManyRequests, "flood_wait", "Telegram requested a pause")
	case errors.Is(err, tg.ErrForbidden), errors.Is(err, tg.ErrAuthRevoked):
		problem(w, http.StatusForbidden, "telegram_forbidden", "Telegram rejected access")
	default:
		problem(w, http.StatusBadGateway, "telegram_error", "Telegram operation did not complete")
	}
}

func (s *server) updateAccount(w http.ResponseWriter, r *http.Request, u user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid account ID")
		return
	}
	var body struct {
		Label    *string  `json:"label"`
		Enabled  *bool    `json:"enabled"`
		Quota    *int64   `json:"daily_quota"`
		Rate     *float64 `json:"rps"`
		Parts    *int     `json:"max_concurrent_parts"`
		ClearAPI bool     `json:"clear_api_credentials"`
		telegramAPIInput
	}
	if !decode(w, r, &body) {
		return
	}
	if (body.Quota != nil && *body.Quota < 1) || (body.Label != nil && len(*body.Label) > 128) || (body.Rate != nil && (*body.Rate < 1 || *body.Rate > 100)) ||
		(body.Parts != nil && (*body.Parts < 1 || *body.Parts > 8)) {
		problem(w, http.StatusBadRequest, "invalid_account", "Invalid account label, quota, rate or part limit")
		return
	}
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	if owner != 0 {
		if err := s.checkStorageOwnership(r, owner, id, 0); err != nil {
			failed(w, r, err)
			return
		}
	}
	replaceAPI := body.AppID != nil || body.AppHash != nil
	if body.ClearAPI && replaceAPI {
		invalidTelegramAPI(w)
		return
	}
	var appID int
	var appHash string
	if replaceAPI {
		var ok bool
		appID, appHash, ok = s.validateTelegramAPI(w, body.telegramAPIInput)
		if !ok {
			return
		}
	}
	changeAPI := replaceAPI || body.ClearAPI
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		var sealed []byte
		if changeAPI {
			query := "SELECT session_enc FROM accounts WHERE id = ? AND (? OR owner_user_id = ?)"
			if s.db.Dialect == db.Postgres {
				query += " FOR NO KEY UPDATE"
			}
			if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id, owner == 0, owner).Scan(&sealed); err != nil {
				return err
			}
			creds, err := s.credentials.open(sealed)
			if err != nil {
				return err
			}
			creds.AppID, creds.AppHash = appID, appHash
			defer clear(creds.Session)
			sealed, err = s.credentials.seal(creds)
			if err != nil {
				return err
			}
		}
		var updated int64
		return tx.QueryRowContext(ctx, s.db.Rebind(`UPDATE accounts SET label = COALESCE(?, label),
			enabled = COALESCE(?, enabled), daily_quota_bytes = COALESCE(?, daily_quota_bytes), rps = COALESCE(?,rps),
			max_concurrent_parts = COALESCE(?,max_concurrent_parts), session_enc = COALESCE(?,session_enc)
			WHERE id = ? AND (? OR owner_user_id = ?) RETURNING id`),
			body.Label, body.Enabled, body.Quota, body.Rate, body.Parts, sealed, id, owner == 0, owner).Scan(&updated)
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	if changeAPI || body.Enabled != nil || body.Rate != nil {
		s.forget(tg.AccountID(id))
	}
	s.writeAccount(w, r, http.StatusOK, id)
}

func (s *server) removeAccount(w http.ResponseWriter, r *http.Request, u user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid account ID")
		return
	}
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	var denied bool
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT id FROM accounts WHERE id = ? AND (? OR owner_user_id = ?)"
		if s.db.Dialect == db.Postgres {
			query += " FOR UPDATE"
		}
		var locked int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id, owner == 0, owner).Scan(&locked); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (
			SELECT 1 FROM upload_parts p JOIN upload_sessions u ON u.id=p.upload_id
			WHERE p.account_id=? AND u.state='uploading' AND u.expires_at>?
			UNION ALL SELECT 1 FROM account_channels ac
			JOIN channels c ON c.id=ac.channel_id JOIN accounts own ON own.id=ac.account_id AND own.owner_user_id=c.owner_user_id
			WHERE ac.account_id=? AND
			(EXISTS (SELECT 1 FROM file_parts p WHERE p.channel_id=ac.channel_id) OR
			 c.vault_message_id IS NOT NULL)
			AND NOT EXISTS (SELECT 1 FROM account_channels other JOIN accounts a ON a.id=other.account_id
				WHERE other.channel_id=ac.channel_id AND other.account_id<>ac.account_id AND a.owner_user_id=c.owner_user_id
				AND a.enabled=TRUE AND (a.kind='bot' OR (own.kind='user' AND a.is_premium)) AND other.is_admin=TRUE)
			)`), id, time.Now().UTC(), id).Scan(&denied); err != nil {
			return err
		}
		if denied {
			return nil
		}
		var deleted int64
		return tx.QueryRowContext(ctx, s.db.Rebind("DELETE FROM accounts WHERE id = ? RETURNING id"), id).Scan(&deleted)
	})
	if err != nil {
		failed(w, r, err)
		return
	}
	if denied {
		problem(w, http.StatusConflict, "account_in_use", "An active upload or storage channel still depends on this account")
		return
	}
	s.forget(tg.AccountID(id))
	w.WriteHeader(http.StatusNoContent)
}
