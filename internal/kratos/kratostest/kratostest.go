// Package kratostest is an in-memory stand-in for the parts of the Ory Kratos
// public API the drive uses. Response shapes follow Kratos v1.3.1.
package kratostest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
)

// Identity is a fake Kratos identity.
type Identity struct {
	ID       string // generated when empty
	Email    string
	Username string
	Name     string
	Verified bool
	Password string
	Metadata map[string]any // metadata_public
	State    string         // "active" when empty
}

// Session is a fake session.
type Session struct {
	ID         string
	IdentityID string
	Active     bool
	// NeedsSecondFactor makes whoami answer session_aal2_required.
	NeedsSecondFactor bool
	ExpiresAt         time.Time
	AuthenticatedAt   time.Time
}

// Server is the fake. Its methods are safe for concurrent use.
type Server struct {
	*httptest.Server

	mu         sync.Mutex
	next       int
	identities map[string]*Identity
	sessions   map[string]*Session // by cookie value
	whoami     int
	down       bool
	noSignup   bool
	hold       chan struct{}
	last       *http.Request
}

// New starts a fake Kratos that stops with the test.
func New(t testing.TB) *Server {
	t.Helper()
	s := Start()
	t.Cleanup(s.Close)
	return s
}

// Start starts a fake Kratos that lives until Close.
func Start() *Server {
	s := &Server{identities: map[string]*Identity{}, sessions: map[string]*Session{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /sessions/whoami", s.handleWhoami)
	mux.HandleFunc("GET /self-service/registration/api", s.handleRegistrationFlow)
	mux.HandleFunc("POST /self-service/registration", s.handleRegister)
	mux.HandleFunc("GET /self-service/login/browser", func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "csrf_token_test", Value: "csrf", Path: "/"})
		reply(w, http.StatusOK, map[string]any{"id": "flow-1", "ui": map[string]any{"nodes": []any{}}})
	})
	mux.HandleFunc("POST /self-service/login", s.handleLogin)
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		down, hold := s.down, s.hold
		s.last = r.Clone(r.Context())
		s.mu.Unlock()
		if hold != nil && r.URL.Path == "/sessions/whoami" {
			// The answer is computed first and sent when the hold ends.
			recorded := httptest.NewRecorder()
			mux.ServeHTTP(recorded, r)
			<-hold
			w.WriteHeader(recorded.Code)
			_, _ = w.Write(recorded.Body.Bytes())
			return
		}
		if down {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	return s
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, id string) {
	reply(w, status, map[string]any{"error": map[string]any{"id": id, "code": status}})
}

// AddIdentity stores or replaces an identity and returns its ID.
func (s *Server) AddIdentity(id Identity) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addIdentity(id)
}

func (s *Server) addIdentity(id Identity) string {
	if id.ID == "" {
		s.next++
		id.ID = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.next)
	}
	s.identities[id.ID] = &id
	return id.ID
}

// Update changes an identity in place.
func (s *Server) Update(identityID string, change func(*Identity)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	change(s.identities[identityID])
}

// SignIn opens a session and returns its cookie.
func (s *Server) SignIn(identityID string) *http.Cookie {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signIn(identityID)
}

func (s *Server) signIn(identityID string) *http.Cookie {
	s.next++
	value := fmt.Sprintf("cookie-%d", s.next)
	now := time.Now()
	s.sessions[value] = &Session{ID: fmt.Sprintf("10000000-0000-4000-8000-%012d", s.next), IdentityID: identityID,
		Active: true, AuthenticatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
	return &http.Cookie{Name: kratos.SessionCookie, Value: value, Path: "/", HttpOnly: true}
}

// UpdateSession changes the session behind a cookie and returns a copy.
func (s *Server) UpdateSession(cookie *http.Cookie, change func(*Session)) Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	session := s.sessions[cookie.Value]
	change(session)
	return *session
}

