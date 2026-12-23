package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/config"
	tgcrypto "github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/db/dbtest"
	"github.com/GokhanOfficial/telegramdrive/internal/jobs"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
	"github.com/GokhanOfficial/telegramdrive/internal/textfold"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

// importFixture is a hand-built server whose Telegram backend is an
// in-memory fake, so tests can seed dialogs, chat files and bot forwards and
// drive the import worker deterministically. It mirrors correctnessServer.
type importFixture struct {
	s        *server
	storage  *fake.Storage
	database *db.DB
	bot      int64 // the owner's storage bot
	relay    int64 // a second bot, for an isolated listening window
	user     int64 // the owner's Premium user account
}

func importFixtureFor(t *testing.T, database *db.DB) *importFixture {
	t.Helper()
	storage := fake.New(fake.Options{})
	store := accounts.NewStore(database, nil)
	s := &server{db: database, config: &config.Config{Kratos: testKratos()}, accounts: store,
		sessions: kratos.NewSessions(kratos.NewClient(sharedKratos().URL), nil),
		router:   accounts.NewRouter(store, nil), jobs: jobs.New(database, nil), storage: storage,
		activeParts: make(map[int64]int), uploadWork: make(chan struct{}, 3)}
	f := &importFixture{s: s, storage: storage, database: database}
	now := time.Now().UTC()
	f.exec(t, "INSERT INTO users (username,created_at) VALUES ('owner',?), ('other',?)", now, now)
	f.row(t, &f.bot, "INSERT INTO accounts (kind,label,owner_user_id,telegram_username,created_at) VALUES ('bot','relay',1,'RelayBot',?) RETURNING id", now)
	f.row(t, &f.relay, "INSERT INTO accounts (kind,label,owner_user_id,telegram_username,created_at) VALUES ('bot','relay2',1,'RelayBot2',?) RETURNING id", now)
	f.row(t, &f.user, "INSERT INTO accounts (kind,label,owner_user_id,is_premium,telegram_username,created_at) VALUES ('user','alice',1,TRUE,'alice',?) RETURNING id", now)
	var channel int64
	f.row(t, &channel, "INSERT INTO channels (telegram_id,owner_user_id,created_at) VALUES (100,1,?) RETURNING id", now)
	f.exec(t, "INSERT INTO account_channels (account_id,channel_id,is_admin) VALUES (?, ?, TRUE), (?, ?, TRUE)", f.bot, channel, f.user, channel)
	f.exec(t, "INSERT INTO settings (key,value_json,updated_at) VALUES (?,'null',?), ('runtime.dedup-min-bytes','0',?)", encryptionSetting, now, now)
	return f
}

func (f *importFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.s.db.ExecContext(t.Context(), f.s.db.Rebind(query), args...); err != nil {
		t.Fatal(err)
	}
}

func (f *importFixture) row(t *testing.T, dst any, query string, args ...any) {
	t.Helper()
	if err := f.s.db.QueryRowContext(t.Context(), f.s.db.Rebind(query), args...).Scan(dst); err != nil {
		t.Fatal(err)
	}
}

// handler exposes the import routes (plus node content) behind the regular
// session authentication, without the outer CSRF and routing wrapper.
func (f *importFixture) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/imports/sources", f.s.authenticated(f.s.importSources))
	mux.HandleFunc("GET /api/imports/accounts/{id}/dialogs", f.s.authenticated(f.s.browseImport))
	mux.HandleFunc("GET /api/imports/accounts/{id}/chats/{chatId}/files", f.s.authenticated(f.s.browseImport))
	mux.HandleFunc("POST /api/imports/bot", f.s.authenticated(f.s.startImport("bot")))
	mux.HandleFunc("POST /api/imports/account", f.s.authenticated(f.s.startImport("account")))
	mux.HandleFunc("GET /api/imports", f.s.authenticated(f.s.listImports))
	mux.HandleFunc("GET /api/imports/{id}", f.s.authenticated(f.s.importDetail))
	mux.HandleFunc("POST /api/imports/{id}/cancel", f.s.authenticated(f.s.importDetail))
	mux.HandleFunc("GET /api/nodes/{id}/content", f.s.authenticated(f.s.content))
	return mux
}

func (f *importFixture) login(t *testing.T, userID int64) *http.Cookie {
	t.Helper()
	identity := testIdentity([]string{"owner", "other"}[userID-1], "user")
	f.exec(t, "UPDATE users SET kratos_id=? WHERE id=?", identity.ID, userID)
	return sharedKratos().SignIn(sharedKratos().AddIdentity(identity))
}

