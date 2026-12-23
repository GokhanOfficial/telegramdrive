package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

type channelAdminChecker interface {
	ChannelAdmin(ctx context.Context, acct tg.AccountID, channel int64) (title string, hash int64, err error)
}

var errChannelInUse = errors.New("channel is used by files or unfinished uploads")

func (s *server) deleteChannel(w http.ResponseWriter, r *http.Request, u user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid channel ID")
		return
	}
	s.vaultMu.Lock()
	defer s.vaultMu.Unlock()
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	err = s.db.InTx(ctx, func(tx *sql.Tx) error {
		// A vault message whose send is unresolved does not hold the channel:
		// like the channel's other messages, it may stay in Telegram.
		query := "SELECT id FROM channels WHERE id = ? AND (? OR owner_user_id = ?)"
		if s.db.Dialect == db.Postgres {
			// Prevent concurrent inserts of references to the channel.
			query += " FOR UPDATE"
		}
		var locked int64
		if err := tx.QueryRowContext(ctx, s.db.Rebind(query), id, owner == 0, owner).Scan(&locked); err != nil {
			return err
		}
		var inUse bool
		if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT
			EXISTS (SELECT 1 FROM file_parts WHERE channel_id = ?) OR
			EXISTS (SELECT 1 FROM upload_parts p JOIN upload_sessions u ON u.id = p.upload_id
				WHERE p.channel_id = ? AND u.state <> 'completed')`), id, id).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return errChannelInUse
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind(`DELETE FROM upload_parts WHERE channel_id = ?
			AND upload_id IN (SELECT id FROM upload_sessions WHERE state = 'completed')`), id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM channels WHERE id = ?"), id)
		return err
	})
	switch {
	case errors.Is(err, errChannelInUse):
		problem(w, http.StatusConflict, "channel_in_use", "Channel is used by files or unfinished uploads")
	case err != nil:
		failed(w, r, err)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// deletePosted runs a query that deletes part rows whose messages are gone
// from the channel. message_count drops by the rows removed, in the same
// transaction: recordPostedPart and recovery counted each of them once, and
// so a repeated run cannot subtract a message twice.
func (s *server) deletePosted(ctx context.Context, channel int64, query string, args ...any) error {
	return s.db.InTx(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, s.db.Rebind(query), args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.db.Rebind(`UPDATE channels SET message_count =
			CASE WHEN message_count > ? THEN message_count - ? ELSE 0 END WHERE id = ?`), n, n, channel)
		return err
	})
}

type channelAccountRef struct {
	ID       string  `json:"id"`
	Label    string  `json:"label"`
	Username *string `json:"username"`
	Kind     string  `json:"kind"`
}

type channel struct {
	ID         string `json:"id"`
	TelegramID int64  `json:"telegram_id"`
	Title      string `json:"title"`
	Owner      struct {
		ID       string `json:"id"`
		Username string `json:"username"`
	} `json:"owner"`
	MessageCount    int64               `json:"message_count"`
	Active          bool                `json:"active"`
	VaultPublished  bool                `json:"vault_published"`
	AdminAccounts   int                 `json:"admin_accounts"`
	MissingAccounts []channelAccountRef `json:"missing_accounts"`
}

const channelSelect = `SELECT c.id, c.telegram_id, c.title, u.id, u.username,
	c.message_count, c.active, c.is_vault_published FROM channels c JOIN users u ON u.id = c.owner_user_id`

func scanChannel(row interface{ Scan(...any) error }) (channel, error) {
	var c channel
	var id, owner int64
	err := row.Scan(&id, &c.TelegramID, &c.Title, &owner, &c.Owner.Username, &c.MessageCount, &c.Active, &c.VaultPublished)
	c.ID, c.Owner.ID = strconv.FormatInt(id, 10), strconv.FormatInt(owner, 10)
	c.MissingAccounts = make([]channelAccountRef, 0)
	return c, err
}

func (s *server) fillChannelAccess(ctx context.Context, list []channel) error {
	if len(list) == 0 {
		return nil
	}
	acctRows, err := s.db.QueryContext(ctx, `SELECT id, label, telegram_username, kind, owner_user_id
		FROM accounts
		WHERE enabled = TRUE AND (kind = 'bot' OR is_premium = TRUE) AND owner_user_id IS NOT NULL
		ORDER BY id`)
	if err != nil {
		return err
	}
	defer acctRows.Close()
	type enabledAcct struct {
		id  int64
		ref channelAccountRef
	}
	accts := make(map[int64][]enabledAcct)
	for acctRows.Next() {
		var a enabledAcct
		var owner int64
		if err := acctRows.Scan(&a.id, &a.ref.Label, &a.ref.Username, &a.ref.Kind, &owner); err != nil {
			return err
		}
		a.ref.ID = strconv.FormatInt(a.id, 10)
		accts[owner] = append(accts[owner], a)
	}
	if err := acctRows.Err(); err != nil {
		return err
	}
	grantRows, err := s.db.QueryContext(ctx, `SELECT ac.channel_id, ac.account_id FROM account_channels ac
		JOIN channels c ON c.id=ac.channel_id JOIN accounts a ON a.id=ac.account_id
		WHERE ac.is_admin = TRUE AND a.owner_user_id=c.owner_user_id`)
	if err != nil {
		return err
	}
	defer grantRows.Close()
	grants := make(map[int64]map[int64]bool)
	for grantRows.Next() {
		var chID, acctID int64
		if err := grantRows.Scan(&chID, &acctID); err != nil {
			return err
		}
		if grants[chID] == nil {
			grants[chID] = make(map[int64]bool)
		}
		grants[chID][acctID] = true
	}
	if err := grantRows.Err(); err != nil {
		return err
	}
	for i := range list {
		chID, _ := strconv.ParseInt(list[i].ID, 10, 64)
		owner, _ := strconv.ParseInt(list[i].Owner.ID, 10, 64)
		adminSet := grants[chID]
		missing := make([]channelAccountRef, 0)
		adminCount := 0
		for _, a := range accts[owner] {
			if adminSet[a.id] {
				adminCount++
			} else {
				missing = append(missing, a.ref)
			}
		}
		list[i].AdminAccounts = adminCount
		list[i].MissingAccounts = missing
	}
	return nil
}

func (s *server) channels(w http.ResponseWriter, r *http.Request, u user, _ string) {
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(channelSelect+" WHERE (? OR c.owner_user_id = ?) ORDER BY c.id"), owner == 0, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	list := make([]channel, 0)
	for rows.Next() {
		c, err := scanChannel(rows)
		if err != nil {
			failed(w, r, err)
			return
		}
		list = append(list, c)
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	if err := s.fillChannelAccess(ctx, list); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"channels": list})
}

func (s *server) addChannel(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		Owner      string `json:"owner_user_id"`
		TelegramID int64  `json:"telegram_id"`
	}
	if !decode(w, r, &body) {
		return
	}
	if storageOwnerFilter(r, u) != 0 {
		body.Owner = u.ID
	}
	owner, err := strconv.ParseInt(body.Owner, 10, 64)
	if err != nil || owner < 1 || body.TelegramID < 0 {
		problem(w, http.StatusBadRequest, "invalid_channel", "Invalid owner or Telegram channel ID")
		return
	}
	result, err := s.provisionChannel(r.Context(), owner, body.TelegramID)
	switch {
	case errors.Is(err, errNoProvisioner):
		problem(w, http.StatusBadRequest, "channel_required", "Supply a channel ID or connect a Premium user session")
	case errors.Is(err, errNoChannelAdmin):
		problem(w, http.StatusBadRequest, "account_required", "A storage account needs administrator access to the channel")
	case errors.Is(err, errProvisionPending):
		problem(w, http.StatusConflict, "channel_provision_pending", "Check Telegram for the previously created channel and register its ID")
	case errors.Is(err, errChannelOwner):
		problem(w, http.StatusConflict, "channel_exists", "Telegram channel is already registered")
	case errors.Is(err, sql.ErrNoRows):
		failed(w, r, err)
	case err != nil:
		telegramProblem(w, err)
	default:
		one := []channel{result}
		if err := s.fillChannelAccess(r.Context(), one); err != nil {
			failed(w, r, err)
			return
		}
		respond(w, http.StatusCreated, one[0])
	}
}

var (
	errNoProvisioner    = errors.New("no Premium channel creator available")
	errProvisionPending = errors.New("a channel creation attempt must be reconciled")
	errNoChannelAdmin   = errors.New("no account has storage rights in this channel")
	errChannelOwner     = errors.New("channel belongs to a different drive user")
)

func (s *server) provisionChannel(ctx context.Context, owner, telegramID int64) (channel, error) {
	u, err := s.userByID(ctx, owner)
	if err != nil {
		return channel{}, err
	}
	if telegramID != 0 {
		var foreign bool
		err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT EXISTS (SELECT 1 FROM channels
			WHERE telegram_id = ? AND (owner_user_id IS NULL OR owner_user_id <> ?))`),
			telegramID, owner).Scan(&foreign)
		if err != nil {
			return channel{}, err
		}
		if foreign {
			return channel{}, errChannelOwner
		}
	}
	all, err := s.accounts.ListOwned(ctx, owner)
	if err != nil {
		return channel{}, err
	}
	peer := tg.Peer{ChannelID: telegramID}
	title := "telegramdrive-" + u.Username
	var creator int64
	if peer.ChannelID == 0 {
		for _, a := range all {
			if a.Enabled && a.Kind == "user" && a.Premium && !a.PausedUntil.After(time.Now()) {
				creator = a.ID
				break
			}
		}
		if creator == 0 {
			return channel{}, errNoProvisioner
		}
		intent := channelIntentKey(owner)
		var inserted string
		if err := s.db.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO settings (key,value_json,updated_at)
			VALUES (?,'true',?) ON CONFLICT (key) DO NOTHING RETURNING key`), intent, time.Now().UTC()).Scan(&inserted); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return channel{}, errProvisionPending
			}
			return channel{}, err
		}
		peer, err = s.storage.CreateChannel(ctx, tg.AccountID(creator), title, "TelegramDrive storage")
		if err != nil {
			if !errors.Is(err, tg.ErrOutcomeUnknown) {
				writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, _ = s.db.ExecContext(writeCtx, s.db.Rebind("DELETE FROM settings WHERE key = ?"), intent)
				if _, paused := pauseEnd(err); paused || errors.Is(err, tg.ErrAuthRevoked) {
					_ = s.router.Report(writeCtx, creator, err)
				}
				cancel()
			}
			return channel{}, err
		}
		title = fmt.Sprintf("%s (%d)", title, peer.ChannelID)
		// Save the new channel immediately, before optional bot invitations.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_, err = s.storeChannel(writeCtx, owner, peer.ChannelID, title, map[int64]int64{creator: 0})
		cancel()
		if err != nil {
			return channel{}, fmt.Errorf("%w: storing new channel metadata", tg.ErrOutcomeUnknown)
		}
		if remote, ok := s.storage.(*gotd.Storage); ok {
			_ = remote.SetChannelTitle(ctx, tg.AccountID(creator), peer.ChannelID, title)
		}
	} else {
		title = fmt.Sprintf("%s (%d)", title, peer.ChannelID)
	}

	grants := make(map[int64]int64)
	if creator != 0 {
		grants[creator] = 0
	}
	var verifyErr error
	for _, a := range all {
		if !a.Enabled || (a.Kind == "user" && !a.Premium) || a.PausedUntil.After(time.Now()) {
			continue
		}
		if creator != 0 && a.ID != creator && a.Kind == "bot" {
			var username *string
			if err := s.db.QueryRowContext(ctx, s.db.Rebind("SELECT telegram_username FROM accounts WHERE id = ?"), a.ID).Scan(&username); err != nil {
				continue
			}
			if username == nil || s.storage.AddAdmin(ctx, tg.AccountID(creator), peer, *username) != nil {
				continue
			}
		}
		if checker, ok := s.storage.(channelAdminChecker); ok {
			name, hash, err := checker.ChannelAdmin(ctx, tg.AccountID(a.ID), peer.ChannelID)
			if err != nil {
				verifyErr = err
				continue
			}
			title, grants[a.ID] = name, hash
		} else {
			grants[a.ID] = 0
		}
	}
	if len(grants) == 0 {
		if verifyErr != nil {
			return channel{}, verifyErr
		}
		return channel{}, errNoChannelAdmin
	}
	return s.storeChannel(ctx, owner, peer.ChannelID, title, grants)
}

func (s *server) storeChannel(ctx context.Context, owner, telegramID int64, title string, grants map[int64]int64) (channel, error) {
	var result channel
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		var id int64
		err := tx.QueryRowContext(ctx, s.db.Rebind(`INSERT INTO channels (telegram_id,title,owner_user_id,created_at)
			VALUES (?,?,?,?) ON CONFLICT (telegram_id) DO UPDATE SET title = excluded.title
			WHERE channels.owner_user_id = excluded.owner_user_id RETURNING id`), telegramID, title, owner, time.Now().UTC()).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return errChannelOwner
		}
		if err != nil {
			return err
		}
		for account, hash := range grants {
			if _, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO account_channels
				(account_id,channel_id,access_hash,is_admin)
				SELECT a.id, ?, ?, TRUE FROM accounts a WHERE a.id = ? AND a.owner_user_id = ?
				ON CONFLICT (account_id,channel_id) DO UPDATE
				SET access_hash = excluded.access_hash, is_admin = TRUE`), id, hash, account, owner); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.db.Rebind("DELETE FROM settings WHERE key = ?"), channelIntentKey(owner)); err != nil {
			return err
		}
		if _, err := s.jobs.EnqueueTx(ctx, tx, vaultPublishJob, nil, jobs.Dedupe(vaultPublishJob)); err != nil {
			return err
		}
		result, err = scanChannel(tx.QueryRowContext(ctx, s.db.Rebind(channelSelect+" WHERE c.id = ?"), id))
		return err
	})
	return result, err
}

