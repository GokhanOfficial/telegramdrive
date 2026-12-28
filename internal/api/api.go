// Package api provides the HTTP API for the drive.
package api

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/chunkcache"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/gotd"
)

type server struct {
	archives    archiveQueue
	archiveSlot chan struct{}
	inspectSlot chan struct{}
	activeMu    sync.Mutex
	activeParts map[int64]int
	// Guarded by activeMu: the last copy routed to each account, in turn.
	copyTurns   uint64
	copyTurn    map[int64]uint64
	partLocks   [128]sync.Mutex
	routeLocks  [16]sync.Mutex // by owner, see routePart
	uploadSlots sync.Mutex
	// Guarded by uploadSlots: slots held per user and users recently refused.
	uploadUsers   map[int64]int
	uploadWaiting map[int64]time.Time
	accountMu     sync.Mutex
	proxyMu       sync.Mutex
	proxy         gotd.ProxyConfig
	phoneMu       sync.Mutex
	phoneLogins   map[string]*phoneLogin
	qrMu          sync.Mutex
	qrLogins      map[string]*qrLogin
	qrWorkers     int
	qrWait        sync.WaitGroup
	qrClosed      bool
	qrRun         qrRunner
	vaultMu       sync.Mutex
	config        *config.Config
	jobs          *jobs.Queue
	db            *db.DB
	crypto        config.CryptoConfig
	setupMu       sync.Mutex
	unlockedKey   *tgcrypto.MasterKey
	attempts      attemptLimiter
	passwordWork  chan struct{}
	storage       tg.Storage
	credentials   *credentialStore
	forget        func(tg.AccountID)
	closeStorage  func() error
	accounts      *accounts.Store
	router        *accounts.Router
	uploadLocks   keyedLocks // by upload, see lockUpload
	uploadWork    chan struct{}
	streamOwner   string
	spool         uploadSpool
	s3Requests    chan struct{}
	multipart     s3Multipart
	sessions      *kratos.Sessions
	inviteMu      sync.Mutex
	importMu      sync.Mutex
	importRetries map[int64]int // failed runs of queued import items, by item

	reads         readBalancer
	downloadCache *chunkcache.Cache
	pieceBuffers  chan *pieceBuffers
}

func New(database *db.DB, cfg *config.Config, logger *slog.Logger) (http.Handler, func() error) {
	return newAPI(database, cfg, logger, nil)
}

