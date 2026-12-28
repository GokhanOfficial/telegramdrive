package gotd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"strings"
	"sync"
	"time"

	"github.com/gotd/log/logslog"
	"github.com/gotd/td/bin"
	tdsession "github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/dcs"
	tdtg "github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// Credentials sign an account in: a bot token, a gotd session (the JSON
// that gotd's session.Loader reads), or both. Bots without a session log in
// with the token; user accounts need a session.
type Credentials struct {
	BotToken string
	Session  []byte
	AppID    int    `json:"app_id,omitempty"`
	AppHash  string `json:"app_hash,omitempty"`
}

// CredentialSource provides account credentials and keeps the sessions gotd
// updates (new auth keys, DC changes, bot logins).
type CredentialSource interface {
	Credentials(ctx context.Context, id tg.AccountID) (Credentials, error)
	SaveSession(ctx context.Context, id tg.AccountID, gotdJSON []byte) error
}

// Config configures the MTProto clients.
type Config struct {
	AppID   int
	AppHash string
	// Proxy is an optional SOCKS5 proxy URL, socks5://[user:pass@]host:port.
	Proxy                                  string
	DeviceModel, SystemVersion, AppVersion string
	// FloodWaitAbsorb is the longest FLOOD_WAIT that is waited out inside
	// a call (default 5s); longer ones are returned as tg.FloodWait.
	FloodWaitAbsorb time.Duration
	// IdleTimeout stops the client of an account unused for this long
	// (default 10m). It is started again on the next call.
	IdleTimeout time.Duration
	// RequestsPerSecond and Burst bound the requests of each account
	// (defaults 25 and RequestsPerSecond). File parts (upload.saveBigFilePart,
	// upload.getFile) are not counted.
	RequestsPerSecond float64
	Burst             int
	// MaxConcurrentPiecesBot and MaxConcurrentPiecesUser bound the piece
	// uploads (upload.saveBigFilePart) of each bot account (one signed in
	// with a bot token) and each user account in flight at once (defaults
	// 4 and 8: the spike measured the bot upload plateau from four
	// senders).
	MaxConcurrentPiecesBot  int
	MaxConcurrentPiecesUser int
	// MaxConcurrentReads bounds the reads (upload.getFile) of each account
	// in flight at once (default 4; eight-way bot reads drew more waits in
	// the spike). It also sizes the account's file connection pool per DC
	// (gotd's FilePoolSize).
	MaxConcurrentReads int
	// UploadConnections, when above zero, saves pieces through the account's
	// file connection pool to its home DC (gotd's FileDC) instead of the main
	// connection, and sizes that pool to at least this many connections. Zero
	// (the default) keeps pieces on the main connection. It is opt-in until
	// tgspike's upload-conns experiment has measured it live.
	UploadConnections int
}

const (
	defaultFloodWaitAbsorb = 5 * time.Second
	defaultIdleTimeout     = 10 * time.Minute
	// startTimeout bounds connecting and logging an account in.
	startTimeout             = time.Minute
	defaultRequestsPerSecond = 25
	// minIdleTick bounds how often idle clients are looked for.
	minIdleTick                    = 50 * time.Millisecond
	defaultMaxConcurrentPiecesBot  = 4
	defaultMaxConcurrentPiecesUser = 8
	defaultMaxConcurrentReads      = tg.MaxConcurrentReads
)