func channelIntentKey(owner int64) string { return "channel.provision." + strconv.FormatInt(owner, 10) }

const channelRolloverJob = "channel_rollover"

func (s *server) rolloverChannels(ctx context.Context, _ *jobs.Job) error {
	defs, err := s.settings(ctx)
	if err != nil {
		return err
	}
	limit := settingValue(defs, "channel-max-messages", defaultChannelMaxMessages)
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(`SELECT u.id, (
		SELECT COUNT(*) FROM channels c WHERE c.owner_user_id=u.id AND c.active=TRUE
		AND c.message_count + (SELECT COUNT(*) FROM upload_parts p WHERE p.channel_id=c.id AND p.message_id IS NULL) < ?
		AND EXISTS (SELECT 1 FROM account_channels ac JOIN accounts a ON a.id=ac.account_id
			WHERE ac.channel_id=c.id AND ac.is_admin=TRUE AND a.owner_user_id=u.id
			AND a.enabled=TRUE AND (a.kind='bot' OR a.is_premium))
		) FROM users u WHERE u.disabled_at IS NULL
		AND EXISTS (SELECT 1 FROM accounts a WHERE a.owner_user_id=u.id AND a.kind='user'
			AND a.enabled=TRUE AND a.is_premium=TRUE AND (a.paused_until IS NULL OR a.paused_until <= ?))
		AND (EXISTS (SELECT 1 FROM channels WHERE owner_user_id=u.id AND active=TRUE)
			OR (NOT EXISTS (SELECT 1 FROM channels WHERE owner_user_id=u.id)
				AND EXISTS (SELECT 1 FROM settings WHERE key=?)))
		ORDER BY u.id`), limit, time.Now().UTC(), encryptionSetting)
	if err != nil {
		return err
	}
	defer rows.Close()
	type openChannels struct {
		owner int64
		count int
	}
	var owners []openChannels
	for rows.Next() {
		var entry openChannels
		if err := rows.Scan(&entry.owner, &entry.count); err != nil {
			return err
		}
		if entry.count < activeChannelsPerUser {
			owners = append(owners, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	var run sweep
	var unknown error
	for _, entry := range owners {
		for n := entry.count; n < activeChannelsPerUser; n++ {
			_, err := s.provisionChannel(ctx, entry.owner, 0)
			if errors.Is(err, errProvisionPending) || errors.Is(err, errNoProvisioner) {
				break
			}
			if stop := stopError(ctx, err); stop != nil {
				return stop
			}
			if err != nil {
				if errors.Is(err, tg.ErrOutcomeUnknown) {
					unknown = err
				}
				run.fail(fmt.Errorf("channel for user %d: %w", entry.owner, err))
				break
			}
		}
	}
	if unknown != nil {
		// The owner's durable intent blocks blind retries. Later runs can
		// still provision channels for other owners.
		return jobs.Permanent{Cause: unknown}
	}
	return run.result()
}

func (s *server) updateChannel(w http.ResponseWriter, r *http.Request, u user, _ string) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid channel ID")
		return
	}
	var body struct {
		Active *bool `json:"active"`
	}
	if !decode(w, r, &body) {
		return
	}
	if body.Active == nil {
		problem(w, http.StatusBadRequest, "invalid_channel", "Channel activation state is required")
		return
	}
	ctx := r.Context()
	owner := storageOwnerFilter(r, u)
	var updated int64
	err = s.db.QueryRowContext(ctx, s.db.Rebind("UPDATE channels SET active = ? WHERE id = ? AND (? OR owner_user_id = ?) RETURNING id"),
		*body.Active, id, owner == 0, owner).Scan(&updated)
	if err != nil {
		failed(w, r, err)
		return
	}
	result, err := scanChannel(s.db.QueryRowContext(ctx, s.db.Rebind(channelSelect+" WHERE c.id = ?"), id))
	if err != nil {
		failed(w, r, err)
		return
	}
	one := []channel{result}
	if err := s.fillChannelAccess(ctx, one); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, one[0])
}