// runJob executes the import worker for one session as the queue would.
func (f *importFixture) runJob(t *testing.T, sessionID int64) error {
	t.Helper()
	return f.s.runImport(t.Context(), &jobs.Job{Payload: json.RawMessage(strconv.FormatInt(sessionID, 10))})
}

type importDetailView struct {
	Session importSession `json:"session"`
	Items   []importItem  `json:"items"`
}

func (f *importFixture) detail(t *testing.T, h http.Handler, cookie *http.Cookie, id int64) importDetailView {
	t.Helper()
	res := phase1Request(t, h, cookie, "GET", "/api/imports/"+strconv.FormatInt(id, 10), "", http.StatusOK, "")
	var out importDetailView
	importDecode(t, res, &out)
	return out
}

func importDecode(t *testing.T, res *httptest.ResponseRecorder, out any) {
	t.Helper()
	if err := json.Unmarshal(res.Body.Bytes(), out); err != nil {
		t.Fatalf("decode %s: %v", res.Body.String(), err)
	}
}

func importStart(t *testing.T, h http.Handler, cookie *http.Cookie, path, body string) importSession {
	t.Helper()
	res := phase1Request(t, h, cookie, "POST", path, body, http.StatusCreated, "")
	var session importSession
	importDecode(t, res, &session)
	return session
}

func importFileJSON(message, name, mime string, size int64) string {
	return fmt.Sprintf(`{"message_id":%q,"filename":%q,"mime":%q,"size":%d}`, message, name, mime, size)
}