// Storage is the MTProto implementation of tg.Storage. It keeps one gotd
// client per account, started on first use and stopped when idle. It is safe
// for concurrent use.
type Storage struct {
	inboxes map[tg.AccountID]*botInbox // guarded by mu
	cfg     Config
	creds   CredentialSource
	log     *slog.Logger
	peers   peerCache

	mu          sync.Mutex
	proxyConfig ProxyConfig
	proxyErr    error
	accounts    map[tg.AccountID]*account
	// revoked holds accounts whose authorization is gone; they are not
	// started again.
	revoked  map[tg.AccountID]error
	retiring map[tg.AccountID]*account
	closed   bool

	stop    chan struct{}
	janitor sync.WaitGroup

	// connect starts the client of an account (connectGotd; replaced in
	// tests).
	connect func(ctx context.Context, a *account) error

	// now is the clock of the upload bookkeeping (replaced in tests).
	now func() time.Time

	// limitMu guards limits, the semaphores bounding the piece uploads and
	// reads of each account.
	limitMu sync.Mutex
	limits  map[limitKey]chan struct{}

	// upMu guards uploads, the piece totals of unsent uploads (see
	// trackUpload), and upSwept, when expired ones were last dropped.
	upMu    sync.Mutex
	uploads map[uploadKey]uploadEntry
	upSwept time.Time

	// docMu guards docs, the cached file locations of documents (see
	// document), and refreshing, the location fetches in progress (see
	// refreshDocument).
	docMu      sync.Mutex
	docs       map[docKey]docLocation
	refreshing map[docKey]*docRefresh
}

// account is the client of one account. ready is closed once the client
// is started (or failed to start: startErr).
type account struct {
	id     tg.AccountID
	client *telegram.Client // nil in unit tests
	api    *tdtg.Client
	// bot: the account signs in with a bot token (or its session is a
	// bot's). It picks the piece upload limit.
	bot         bool
	requestRate float64
	// files returns the invoker for file requests to a DC (Client.FileDC: a
	// cached connection pool per DC that follows FILE_MIGRATE_X).
	files func(ctx context.Context, dc int) (tdtg.Invoker, error)
	// closeFn closes the client (Client.Close; nil when there is none).
	closeFn func() error
	// homeDC is the account's own DC (0 when unknown), the target of piece
	// uploads through files when Config.UploadConnections is set.
	homeDC int

	// Saves are admitted under Storage.mu only while this generation is
	// current. Retirement drains them before the next generation can start.
	saves    sync.WaitGroup
	retired  chan struct{}
	ready    chan struct{}
	startErr error

	// Guarded by Storage.mu.
	inflight int
	lastUsed time.Time

	// resolving serializes access-hash lookups of the account: a one-slot
	// semaphore, so that waiters can give up when their context ends.
	resolving chan struct{}
}

// newAccount returns the (not yet started) client of account id.
func newAccount(id tg.AccountID) *account {
	return &account{id: id, ready: make(chan struct{}), resolving: make(chan struct{}, 1)}
}

// New returns a Storage; clients connect on first use. log may be nil.
func New(cfg Config, creds CredentialSource, log *slog.Logger) *Storage {
	if cfg.FloodWaitAbsorb <= 0 {
		cfg.FloodWaitAbsorb = defaultFloodWaitAbsorb
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = defaultIdleTimeout
	}
	if cfg.RequestsPerSecond <= 0 {
		cfg.RequestsPerSecond = defaultRequestsPerSecond
	}
	if cfg.Burst <= 0 {
		cfg.Burst = max(1, int(math.Ceil(cfg.RequestsPerSecond)))
	}
	if cfg.MaxConcurrentPiecesBot <= 0 {
		cfg.MaxConcurrentPiecesBot = defaultMaxConcurrentPiecesBot
	}
	if cfg.MaxConcurrentPiecesUser <= 0 {
		cfg.MaxConcurrentPiecesUser = defaultMaxConcurrentPiecesUser
	}
	if cfg.MaxConcurrentReads <= 0 {
		cfg.MaxConcurrentReads = defaultMaxConcurrentReads
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	s := &Storage{
		cfg:      cfg,
		creds:    creds,
		log:      log,
		peers:    peerCache{hashes: make(map[peerKey]int64)},
		accounts: make(map[tg.AccountID]*account),
		revoked:  make(map[tg.AccountID]error),
		retiring: make(map[tg.AccountID]*account),
		stop:     make(chan struct{}),
		now:      time.Now,
		limits:   make(map[limitKey]chan struct{}),
		uploads:  make(map[uploadKey]uploadEntry),
		docs:     make(map[docKey]docLocation),

		refreshing: make(map[docKey]*docRefresh),
	}
	s.proxyConfig, s.proxyErr = config.ParseProxyURL(cfg.Proxy)
	s.connect = s.connectGotd
	s.janitor.Add(1)
	go s.stopIdle()
	return s
}

// Close stops all clients. Calls after Close fail.
func (s *Storage) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for _, a := range s.accounts {
		s.retireLocked(a)
	}
	pending := make([]chan struct{}, 0, len(s.retiring))
	for _, a := range s.retiring {
		pending = append(pending, a.retired)
	}
	s.mu.Unlock()
	close(s.stop)
	s.janitor.Wait()
	for _, done := range pending {
		<-done
	}
	return nil
}