type channelCheckSummary struct {
	Checked int `json:"checked"`
	Granted int `json:"granted"`
	Missing int `json:"missing"`
	Errors  int `json:"errors"`
}

func (s *server) syncChannelAccess(ctx context.Context, owner, accountFilter, channelFilter int64) (channelCheckSummary, error) {
	var summary channelCheckSummary
	checker, ok := s.storage.(channelAdminChecker)
	if !ok {
		return summary, nil
	}
	allAccounts, err := s.accounts.ListOwned(ctx, owner)
	if err != nil {
		return summary, err
	}
	type targetChannel struct {
		id         int64
		telegramID int64
		owner      int64
	}
	chQuery := "SELECT id, telegram_id, COALESCE(owner_user_id, 0) FROM channels WHERE active = TRUE AND (? OR owner_user_id = ?)"
	chArgs := []any{owner == 0, owner}
	if channelFilter > 0 {
		chQuery += " AND id = ?"
		chArgs = append(chArgs, channelFilter)
	}
	chQuery += " ORDER BY id"
	rows, err := s.db.QueryContext(ctx, s.db.Rebind(chQuery), chArgs...)
	if err != nil {
		return summary, err
	}
	defer rows.Close()
	var channels []targetChannel
	for rows.Next() {
		var ch targetChannel
		if err := rows.Scan(&ch.id, &ch.telegramID, &ch.owner); err != nil {
			return summary, err
		}
		channels = append(channels, ch)
	}
	if err := rows.Err(); err != nil {
		return summary, err
	}
	if err := rows.Close(); err != nil {
		return summary, err
	}
	now := time.Now()
	for _, a := range allAccounts {
		if accountFilter > 0 && a.ID != accountFilter {
			continue
		}
		if !a.Enabled || (a.Kind == "user" && !a.Premium) || a.PausedUntil.After(now) {
			continue
		}
		for _, ch := range channels {
			if ch.owner == 0 || a.OwnerUserID != ch.owner {
				continue
			}
			summary.Checked++
			_, hash, err := checker.ChannelAdmin(ctx, tg.AccountID(a.ID), ch.telegramID)
			if err == nil {
				if _, dbErr := s.db.ExecContext(ctx, s.db.Rebind(`INSERT INTO account_channels
					(account_id, channel_id, access_hash, is_admin) VALUES (?, ?, ?, TRUE)
					ON CONFLICT (account_id, channel_id) DO UPDATE
					SET access_hash = excluded.access_hash, is_admin = TRUE`), a.ID, ch.id, hash); dbErr != nil {
					return summary, dbErr
				}
				summary.Granted++
				continue
			}
			if errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrNotFound) {
				if _, dbErr := s.db.ExecContext(ctx, s.db.Rebind(`INSERT INTO account_channels
					(account_id, channel_id, access_hash, is_admin) VALUES (?, ?, 0, FALSE)
					ON CONFLICT (account_id, channel_id) DO UPDATE SET is_admin = FALSE`), a.ID, ch.id); dbErr != nil {
					return summary, dbErr
				}
				summary.Missing++
				continue
			}
			var flood tg.FloodWait
			if errors.As(err, &flood) || errors.Is(err, tg.ErrAuthRevoked) {
				_ = s.router.Report(ctx, a.ID, err)
				summary.Errors++
				break
			}
			summary.Errors++
		}
	}
	return summary, nil
}

func (s *server) checkChannelAccess(w http.ResponseWriter, r *http.Request, u user, _ string) {
	var body struct {
		AccountID string `json:"account_id"`
		ChannelID string `json:"channel_id"`
	}
	if r.ContentLength != 0 {
		if !decode(w, r, &body) {
			return
		}
	}
	var accountID, channelID int64
	if body.AccountID != "" {
		id, err := strconv.ParseInt(body.AccountID, 10, 64)
		if err != nil || id < 1 {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid account ID")
			return
		}
		accountID = id
	}
	if body.ChannelID != "" {
		id, err := strconv.ParseInt(body.ChannelID, 10, 64)
		if err != nil || id < 1 {
			problem(w, http.StatusBadRequest, "invalid_id", "Invalid channel ID")
			return
		}
		channelID = id
	}
	owner := storageOwnerFilter(r, u)
	if owner != 0 {
		if err := s.checkStorageOwnership(r, owner, accountID, channelID); err != nil {
			failed(w, r, err)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	summary, err := s.syncChannelAccess(ctx, owner, accountID, channelID)
	if err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, summary)
}