func TestImportSourcesAPI(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		h, owner := phase1API(t, database, &config.Config{})

		// The import endpoints require a session.
		phase1Request(t, h, nil, "GET", "/api/imports/sources", "", http.StatusUnauthorized, "unauthenticated")
		phase1Request(t, h, nil, "GET", "/api/imports", "", http.StatusUnauthorized, "unauthenticated")

		// Mutations require the CSRF header like every other JSON endpoint.
		r := httptest.NewRequest(http.MethodPost, "/api/imports/bot", strings.NewReader(`{"account_id":"1","target_parent_id":"0"}`))
		r.AddCookie(owner)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"csrf"`) {
			t.Fatalf("missing CSRF: got %d %s", w.Code, w.Body)
		}

		// Sources list the owner's bots and user accounts with vault status.
		phase1Request(t, h, owner, "POST", "/api/admin/accounts", `{"kind":"bot","token":"offline-test-token","label":"Relay"}`, http.StatusCreated, "")
		phase1SQL(t, database, "INSERT INTO accounts (kind,label,owner_user_id,is_premium,telegram_username,created_at) VALUES ('user','alice',1,TRUE,'alice',?)", time.Now().UTC())
		res := phase1Request(t, h, owner, "GET", "/api/imports/sources", "", http.StatusOK, "")
		var sources struct {
			EncryptionEnabled bool                `json:"encryption_enabled"`
			VaultLocked       bool                `json:"vault_locked"`
			Bots              []map[string]string `json:"bots"`
			Accounts          []map[string]string `json:"accounts"`
		}
		importDecode(t, res, &sources)
		if sources.EncryptionEnabled || sources.VaultLocked {
			t.Fatalf("vault status = enabled %v locked %v", sources.EncryptionEnabled, sources.VaultLocked)
		}
		if len(sources.Bots) != 1 || sources.Bots[0]["label"] != "Relay" || sources.Bots[0]["id"] == "" {
			t.Fatalf("bots = %+v", sources.Bots)
		}
		if len(sources.Accounts) != 1 || sources.Accounts[0]["username"] != "alice" || sources.Accounts[0]["id"] == "" {
			t.Fatalf("accounts = %+v", sources.Accounts)
		}

		// Another user sees only their own accounts.
		other := signIn(t, h, "other", "user")
		res = phase1Request(t, h, other, "GET", "/api/imports/sources", "", http.StatusOK, "")
		importDecode(t, res, &sources)
		if len(sources.Bots) != 0 || len(sources.Accounts) != 0 {
			t.Fatalf("other user sources = %+v", sources)
		}
	})
}

func TestImportBotSession(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := importFixtureFor(t, database)
		h, owner, other := f.handler(), f.login(t, 1), f.login(t, 2)

		// Only the owner's bot accounts can open a listening window.
		phase1Request(t, h, owner, "POST", "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.user, 10)), http.StatusNotFound, "not_found")
		phase1Request(t, h, other, "POST", "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.bot, 10)), http.StatusNotFound, "not_found")
		// Bot windows take no chat or selection.
		phase1Request(t, h, owner, "POST", "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0","chat_id":"5"}`, strconv.FormatInt(f.bot, 10)), http.StatusBadRequest, "invalid_import")

		session := importStart(t, h, owner, "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.bot, 10)))
		if session.Mode != "bot" || session.State != "listening" || session.Encrypt || session.Counts.Total != 0 || session.Path != "/" {
			t.Fatalf("session = %+v", session)
		}
		if session.Expires == nil || time.Until(*session.Expires) > 5*time.Minute+time.Second {
			t.Fatalf("listening window = %v", session.Expires)
		}

		// Forwarded files arrive through the bot inbox within the window.
		payload := []byte("forwarded payload")
		f.storage.PushBotInbox(tg.AccountID(f.bot), tg.ImportFile{ChatID: 4242, AccessHash: 99, MessageID: 7, Filename: "notes.txt", MIME: "text/plain"}, payload)
		// A message dated beyond the window and one without valid metadata are rejected.
		f.storage.PushBotInbox(tg.AccountID(f.bot), tg.ImportFile{ChatID: 4242, MessageID: 8, Filename: "late.txt", MIME: "text/plain", Date: time.Now().Add(10 * time.Minute).Unix()}, []byte("late"))
		f.storage.PushBotInbox(tg.AccountID(f.bot), tg.ImportFile{ChatID: 4242, MessageID: 9, Filename: "empty.txt", MIME: "text/plain", Date: time.Now().Unix()}, nil)

		detail := f.detail(t, h, owner, session.ID)
		if detail.Session.State != "listening" || detail.Session.LastError != "Invalid attachment metadata" {
			t.Fatalf("poll state = %+v", detail.Session)
		}
		if detail.Session.Counts.Total != 1 || detail.Session.Counts.Queued != 1 {
			t.Fatalf("counts = %+v", detail.Session.Counts)
		}
		if len(detail.Items) != 1 || detail.Items[0].State != "queued" || detail.Items[0].Filename != "notes.txt" ||
			detail.Items[0].Size != int64(len(payload)) || detail.Items[0].Node != nil {
			t.Fatalf("items = %+v", detail.Items)
		}

		// The import worker completes the item with a server-side copy.
		if err := f.runJob(t, session.ID); err != nil {
			t.Fatal(err)
		}
		detail = f.detail(t, h, owner, session.ID)
		// The window stays open for late forwards until the five minutes elapse.
		if detail.Session.State != "listening" || detail.Session.Counts.Completed != 1 {
			t.Fatalf("completed session = %+v", detail.Session)
		}
		if len(detail.Items) != 1 || detail.Items[0].State != "completed" || detail.Items[0].Node == nil || detail.Items[0].Error != "" {
			t.Fatalf("completed items = %+v", detail.Items)
		}

		// The published node matches the forward, at the chosen destination.
		nodeID := *detail.Items[0].Node
		var name, fold, mime string
		var size int64
		var encrypted bool
		var parent *int64
		if err := database.QueryRowContext(t.Context(), database.Rebind(
			`SELECT name, name_fold, COALESCE(mime,''), size, encrypted, parent_id FROM nodes WHERE id = ?`), nodeID).
			Scan(&name, &fold, &mime, &size, &encrypted, &parent); err != nil {
			t.Fatal(err)
		}
		if name != "notes.txt" || fold != textfold.FoldName(name) || mime != "text/plain" ||
			size != int64(len(payload)) || encrypted || parent != nil {
			t.Fatalf("node row = %q %q %q %d %v %v", name, fold, mime, size, encrypted, parent)
		}
		// A single unhashed part was posted on the storage channel.
		var partHash string
		var message, telegram int64
		f.row(t, &partHash, "SELECT p.part_hash FROM file_parts p WHERE p.node_id = ?", nodeID)
		if err := database.QueryRowContext(t.Context(), database.Rebind(
			`SELECT p.message_id, c.telegram_id FROM file_parts p JOIN channels c ON c.id = p.channel_id WHERE p.node_id = ?`), nodeID).
			Scan(&message, &telegram); err != nil {
			t.Fatal(err)
		}
		if partHash != caption.UnhashedPart || message <= 0 || telegram != 100 {
			t.Fatalf("part receipt = %q %d %d", partHash, message, telegram)
		}
		// The copy's caption carries the unhashed marker and the target path.
		msgs, err := f.storage.GetMessages(t.Context(), tg.AccountID(f.bot), 100, []int{int(message)})
		if err != nil || len(msgs) != 1 ||
			!strings.Contains(msgs[0].Caption, "ph=unhashed") || !strings.Contains(msgs[0].Caption, "/notes.txt") {
			t.Fatalf("caption = %+v (%v)", msgs, err)
		}
		// The node serves the original bytes.
		res := phase1Request(t, h, owner, "GET", "/api/nodes/"+strconv.FormatInt(nodeID, 10)+"/content", "", http.StatusOK, "")
		if !bytes.Equal(res.Body.Bytes(), payload) {
			t.Fatalf("content = %q", res.Body.String())
		}

		// Sessions are isolated per user.
		phase1Request(t, h, other, "GET", "/api/imports/"+strconv.FormatInt(session.ID, 10), "", http.StatusNotFound, "not_found")
		phase1Request(t, h, other, "POST", "/api/imports/"+strconv.FormatInt(session.ID, 10)+"/cancel", "", http.StatusNotFound, "not_found")
		var list struct {
			Sessions []importSession `json:"sessions"`
		}
		res = phase1Request(t, h, other, "GET", "/api/imports", "", http.StatusOK, "")
		importDecode(t, res, &list)
		if len(list.Sessions) != 0 {
			t.Fatalf("other user sessions = %+v", list.Sessions)
		}

		// A second window can be cancelled; queued items are skipped.
		second := importStart(t, h, owner, "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.relay, 10)))
		f.storage.PushBotInbox(tg.AccountID(f.relay), tg.ImportFile{ChatID: 5151, MessageID: 3, Filename: "cancel.txt", MIME: "text/plain"}, []byte("cancel me"))
		f.detail(t, h, owner, second.ID) // queue the forwarded file
		res = phase1Request(t, h, owner, "POST", "/api/imports/"+strconv.FormatInt(second.ID, 10)+"/cancel", "", http.StatusOK, "")
		var cancelled importSession
		importDecode(t, res, &cancelled)
		if cancelled.State != "cancelled" || cancelled.Counts.Total != 1 || cancelled.Counts.Queued != 0 {
			t.Fatalf("cancelled = %+v", cancelled)
		}
		detail = f.detail(t, h, owner, second.ID)
		if detail.Session.State != "cancelled" || len(detail.Items) != 1 || detail.Items[0].State != "skipped" {
			t.Fatalf("cancelled detail = %+v %+v", detail.Session, detail.Items)
		}
		// Cancelling a finished import conflicts.
		phase1Request(t, h, owner, "POST", "/api/imports/"+strconv.FormatInt(second.ID, 10)+"/cancel", "", http.StatusConflict, "import_active")

		// A window that outlives its deadline expires without items.
		third := importStart(t, h, owner, "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.relay, 10)))
		now := time.Now().UTC()
		f.exec(t, "UPDATE import_sessions SET created_at=?, expires_at=? WHERE id=?", now.Add(-10*time.Minute), now.Add(-5*time.Minute), third.ID)
		detail = f.detail(t, h, owner, third.ID)
		if detail.Session.State != "expired" || detail.Session.Counts.Total != 0 {
			t.Fatalf("expired = %+v", detail.Session)
		}
	})
}