var errClosed = errors.New("tg/gotd: storage closed")

// do runs fn with the started client of acct and maps its error.
func (s *Storage) do(ctx context.Context, id tg.AccountID, fn func(a *account) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := s.acquire(ctx, id)
	if err != nil {
		return err
	}
	defer s.release(a)
	err = mapErr(fn(a))
	if errors.Is(err, tg.ErrAuthRevoked) {
		s.revoke(a, err)
	}
	return err
}

// acquire returns the client of id, starting it if needed, and counts the
// caller as in flight until release.
func (s *Storage) acquire(ctx context.Context, id tg.AccountID) (*account, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, errClosed
		}
		if err := s.revoked[id]; err != nil {
			s.mu.Unlock()
			return nil, fmt.Errorf("tg/gotd: account %d: %w", id, err)
		}
		if old := s.retiring[id]; old != nil {
			done := old.retired
			s.mu.Unlock()
			select {
			case <-done:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		a := s.accounts[id]
		if a == nil {
			a = newAccount(id)
			s.accounts[id] = a
			go s.start(a)
		}
		a.inflight++
		s.mu.Unlock()

		select {
		case <-a.ready:
		case <-ctx.Done():
			s.release(a)
			return nil, ctx.Err()
		}
		if a.startErr != nil {
			s.release(a)
			s.drop(a)
			return nil, a.startErr
		}
		if a.client != nil {
			select {
			case <-a.client.Done():
				// Stopped by a fatal error: start a new client.
				s.release(a)
				s.mu.Lock()
				if s.accounts[id] == a {
					s.retireLocked(a)
				}
				s.mu.Unlock()
				continue
			default:
			}
		}
		return a, nil
	}
}

func (s *Storage) release(a *account) {
	s.mu.Lock()
	a.inflight--
	a.lastUsed = time.Now()
	s.mu.Unlock()
}

// drop forgets a if it is still the client of its account.
func (s *Storage) drop(a *account) {
	s.mu.Lock()
	if s.accounts[a.id] == a {
		s.retireLocked(a)
	}
	s.mu.Unlock()
}

// revoke marks the account's authorization as lost and stops its client
// for good.
func (s *Storage) revoke(a *account, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accounts[a.id] != a {
		return
	}
	s.revoked[a.id] = tg.ErrAuthRevoked
	s.log.Error("telegram authorization lost; account stopped", "account", a.id, "err", err)
	s.retireLocked(a)
}

// Forget invalidates the client generation and clears authorization and
// peer caches. A replacement can start after the old client has stopped.
func (s *Storage) Forget(id tg.AccountID) {
	s.mu.Lock()
	delete(s.revoked, id)
	delete(s.inboxes, id)
	if a := s.accounts[id]; a != nil {
		s.retireLocked(a)
	} else {
		s.peers.forget(id)
		s.forgetAccountDocuments(id)
	}
	old := s.retiring[id]
	s.mu.Unlock()
	if old != nil {
		old.saves.Wait()
	}
}