func newAPI(database *db.DB, cfg *config.Config, logger *slog.Logger, runQR qrRunner) (http.Handler, func() error) {
	s := &server{db: database, qrRun: runQR, qrLogins: make(map[string]*qrLogin), activeParts: make(map[int64]int), phoneLogins: make(map[string]*phoneLogin), config: cfg, crypto: cfg.Crypto, passwordWork: make(chan struct{}, 2), sessions: kratos.NewSessions(kratos.NewClient(cfg.Kratos.InternalURL), nil),
		forget: func(tg.AccountID) {}, closeStorage: func() error { return nil }}
	var streamID [16]byte
	rand.Read(streamID[:])
	s.streamOwner = "protocol:" + hex.EncodeToString(streamID[:])
	s.spool.config = cfg.Spool
	s.s3Requests = make(chan struct{}, 16)
	if cfg.DownloadCache.MaxBytes > 0 {
		cache, err := chunkcache.Open(filepath.Join(cfg.DataDir, "download-cache"),
			cfg.DownloadCache.MaxBytes, cfg.DownloadCache.MinFreeBytes)
		if err != nil {
			cacheLogger := logger
			if cacheLogger == nil {
				cacheLogger = slog.Default()
			}
			cacheLogger.Warn("download disk cache unavailable", "error", err)
		}
		s.downloadCache = cache
	}
	budget := cfg.Memory.UploadBufferBytes
	if budget == 0 {
		budget = 256 << 20
	}
	s.uploadWork = make(chan struct{}, int(min(8, budget/config.UploadSlotBytes)))
	s.pieceBuffers = newPiecePool(cap(s.uploadWork))
	s.accounts = accounts.NewStore(database, nil)
	s.router = accounts.NewRouter(s.accounts, nil)
	s.initStorage(cfg, logger)
	s.initProxy(logger)
	if remote, ok := s.storage.(*gotd.Storage); ok && s.qrRun == nil {
		s.qrRun = remote.RunQRLogin
	}
	s.jobs = jobs.New(database, nil)
	stopJobs := s.startJobs(logger)
	stopMultipart := s.multipart.start()
	mux := http.NewServeMux()
	stopArchives := s.startArchives(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := database.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /api/setup", s.setupStatus)
	mux.HandleFunc("POST /api/setup/encryption", s.authenticated(administrator(s.configureEncryption)))
	mux.HandleFunc("POST /api/admin/unlock", s.authenticated(administrator(s.unlock)))
	mux.HandleFunc("GET /api/admin/vault", s.authenticated(administrator(s.keyProtection)))
	mux.HandleFunc("PATCH /api/admin/vault", s.authenticated(administrator(s.rewrapVault)))
	mux.HandleFunc("GET /api/auth/config", s.authConfig)
	mux.HandleFunc("GET /api/invites/{token}", s.inspectInvite)
	mux.HandleFunc("POST /api/invites/{token}/accept", s.acceptInvite)
	mux.HandleFunc("GET /api/admin/invites", s.authenticated(administrator(s.adminInvites)))
	mux.HandleFunc("POST /api/admin/invites", s.authenticated(administrator(s.createInvite)))
	mux.HandleFunc("DELETE /api/admin/invites/{id}", s.authenticated(administrator(s.removeInvite)))
	mux.HandleFunc("GET /api/auth/me", s.authenticated(s.me))
	mux.HandleFunc("GET /api/me/storage", s.authenticated(s.storageSummary))
	mux.HandleFunc("GET /api/me/storage/files", s.authenticated(s.storageFiles))
	mux.HandleFunc("GET /api/me/storage/bandwidth", s.authenticated(s.storageBandwidth))
	mux.HandleFunc("PATCH /api/auth/me", s.authenticated(s.updateMe))
	mux.HandleFunc("POST /api/auth/logout", s.authenticated(s.logout))
	s.credentialRoutes(mux, "/api/auth/app-passwords", webDAVPassword)
	s.credentialRoutes(mux, "/api/auth/s3-credentials", s3AccessKey)
	mux.HandleFunc("GET /api/nodes/{id}", s.authenticated(s.getNode))
	mux.HandleFunc("GET /api/nodes/{id}/children", s.authenticated(s.children))
	mux.HandleFunc("GET /api/nodes/{id}/content", s.authenticated(s.content))
	mux.HandleFunc("GET /api/nodes/{id}/archive", s.authenticated(s.withArchive(listArchive)))
	mux.HandleFunc("GET /api/nodes/{id}/archive/entry", s.authenticated(s.withArchive(serveArchiveEntry)))
	mux.HandleFunc("PUT /api/nodes/{id}/content", s.authenticated(s.editContent))
	mux.HandleFunc("GET /api/nodes/{id}/telegram", s.authenticated(s.nodeTelegram))
	mux.HandleFunc("POST /api/nodes", s.authenticated(s.mkdir))
	mux.HandleFunc("PATCH /api/nodes/{id}", s.authenticated(s.patchNode))
	mux.HandleFunc("POST /api/nodes/flags", s.authenticated(s.setNodeFlags))
	mux.HandleFunc("POST /api/nodes/check-conflicts", s.authenticated(s.checkConflicts))
	mux.HandleFunc("POST /api/nodes/move", s.authenticated(s.move))
	mux.HandleFunc("POST /api/nodes/copy", s.authenticated(s.copyNodes))
	mux.HandleFunc("POST /api/nodes/trash", s.authenticated(s.trashNodes))
	mux.HandleFunc("GET /api/trash", s.authenticated(s.browse("trash")))
	mux.HandleFunc("GET /api/search", s.authenticated(s.browse("search")))
	mux.HandleFunc("GET /api/recent", s.authenticated(s.browse("recent")))
	mux.HandleFunc("GET /api/starred", s.authenticated(s.browse("starred")))
	mux.HandleFunc("GET /api/archived", s.authenticated(s.browse("archived")))
	mux.HandleFunc("GET /api/hidden", s.authenticated(s.browse("hidden")))
	mux.HandleFunc("GET /api/zip", s.authenticated(s.zipNodes))
	mux.HandleFunc("POST /api/trash/restore", s.authenticated(s.restoreNodes))
	mux.HandleFunc("POST /api/trash/delete", s.authenticated(s.deleteTrash))
	mux.HandleFunc("POST /api/trash/empty", s.authenticated(s.emptyTrash))
	mux.HandleFunc("GET /api/imports/sources", s.authenticated(s.importSources))
	mux.HandleFunc("GET /api/imports/accounts/{id}/dialogs", s.authenticated(s.browseImport))
	mux.HandleFunc("GET /api/imports/accounts/{id}/chats/{chatId}/files", s.authenticated(s.browseImport))
	mux.HandleFunc("POST /api/imports/bot", s.authenticated(s.startImport("bot")))
	mux.HandleFunc("POST /api/imports/account", s.authenticated(s.startImport("account")))
	mux.HandleFunc("GET /api/imports", s.authenticated(s.listImports))
	mux.HandleFunc("GET /api/imports/{id}", s.authenticated(s.importDetail))
	mux.HandleFunc("POST /api/imports/{id}/cancel", s.authenticated(s.importDetail))
	mux.HandleFunc("POST /api/uploads", s.authenticated(s.createUpload))
	mux.HandleFunc("GET /api/uploads/{id}", s.authenticated(s.uploadStatus))
	mux.HandleFunc("DELETE /api/uploads/{id}", s.authenticated(s.cancelUpload))
	mux.HandleFunc("GET /api/admin/telegram/proxy", s.authenticated(administrator(s.getProxy)))
	mux.HandleFunc("PUT /api/admin/telegram/proxy", s.authenticated(administrator(s.putProxy)))
	mux.HandleFunc("GET /api/admin/settings", s.authenticated(administrator(s.listSettings)))
	mux.HandleFunc("PATCH /api/admin/settings", s.authenticated(administrator(s.updateSettings)))
	mux.HandleFunc("GET /api/admin/jobs", s.authenticated(administrator(s.listJobs)))
	mux.HandleFunc("PUT /api/uploads/{id}/parts/{no}", s.authenticated(s.putChunk))
	mux.HandleFunc("GET /api/accounts", s.authenticated(s.accountStatus))
	mux.HandleFunc("GET /api/admin/accounts", s.authenticated(administrator(s.adminAccounts)))
	mux.HandleFunc("POST /api/admin/accounts/qr", s.authenticated(administrator(s.startQR)))
	mux.HandleFunc("GET /api/admin/accounts/qr/{id}", s.authenticated(administrator(s.qrStatus)))
	mux.HandleFunc("POST /api/admin/accounts/qr/{id}", s.authenticated(administrator(s.completeQR)))
	mux.HandleFunc("DELETE /api/admin/accounts/qr/{id}", s.authenticated(administrator(s.cancelQR)))
	mux.HandleFunc("POST /api/admin/accounts/phone", s.authenticated(administrator(s.startPhone)))
	mux.HandleFunc("POST /api/admin/accounts/phone/{id}", s.authenticated(administrator(s.completePhone)))
	mux.HandleFunc("POST /api/admin/accounts", s.authenticated(administrator(s.addAccount)))
	mux.HandleFunc("PATCH /api/admin/accounts/{id}", s.authenticated(administrator(s.updateAccount)))
	mux.HandleFunc("DELETE /api/admin/accounts/{id}", s.authenticated(administrator(s.removeAccount)))
	mux.HandleFunc("GET /api/admin/channels", s.authenticated(administrator(s.channels)))
	mux.HandleFunc("POST /api/admin/channels", s.authenticated(administrator(s.addChannel)))
	mux.HandleFunc("POST /api/admin/channels/check", s.authenticated(administrator(s.checkChannelAccess)))
	mux.HandleFunc("PATCH /api/admin/channels/{id}", s.authenticated(administrator(s.updateChannel)))
	mux.HandleFunc("DELETE /api/admin/channels/{id}", s.authenticated(administrator(s.deleteChannel)))
	mux.HandleFunc("GET /api/me/accounts", s.authenticated(s.adminAccounts))
	mux.HandleFunc("POST /api/me/accounts/qr", s.authenticated(s.startQR))
	mux.HandleFunc("GET /api/me/accounts/qr/{id}", s.authenticated(s.qrStatus))
	mux.HandleFunc("POST /api/me/accounts/qr/{id}", s.authenticated(s.completeQR))
	mux.HandleFunc("DELETE /api/me/accounts/qr/{id}", s.authenticated(s.cancelQR))
	mux.HandleFunc("POST /api/me/accounts/phone", s.authenticated(s.startPhone))
	mux.HandleFunc("POST /api/me/accounts/phone/{id}", s.authenticated(s.completePhone))
	mux.HandleFunc("POST /api/me/accounts", s.authenticated(s.addAccount))
	mux.HandleFunc("PATCH /api/me/accounts/{id}", s.authenticated(s.updateAccount))
	mux.HandleFunc("DELETE /api/me/accounts/{id}", s.authenticated(s.removeAccount))
	mux.HandleFunc("GET /api/me/channels", s.authenticated(s.channels))
	mux.HandleFunc("POST /api/me/channels", s.authenticated(s.addChannel))
	mux.HandleFunc("POST /api/me/channels/check", s.authenticated(s.checkChannelAccess))
	mux.HandleFunc("PATCH /api/me/channels/{id}", s.authenticated(s.updateChannel))
	mux.HandleFunc("DELETE /api/me/channels/{id}", s.authenticated(s.deleteChannel))
	mux.HandleFunc("GET /api/admin/users", s.authenticated(administrator(s.listUsers)))
	mux.HandleFunc("PATCH /api/admin/users/{id}", s.authenticated(administrator(s.updateUser)))
	mux.HandleFunc("DELETE /api/admin/users/{id}", s.authenticated(administrator(s.deleteUser)))
	// The session cookie is shared with sibling subdomains when Kratos is
	// central, and SameSite treats those as same-site. Compare origins instead.
	crossOrigin := http.NewCrossOriginProtection()
	authPath := cfg.Kratos.ProxyPath()
	var authProxy http.Handler
	if authPath != "" {
		authProxy = s.kratosProxy(authPath)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if isDAVPath(r.URL.EscapedPath()) {
				s.webDAV(w, r)
				return
			}
			if isS3Path(r.URL.EscapedPath()) {
				s.serveS3(w, r)
				return
			}
			if err := crossOrigin.Check(r); err != nil {
				problem(w, http.StatusForbidden, "csrf", "Cross-origin request refused")
				return
			}
			if authProxy != nil && strings.HasPrefix(r.URL.Path, authPath+"/") {
				authProxy.ServeHTTP(w, r)
				return
			}
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
			default:
				if r.Header.Get("X-TGD-CSRF") != "1" {
					problem(w, http.StatusForbidden, "csrf", "Missing CSRF header")
					return
				}
			}
			mux.ServeHTTP(w, r)
		}), func() error {
			stopArchives()
			s.stopQR()
			stopMultipart()
			stopJobs()
			return errors.Join(s.closeStorage(), s.downloadCache.Close())
		}
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func problem(w http.ResponseWriter, status int, code, message string) {
	respond(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// retryAfter tells the client when to try again, if that is known.
func retryAfter(w http.ResponseWriter, at time.Time) {
	if wait := time.Until(at); wait > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt(int64(wait.Seconds())+1, 10))
	}
}