func TestImportAccount(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := importFixtureFor(t, database)
		h, owner, other := f.handler(), f.login(t, 1), f.login(t, 2)
		acct := strconv.FormatInt(f.user, 10)
		chat := "-1000000000001"

		f.storage.SetDialogs(tg.AccountID(f.user), []tg.ImportDialog{
			{ChatID: -1000000000001, AccessHash: 11, Kind: "channel", Title: "Files", Username: "fileschan"},
			{ChatID: 42, AccessHash: 12, Kind: "user", Title: "Alice"},
		})

		// Dialog browsing is scoped to the owner's user accounts.
		phase1Request(t, h, other, "GET", "/api/imports/accounts/"+acct+"/dialogs", "", http.StatusNotFound, "not_found")
		phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+strconv.FormatInt(f.bot, 10)+"/dialogs", "", http.StatusNotFound, "not_found")
		phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+acct+"/dialogs?limit=0", "", http.StatusBadRequest, "invalid_limit")
		phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+acct+"/dialogs?limit=101", "", http.StatusBadRequest, "invalid_limit")
		res := phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+acct+"/dialogs?limit=1", "", http.StatusOK, "")
		var dialogs struct {
			Dialogs []map[string]string `json:"dialogs"`
		}
		importDecode(t, res, &dialogs)
		if len(dialogs.Dialogs) != 1 || dialogs.Dialogs[0]["chat_id"] != chat ||
			dialogs.Dialogs[0]["kind"] != "channel" || dialogs.Dialogs[0]["title"] != "Files" ||
			dialogs.Dialogs[0]["access_hash"] != "11" || dialogs.Dialogs[0]["username"] != "fileschan" {
			t.Fatalf("dialogs = %+v", dialogs.Dialogs)
		}

		// Chat files list newest first, honouring the offset and limit.
		add := func(message int64, name string) {
			f.storage.AddChatFile(tg.AccountID(f.user), tg.ImportFile{ChatID: -1000000000001, AccessHash: 11,
				MessageID: message, Filename: name, MIME: "application/octet-stream", Date: time.Now().Unix()}, []byte(name))
		}
		add(30, "a.bin")
		add(20, "b.bin")
		add(10, "c.bin")
		files := func(query string) []map[string]any {
			out := phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+acct+"/chats/"+chat+"/files"+query, "", http.StatusOK, "")
			var payload struct {
				Files []map[string]any `json:"files"`
			}
			importDecode(t, out, &payload)
			return payload.Files
		}
		got := files("?access_hash=11")
		if len(got) != 3 || got[0]["message_id"] != "30" || got[2]["message_id"] != "10" || got[0]["filename"] != "a.bin" {
			t.Fatalf("files = %+v", got)
		}
		if got := files("?access_hash=11&offset_id=20"); len(got) != 1 || got[0]["message_id"] != "10" {
			t.Fatalf("offset files = %+v", got)
		}
		if got := files("?access_hash=11&limit=1"); len(got) != 1 || got[0]["message_id"] != "30" {
			t.Fatalf("limited files = %+v", got)
		}
		if got := files("?access_hash=99"); len(got) != 0 {
			t.Fatalf("wrong hash files = %+v", got)
		}
		if got := files(""); len(got) != 0 {
			t.Fatalf("missing hash files = %+v", got)
		}
		phase1Request(t, h, owner, "GET", "/api/imports/accounts/"+acct+"/chats/abc/files?access_hash=11", "", http.StatusBadRequest, "invalid_id")

		start := func(body string) importSession {
			return importStart(t, h, owner, "/api/imports/account", body)
		}
		// The chat, selection and destination are validated.
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, acct), http.StatusBadRequest, "invalid_import")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, importFileJSON("0", "a.bin", "application/octet-stream", 5)),
			http.StatusBadRequest, "invalid_import")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, importFileJSON("30", "a.bin", "application/octet-stream", 0)),
			http.StatusBadRequest, "invalid_import")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, importFileJSON("30", "a/b.bin", "application/octet-stream", 5)),
			http.StatusBadRequest, "invalid_import")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, importFileJSON("30", "a.bin", "text/plain\nx", 5)),
			http.StatusBadRequest, "invalid_import")
		many := make([]string, 201)
		for i := range many {
			many[i] = importFileJSON(strconv.Itoa(i+1), "f.bin", "application/octet-stream", 5)
		}
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, strings.Join(many, ",")),
			http.StatusBadRequest, "invalid_import")
		// Encryption must be configured before it can be requested.
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","encrypt":true,"files":[%s]}`, acct, chat, importFileJSON("30", "a.bin", "application/octet-stream", 5)),
			http.StatusConflict, "encryption_disabled")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"99999","files":[%s]}`, acct, chat, importFileJSON("30", "a.bin", "application/octet-stream", 5)),
			http.StatusNotFound, "not_found")
		phase1Request(t, h, other, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, acct, chat, importFileJSON("30", "a.bin", "application/octet-stream", 5)),
			http.StatusNotFound, "not_found")
		phase1Request(t, h, owner, "POST", "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`, strconv.FormatInt(f.bot, 10), chat, importFileJSON("30", "a.bin", "application/octet-stream", 5)),
			http.StatusNotFound, "not_found")

		// A real selection queues one item per unique message.
		session := start(fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","chat_title":"Files","target_parent_id":"0","files":[%s,%s,%s]}`,
			acct, chat, importFileJSON("30", "a.bin", "application/octet-stream", 5),
			importFileJSON("20", "b.bin", "application/octet-stream", 5),
			importFileJSON("30", "a.bin", "application/octet-stream", 5)))
		if session.Mode != "account" || session.State != "queued" || session.Title != "Files" || session.Encrypt ||
			session.Counts.Total != 2 || session.Counts.Queued != 2 || session.Expires != nil {
			t.Fatalf("session = %+v", session)
		}
		detail := f.detail(t, h, owner, session.ID)
		if len(detail.Items) != 2 || detail.Items[0].Filename != "a.bin" || detail.Items[0].State != "queued" {
			t.Fatalf("items = %+v", detail.Items)
		}

		// The worker copies both files without downloading them.
		if err := f.runJob(t, session.ID); err != nil {
			t.Fatal(err)
		}
		detail = f.detail(t, h, owner, session.ID)
		if detail.Session.State != "completed" || detail.Session.Counts.Completed != 2 {
			t.Fatalf("completed session = %+v", detail.Session)
		}
		for _, item := range detail.Items {
			if item.State != "completed" || item.Node == nil || item.Error != "" {
				t.Fatalf("completed items = %+v", detail.Items)
			}
		}
		nodeA := *detail.Items[0].Node
		var stored int64
		var partHash string
		f.row(t, &stored, "SELECT stored_size FROM file_parts WHERE node_id = ?", nodeA)
		f.row(t, &partHash, "SELECT part_hash FROM file_parts WHERE node_id = ?", nodeA)
		if stored != 5 || partHash != caption.UnhashedPart {
			t.Fatalf("copied part = %d %q", stored, partHash)
		}
		res = phase1Request(t, h, owner, "GET", "/api/nodes/"+strconv.FormatInt(nodeA, 10)+"/content", "", http.StatusOK, "")
		if !bytes.Equal(res.Body.Bytes(), []byte("a.bin")) {
			t.Fatalf("content = %q", res.Body.String())
		}

		// The destination folder is honoured and reported in the session path.
		folder := storageNode(t, database, 1, nil, "Imports", "dir", "", 0, false, time.Now().UTC())
		folderSession := start(fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","chat_title":"Files","target_parent_id":%q,"files":[%s]}`,
			acct, chat, strconv.FormatInt(folder, 10), importFileJSON("10", "c.bin", "application/octet-stream", 5)))
		if folderSession.Path != "/Imports" {
			t.Fatalf("folder session path = %q", folderSession.Path)
		}
		if err := f.runJob(t, folderSession.ID); err != nil {
			t.Fatal(err)
		}
		detail = f.detail(t, h, owner, folderSession.ID)
		if len(detail.Items) != 1 || detail.Items[0].State != "completed" {
			t.Fatalf("folder items = %+v", detail.Items)
		}
		var parent *int64
		f.row(t, &parent, "SELECT parent_id FROM nodes WHERE id = ?", *detail.Items[0].Node)
		if parent == nil || *parent != folder {
			t.Fatalf("imported parent = %v", parent)
		}

		// A quota ceiling fails the item instead of importing it.
		f.exec(t, "UPDATE users SET quota_bytes=2 WHERE id=1")
		quotaSession := start(fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","files":[%s]}`,
			acct, chat, importFileJSON("20", "b.bin", "application/octet-stream", 5)))
		if err := f.runJob(t, quotaSession.ID); err != nil {
			t.Fatal(err)
		}
		detail = f.detail(t, h, owner, quotaSession.ID)
		if detail.Session.State != "failed" || detail.Session.Counts.Failed != 1 {
			t.Fatalf("quota session = %+v", detail.Session)
		}
		if len(detail.Items) != 1 || detail.Items[0].State != "failed" || detail.Items[0].Error != "Storage quota exceeded" {
			t.Fatalf("quota items = %+v", detail.Items)
		}
	})
}