// retireLocked removes a from the active pool immediately but holds its
// slot until shutdown. Closing runs outside the mutex and gotd callbacks.
func (s *Storage) retireLocked(a *account) {
	delete(s.accounts, a.id)
	s.peers.forget(a.id)
	s.forgetAccountDocuments(a.id)
	a.retired = make(chan struct{})
	s.retiring[a.id] = a
	go func() {
		<-a.ready
		s.closeClient(a)
		a.saves.Wait()
		s.mu.Lock()
		delete(s.retiring, a.id)
		close(a.retired)
		s.mu.Unlock()
	}()
}

func (s *Storage) closeClient(a *account) {
	if a.closeFn == nil {
		return
	}
	if err := a.closeFn(); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Debug("telegram client closed with error", "account", a.id, "err", err)
	}
}

// stopIdle closes clients unused for IdleTimeout.
func (s *Storage) stopIdle() {
	defer s.janitor.Done()
	t := time.NewTicker(max(s.cfg.IdleTimeout/4, minIdleTick))
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case now := <-t.C:
			s.mu.Lock()
			for id, box := range s.inboxes {
				if now.Unix() > max(box.until+60, box.retain) {
					delete(s.inboxes, id)
				}
			}
			for _, a := range s.accounts {
				select {
				case <-a.ready:
				default:
					continue // still starting
				}
				if a.startErr == nil && a.inflight == 0 && !a.lastUsed.IsZero() && now.Sub(a.lastUsed) >= s.cfg.IdleTimeout {
					s.retireLocked(a)
				}
			}
			s.mu.Unlock()
		}
	}
}

// start connects the client of a and signs it in, then closes a.ready. A
// failed start is dropped from the pool, so that the next call starts
// afresh even if every caller waiting for this one gave up; a revoked
// account is not started again until Forget.
func (s *Storage) start(a *account) {
	defer close(a.ready)
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	err := s.connect(ctx, a)
	if err == nil {
		s.mu.Lock()
		_, revoked := s.revoked[a.id]
		current := s.accounts[a.id] == a && !s.closed
		s.mu.Unlock()
		switch {
		case revoked:
			// Revoked by OnAuthLost while signing in.
			err = tg.ErrAuthRevoked
		case !current:
			// Forgotten (or the Storage closed) while starting.
			err = errors.New("account forgotten while starting")
		}
		if err != nil {
			s.closeClient(a)
			a.client, a.api, a.closeFn = nil, nil, nil
		}
	}
	if err != nil {
		a.startErr = fmt.Errorf("tg/gotd: start account %d: %w", a.id, mapErr(err))
		if errors.Is(a.startErr, tg.ErrAuthRevoked) {
			s.revoke(a, a.startErr)
		}
		s.drop(a)
	}
}

// connectGotd connects a gotd client for a and signs it in.
func (s *Storage) connectGotd(ctx context.Context, a *account) error {
	if s.creds == nil {
		return errors.New("no credential source")
	}
	creds, err := s.creds.Credentials(ctx, a.id)
	if err != nil {
		return err
	}
	if creds.BotToken == "" && len(creds.Session) == 0 {
		return errors.New("no bot token and no session")
	}
	if rates, ok := s.creds.(interface {
		RequestRate(context.Context, tg.AccountID) (float64, error)
	}); ok {
		rate, err := rates.RequestRate(ctx, a.id)
		if err != nil {
			return err
		}
		a.requestRate = rate
	}
	resolver, err := s.resolver()
	if err != nil {
		return err
	}
	appID, appHash, err := s.resolveApp(creds.AppID, creds.AppHash)
	if err != nil {
		return err
	}
	c := telegram.NewClient(appID, appHash, s.clientOptions(a, creds, resolver))
	if err := c.Start(ctx); err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			_ = c.Close()
		}
	}()
	status, err := c.Auth().Status(ctx)
	if err != nil {
		return err
	}
	if !status.Authorized {
		if creds.BotToken == "" {
			// User accounts are only ever imported, never signed in here.
			return fmt.Errorf("%w: user session is not authorized", tg.ErrAuthRevoked)
		}
		if _, err := c.Auth().Bot(ctx, creds.BotToken); err != nil {
			return fmt.Errorf("bot login: %w", err)
		}
		a.bot = true
	} else {
		a.bot = creds.BotToken != "" || status.User.Bot
	}
	a.client, a.api, a.files, a.closeFn = c, c.API(), c.FileDC, c.Close
	a.homeDC = c.Config().ThisDC
	ok = true
	return nil
}