func failed(w http.ResponseWriter, r *http.Request, err error) {
	var unavailable accounts.ErrNoAccount
	var flood tg.FloodWait
	switch {
	case errors.Is(err, sql.ErrNoRows):
		problem(w, http.StatusNotFound, "not_found", "Resource not found")
		return
	case errors.As(err, &unavailable):
		retryAfter(w, unavailable.RetryAt)
		problem(w, http.StatusServiceUnavailable, "account_unavailable", "No Telegram account is currently available")
		return
	case errors.As(err, &flood):
		retryAfter(w, time.Now().Add(flood.RetryDelay()))
		problem(w, http.StatusServiceUnavailable, "flood_wait", "Telegram requested a pause")
		return
	}
	slog.ErrorContext(r.Context(), "database operation failed", "method", r.Method, "route", r.Pattern)
	problem(w, http.StatusInternalServerError, "internal", "Unable to complete request")
}

func decode(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeLimited(w, r, target, 64<<10)
}

func decodeLimited(w http.ResponseWriter, r *http.Request, target any, limit int64) bool {
	reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	reader.DisallowUnknownFields()
	if reader.Decode(target) != nil || reader.Decode(new(any)) != io.EOF {
		problem(w, http.StatusBadRequest, "invalid_request", "Invalid JSON body")
		return false
	}
	return true
}
