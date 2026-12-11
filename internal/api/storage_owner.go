package api

import (
	"database/sql"
	"math"
	"net/http"
	"strconv"
	"strings"
)

// storageOwnerFilter returns zero for the administrator's global routes.
func storageOwnerFilter(r *http.Request, u user) int64 {
	if strings.HasPrefix(r.URL.Path, "/api/me/") {
		owner, _ := strconv.ParseInt(u.ID, 10, 64)
		return owner
	}
	return 0
}

func (s *server) accountOwner(w http.ResponseWriter, r *http.Request, u user, requested string) (int64, bool) {
	if storageOwnerFilter(r, u) != 0 || requested == "" {
		requested = u.ID
	}
	owner, err := strconv.ParseInt(requested, 10, 64)
	if err != nil || owner < 1 {
		problem(w, http.StatusBadRequest, "invalid_id", "Invalid owner ID")
		return 0, false
	}
	if requested != u.ID {
		if _, err := s.userByID(r.Context(), owner); err != nil {
			failed(w, r, err)
			return 0, false
		}
	}
	return owner, true
}

type telegramAPIInput struct {
	AppID   *int    `json:"app_id"`
	AppHash *string `json:"app_hash"`
}

func (s *server) serverAPIConfigured() bool {
	cfg := s.config.Telegram
	return cfg.AppID > 0 && cfg.AppID <= math.MaxInt32 && strings.TrimSpace(cfg.AppHash) != ""
}

func (s *server) validateTelegramAPI(w http.ResponseWriter, api telegramAPIInput) (int, string, bool) {
	if api.AppID == nil && api.AppHash == nil && (s.config.Telegram.Backend != "remote" || s.serverAPIConfigured()) {
		return 0, "", true
	}
	if api.AppID != nil && api.AppHash != nil && *api.AppID > 0 && *api.AppID <= math.MaxInt32 {
		if hash := strings.TrimSpace(*api.AppHash); hash != "" {
			return *api.AppID, hash, true
		}
	}
	invalidTelegramAPI(w)
	return 0, "", false
}

func invalidTelegramAPI(w http.ResponseWriter) {
	problem(w, http.StatusBadRequest, "invalid_api_credentials", "Supply a valid Telegram API ID and hash or use configured server defaults")
}

// A zero ID identifies an omitted filter. Explicit IDs must belong to the
// user before an access check can probe Telegram.
func (s *server) checkStorageOwnership(r *http.Request, owner, accountID, channelID int64) error {
	var owned bool
	err := s.db.QueryRowContext(r.Context(), s.db.Rebind(`SELECT
		(? OR EXISTS (SELECT 1 FROM accounts WHERE id = ? AND owner_user_id = ?)) AND
		(? OR EXISTS (SELECT 1 FROM channels WHERE id = ? AND owner_user_id = ?))`),
		accountID == 0, accountID, owner, channelID == 0, channelID, owner).Scan(&owned)
	if err == nil && !owned {
		return sql.ErrNoRows
	}
	return err
}