func (s *Storage) resolveApp(appID int, appHash string) (int, string, error) {
	if appID == 0 && appHash == "" {
		appID, appHash = s.cfg.AppID, s.cfg.AppHash
	}
	appHash = strings.TrimSpace(appHash)
	if appID < 1 || appID > math.MaxInt32 || appHash == "" {
		return 0, "", errors.New("Telegram API credentials are missing or incomplete")
	}
	return appID, appHash, nil
}

// clientOptions are the gotd options of a's client.
func (s *Storage) clientOptions(a *account, creds Credentials, resolver dcs.Resolver) telegram.Options {
	rate, burst := s.cfg.RequestsPerSecond, s.cfg.Burst
	if a.requestRate > 0 {
		rate, burst = a.requestRate, max(1, int(math.Ceil(a.requestRate)))
	}
	opts := telegram.Options{
		Resolver: resolver,
		Logger:   logslog.New(slog.New(telegramLogHandler{s.log.With("account", a.id).Handler()})),
		SessionStorage: &sessionStore{data: creds.Session, save: func(ctx context.Context, b []byte) error {
			s.mu.Lock()
			if s.accounts[a.id] != a {
				s.mu.Unlock()
				return nil
			}
			a.saves.Add(1)
			s.mu.Unlock()
			defer a.saves.Done()
			return s.creds.SaveSession(ctx, a.id, b)
		}},
		Middlewares: []telegram.Middleware{
			retryMiddleware(sleepCtx),
			floodWaitMiddleware(s.cfg.FloodWaitAbsorb, sleepCtx),
			newBucket(rate, float64(burst)),
		},
		Device: telegram.DeviceConfig{
			DeviceModel:   s.cfg.DeviceModel,
			SystemVersion: s.cfg.SystemVersion,
			AppVersion:    s.cfg.AppVersion,
		},
		OnAuthLost: func(ctx context.Context, err error) error {
			s.revoke(a, err)
			return err
		},
		// One file connection per read that may run at once (the reads
		// of an account are bounded by MaxConcurrentReads).
		// Uploads through the pool may need more (Config.UploadConnections).
		FilePoolSize: int64(max(s.cfg.MaxConcurrentReads, s.cfg.UploadConnections)),
	}
	if creds.BotToken != "" {
		// Bots learn access hashes of channels from the updates they get.
		opts.UpdateHandler = telegram.UpdateHandlerFunc(func(ctx context.Context, u tdtg.UpdatesClass) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.accounts[a.id] == a {
				s.handleUpdates(a.id, u)
			}
			return nil
		})
	}
	return opts
}

// telegramLogHandler keeps gotd's lifecycle logs visible in debug mode.
type telegramLogHandler struct{ slog.Handler }

func (h telegramLogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return (level >= slog.LevelWarn || h.Handler.Enabled(ctx, slog.LevelDebug)) && h.Handler.Enabled(ctx, level)
}

func (h telegramLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return telegramLogHandler{h.Handler.WithAttrs(attrs)}
}

func (h telegramLogHandler) WithGroup(name string) slog.Handler {
	return telegramLogHandler{h.Handler.WithGroup(name)}
}

// sessionStore is the gotd session storage of an account: it starts from
// the stored session and hands every update to the credential source.
type sessionStore struct {
	mu   sync.Mutex
	data []byte
	save func(ctx context.Context, b []byte) error
}