func TestImportEncryption(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := importFixtureFor(t, database)
		h, owner := f.handler(), f.login(t, 1)

		// Drive encryption is enabled, but the master key is locked.
		f.exec(t, "UPDATE settings SET value_json='\"enabled\"' WHERE key=?", encryptionSetting)
		f.s.crypto = config.CryptoConfig{RequireUnlock: true, KeyFile: filepath.Join(t.TempDir(), "master.key")}
		f.exec(t, "UPDATE channels SET is_vault_published=TRUE, vault_message_id=1")

		res := phase1Request(t, h, owner, "GET", "/api/imports/sources", "", http.StatusOK, "")
		var sources struct {
			EncryptionEnabled bool `json:"encryption_enabled"`
			VaultLocked       bool `json:"vault_locked"`
		}
		importDecode(t, res, &sources)
		if !sources.EncryptionEnabled || !sources.VaultLocked {
			t.Fatalf("vault status = %+v", sources)
		}

		acct := strconv.FormatInt(f.user, 10)
		chat := "-1000000000001"
		payload := []byte("secret payload")
		f.storage.AddChatFile(tg.AccountID(f.user), tg.ImportFile{ChatID: -1000000000001, AccessHash: 11,
			MessageID: 50, Filename: "secret.bin", MIME: "application/octet-stream"}, payload)

		// A locked vault keeps the queued item waiting for the key.
		session := importStart(t, h, owner, "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","target_parent_id":"0","encrypt":true,"files":[%s]}`,
				acct, chat, importFileJSON("50", "secret.bin", "application/octet-stream", int64(len(payload)))))
		if !session.Encrypt || session.State != "queued" {
			t.Fatalf("session = %+v", session)
		}
		err := f.runJob(t, session.ID)
		var retry jobs.RetryAfter
		if !errors.As(err, &retry) {
			t.Fatalf("locked vault import = %v", err)
		}
		detail := f.detail(t, h, owner, session.ID)
		if detail.Session.State != "queued" || detail.Session.Counts.Queued != 1 {
			t.Fatalf("locked session = %+v", detail.Session)
		}
		if len(detail.Items) != 1 || detail.Items[0].State != "queued" || detail.Items[0].Error != "Master key locked" {
			t.Fatalf("locked items = %+v", detail.Items)
		}

		// Unlocking the drive lets the item stream through a TGDE re-upload.
		key, kerr := tgcrypto.NewMasterKey()
		if kerr != nil {
			t.Fatal(kerr)
		}
		f.s.unlockedKey = &key
		if err := f.runJob(t, session.ID); err != nil {
			t.Fatal(err)
		}
		detail = f.detail(t, h, owner, session.ID)
		if detail.Session.State != "completed" || detail.Session.Counts.Completed != 1 {
			t.Fatalf("encrypted session = %+v", detail.Session)
		}
		if len(detail.Items) != 1 || detail.Items[0].State != "completed" || detail.Items[0].Node == nil {
			t.Fatalf("encrypted items = %+v", detail.Items)
		}
		nodeID := *detail.Items[0].Node
		var encrypted bool
		var stored int64
		f.row(t, &encrypted, "SELECT encrypted FROM nodes WHERE id = ?", nodeID)
		f.row(t, &stored, "SELECT stored_size FROM file_parts WHERE node_id = ?", nodeID)
		if !encrypted || stored <= int64(len(payload)) {
			t.Fatalf("encrypted node = %v stored %d", encrypted, stored)
		}
		res = phase1Request(t, h, owner, "GET", "/api/nodes/"+strconv.FormatInt(nodeID, 10)+"/content", "", http.StatusOK, "")
		if !bytes.Equal(res.Body.Bytes(), []byte("secret payload")) {
			t.Fatalf("decrypted content = %q", res.Body.String())
		}
	})
}

func TestImportListAndDetailShapes(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		f := importFixtureFor(t, database)
		h, owner := f.handler(), f.login(t, 1)

		botSession := importStart(t, h, owner, "/api/imports/bot",
			fmt.Sprintf(`{"account_id":%q,"target_parent_id":"0"}`, strconv.FormatInt(f.bot, 10)))
		time.Sleep(5 * time.Millisecond)
		acct := strconv.FormatInt(f.user, 10)
		chat := "-1000000000001"
		accountSession := importStart(t, h, owner, "/api/imports/account",
			fmt.Sprintf(`{"account_id":%q,"chat_id":%q,"access_hash":"11","chat_title":"Files","target_parent_id":"0","files":[%s]}`,
				acct, chat, importFileJSON("1", "x.bin", "application/octet-stream", 1)))

		res := phase1Request(t, h, owner, "GET", "/api/imports", "", http.StatusOK, "")
		var list struct {
			Sessions []importSession `json:"sessions"`
		}
		importDecode(t, res, &list)
		if len(list.Sessions) != 2 {
			t.Fatalf("sessions = %+v", list.Sessions)
		}
		// Newest first, with the full session shape.
		if list.Sessions[0].ID != accountSession.ID || list.Sessions[1].ID != botSession.ID {
			t.Fatalf("order = %+v", list.Sessions)
		}
		bot, queued := list.Sessions[1], list.Sessions[0]
		if bot.Mode != "bot" || bot.State != "listening" || bot.BotUsername != "RelayBot" ||
			bot.Path != "/" || bot.Created.IsZero() || bot.Updated.IsZero() || bot.Expires == nil {
			t.Fatalf("bot session = %+v", bot)
		}
		if queued.Mode != "account" || queued.State != "queued" || queued.Title != "Files" ||
			queued.Counts.Total != 1 || queued.Counts.Queued != 1 || queued.Expires != nil {
			t.Fatalf("account session = %+v", queued)
		}

		detail := f.detail(t, h, owner, botSession.ID)
		if len(detail.Items) != 0 {
			t.Fatalf("bot items = %+v", detail.Items)
		}
		detail = f.detail(t, h, owner, accountSession.ID)
		if len(detail.Items) != 1 || detail.Items[0].Session != accountSession.ID ||
			detail.Items[0].Message != 1 || detail.Items[0].Size != 1 {
			t.Fatalf("account items = %+v", detail.Items)
		}

		// Invalid and unknown identifiers.
		phase1Request(t, h, owner, "GET", "/api/imports/abc", "", http.StatusBadRequest, "invalid_id")
		phase1Request(t, h, owner, "GET", "/api/imports/999999", "", http.StatusNotFound, "not_found")
		phase1Request(t, h, owner, "POST", "/api/imports/0/cancel", "", http.StatusBadRequest, "invalid_id")
	})
}

// An import whose job went dead gets another one, less and less often.
func TestImportResumesAfterDeadJob(t *testing.T) {
	dbtest.ForEachDialect(t, func(t *testing.T, database *db.DB) {
		ctx := t.Context()
		f := importFixtureFor(t, database)
		h, owner := f.handler(), f.login(t, 1)
		f.storage.AddChatFile(tg.AccountID(f.user), tg.ImportFile{ChatID: -1000000000001, AccessHash: 11,
			MessageID: 1, Filename: "a.bin", MIME: "application/octet-stream"}, []byte("data"))
		start := func() importSession {
			return importStart(t, h, owner, "/api/imports/account", fmt.Sprintf(`{"account_id":%q,"chat_id":"-1000000000001","access_hash":"11","target_parent_id":"0","files":[%s]}`,
				strconv.FormatInt(f.user, 10), importFileJSON("1", "a.bin", "application/octet-stream", 4)))
		}
		kill := func() {
			t.Helper()
			job, err := f.s.jobs.Claim(ctx, "crashed", []string{importJob}, time.Minute)
			if err != nil || job == nil {
				t.Fatalf("claim: %+v, %v", job, err)
			}
			if err := f.s.jobs.Dead(ctx, job.ID, "crashed", errors.New("attempts exhausted")); err != nil {
				t.Fatal(err)
			}
		}
		pending := func(after time.Duration) int {
			t.Helper()
			if err := f.s.rearmImports(ctx, time.Now().Add(after)); err != nil {
				t.Fatal(err)
			}
			var n int
			f.row(t, &n, "SELECT COUNT(*) FROM jobs WHERE kind=? AND state='pending'", importJob)
			return n
		}
		cancelled := start()
		kill()
		phase1Request(t, h, owner, "POST", fmt.Sprintf("/api/imports/%d/cancel", cancelled.ID), "", http.StatusOK, "")
		session := start()
		kill()
		// The process died in the middle of the file.
		f.exec(t, "UPDATE import_sessions SET state='running' WHERE id=?", session.ID)
		f.exec(t, "UPDATE import_items SET state='running' WHERE session_id=?", session.ID)

		if n := pending(50 * time.Minute); n != 0 {
			t.Fatalf("%d jobs right after the failure, want 0", n)
		}
		for range 2 { // a waiting job is enough
			if n := pending(61 * time.Minute); n != 1 {
				t.Fatalf("%d jobs an hour later, want 1", n)
			}
		}
		kill()
		if n := pending(110 * time.Minute); n != 0 {
			t.Fatalf("%d jobs soon after the second failure, want 0", n)
		}

		// The running server does it by itself.
		f.exec(t, "UPDATE jobs SET finished_at=? WHERE state='dead'", time.Now().UTC().Add(-3*time.Hour))
		defer f.s.startJobs(nil)()
		state := func(id int64) (state string) {
			f.row(t, &state, "SELECT state FROM import_sessions WHERE id=?", id)
			return
		}
		for deadline := time.Now().Add(30 * time.Second); state(session.ID) != "completed"; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("import still %s", state(session.ID))
			}
		}
		if got := state(cancelled.ID); got != "cancelled" {
			t.Fatalf("cancelled import became %s", got)
		}
	})
}