// Revoke ends a session at Kratos only.
func (s *Server) Revoke(cookie *http.Cookie) {
	s.UpdateSession(cookie, func(session *Session) { session.Active = false })
}

// SetDown makes every request fail with 502.
func (s *Server) SetDown(down bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = down
}

// HoldWhoami makes whoami decide its answer at once but send it only after the
// returned function was called.
func (s *Server) HoldWhoami() (release func()) {
	hold := make(chan struct{})
	s.mu.Lock()
	s.hold = hold
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.hold = nil
		s.mu.Unlock()
		close(hold)
	}
}

// DisableRegistration turns sign-ups off.
func (s *Server) DisableRegistration() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noSignup = true
}

// WhoamiCalls counts the whoami requests so far.
func (s *Server) WhoamiCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.whoami
}

// LastRequest returns the most recent request, without its body.
func (s *Server) LastRequest() *http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *Server) handleWhoami(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.whoami++
	var session *Session
	if cookie, err := r.Cookie(kratos.SessionCookie); err == nil {
		session = s.sessions[cookie.Value]
	}
	if session == nil {
		fail(w, http.StatusUnauthorized, "session_inactive")
		return
	}
	if session.NeedsSecondFactor {
		fail(w, http.StatusForbidden, "session_aal2_required")
		return
	}
	id := s.identities[session.IdentityID]
	state := id.State
	if state == "" {
		state = "active"
	}
	reply(w, http.StatusOK, map[string]any{
		"id": session.ID, "active": session.Active,
		"expires_at": session.ExpiresAt, "authenticated_at": session.AuthenticatedAt,
		"identity": map[string]any{
			"id": id.ID, "state": state,
			"traits": map[string]any{"email": id.Email, "username": id.Username, "name": id.Name},
			"verifiable_addresses": []any{
				map[string]any{"value": strings.ToLower(id.Email), "verified": id.Verified, "via": "email"},
			},
			"metadata_public": id.Metadata,
		},
	})
}

func (s *Server) handleRegistrationFlow(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.noSignup {
		fail(w, http.StatusBadRequest, "self_service_flow_disabled")
		return
	}
	reply(w, http.StatusOK, map[string]any{"id": "reg-1", "ui": map[string]any{}})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Password string `json:"password"`
		Traits   struct{ Email, Username string }
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	node := func(name string) {
		reply(w, http.StatusBadRequest, map[string]any{"id": "reg-1", "ui": map[string]any{"nodes": []any{
			map[string]any{"attributes": map[string]any{"name": name},
				"messages": []any{map[string]any{"id": 4000001, "type": "error"}}},
		}}})
	}
	switch {
	case !strings.Contains(in.Traits.Email, "@"):
		node("traits.email")
		return
	case strings.Contains(in.Password, "breached"):
		node("password")
		return
	}
	for _, id := range s.identities {
		if strings.EqualFold(id.Email, in.Traits.Email) || strings.EqualFold(id.Username, in.Traits.Username) {
			reply(w, http.StatusBadRequest, map[string]any{"id": "reg-1", "ui": map[string]any{
				"messages": []any{map[string]any{"id": 4000007, "type": "error"}}}})
			return
		}
	}
	id := s.addIdentity(Identity{Email: in.Traits.Email, Username: in.Traits.Username, Password: in.Password})
	reply(w, http.StatusOK, map[string]any{"identity": map[string]any{"id": id}})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Identifier, Password string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range s.identities {
		if id.Password != "" && id.Password == in.Password &&
			(strings.EqualFold(id.Email, in.Identifier) || strings.EqualFold(id.Username, in.Identifier)) {
			http.SetCookie(w, s.signIn(id.ID))
			reply(w, http.StatusOK, map[string]any{"session": map[string]any{"active": true}})
			return
		}
	}
	reply(w, http.StatusBadRequest, map[string]any{"id": "flow-1", "ui": map[string]any{
		"messages": []any{map[string]any{"id": 4000006, "type": "error"}}}})
}