func (m *sessionStore) LoadSession(context.Context) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.data) == 0 {
		return nil, tdsession.ErrNotFound
	}
	return append([]byte(nil), m.data...), nil
}

func (m *sessionStore) StoreSession(ctx context.Context, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.save(ctx, b); err != nil {
		return err
	}
	m.data = append([]byte(nil), b...)
	return nil
}

// sleepCtx waits for d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// maxFloodAbsorbs bounds the waits absorbed by one call.
const maxFloodAbsorbs = 3

// floodWaitMiddleware waits out FLOOD_WAIT errors of at most absorb and
// retries; longer waits are returned at once.
func floodWaitMiddleware(absorb time.Duration, sleep func(context.Context, time.Duration) error) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tdtg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			for i := 0; ; i++ {
				err := next.Invoke(ctx, input, output)
				d, ok := tgerr.AsFloodWait(err)
				if !ok || d > absorb || i == maxFloodAbsorbs {
					return err
				}
				if err := sleep(ctx, d); err != nil {
					return err
				}
			}
		}
	})
}

// maxRetries bounds the retries of a request after transient errors.
const maxRetries = 3

// retryMiddleware retries requests that failed with a transient error (see
// isTransient), with exponential backoff. Requests that are not idempotent
// are not retried.
func retryMiddleware(sleep func(context.Context, time.Duration) error) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tdtg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			delay := 250 * time.Millisecond
			for i := 0; ; i++ {
				err := next.Invoke(ctx, input, output)
				if err == nil || i == maxRetries || !isTransient(err) || !idempotent(input) {
					return err
				}
				if err := sleep(ctx, delay); err != nil {
					return err
				}
				delay *= 2
			}
		}
	})
}

// idempotent reports whether a request may be sent again after a failure
// whose outcome is unknown. Sends are not: if the first attempt reached
// Telegram, a retry fails with RANDOM_ID_DUPLICATE (tg.ErrOutcomeUnknown)
// for a posted message. Creating a channel has no guard at all.
func idempotent(input bin.Encoder) bool {
	switch input.(type) {
	case *tdtg.ChannelsCreateChannelRequest,
		*tdtg.MessagesSendMessageRequest,
		*tdtg.MessagesSendMediaRequest,
		*tdtg.MessagesSendMultiMediaRequest,
		*tdtg.MessagesForwardMessagesRequest:
		return false
	}
	return true
}

// bucket is a token bucket limiting the request rate of one account.
type bucket struct {
	mu     sync.Mutex
	rate   float64 // tokens per second
	burst  float64
	tokens float64
	last   time.Time
	now    func() time.Time
	sleep  func(context.Context, time.Duration) error
}

func newBucket(rate, burst float64) *bucket {
	return &bucket{rate: rate, burst: burst, tokens: burst, now: time.Now, sleep: sleepCtx}
}

// wait takes a token, waiting until one is available.
func (b *bucket) wait(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	now := b.now()
	if !b.last.IsZero() {
		b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	}
	b.last = now
	b.tokens--
	var d time.Duration
	if b.tokens < 0 {
		d = time.Duration(-b.tokens / b.rate * float64(time.Second))
	}
	b.mu.Unlock()
	if d == 0 {
		return nil
	}
	if err := b.sleep(ctx, d); err != nil {
		b.mu.Lock()
		b.tokens++ // give the reserved token back
		b.mu.Unlock()
		return err
	}
	return nil
}

// Handle implements telegram.Middleware. File parts are not limited here:
// uploads and downloads bound their own concurrency.
func (b *bucket) Handle(next tdtg.Invoker) telegram.InvokeFunc {
	return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
		switch input.(type) {
		case *tdtg.UploadSaveBigFilePartRequest, *tdtg.UploadGetFileRequest:
			return next.Invoke(ctx, input, output)
		}
		if err := b.wait(ctx); err != nil {
			return err
		}
		return next.Invoke(ctx, input, output)
	}
}
