// Package kratos talks to the public API of an Ory Kratos server, which owns
// every browser credential and session. The drive only asks it whose session a
// cookie is, and registers identities for invitation links.
package kratos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SessionCookie is the cookie Kratos keeps the browser session in.
const SessionCookie = "ory_kratos_session"

const (
	requestTimeout   = 5 * time.Second
	maxResponseBytes = 1 << 20
	maxCookieBytes   = 8 << 10
)

var (
	// ErrNoSession means the cookie is not an active session.
	ErrNoSession = errors.New("kratos: no active session")
	// ErrSecondFactorRequired means the identity has a second factor that this
	// session has not used yet.
	ErrSecondFactorRequired = errors.New("kratos: second factor required")
	// ErrUnavailable means Kratos could not be reached or answered nonsense. It
	// says nothing about the session, so nobody must be signed out over it.
	ErrUnavailable = errors.New("kratos: unavailable")
)

// Session is an active Kratos session.
type Session struct {
	ID              string
	ExpiresAt       time.Time // zero when Kratos did not report one
	AuthenticatedAt time.Time // the last time the person proved who they are
	Identity        Identity
}

// Identity is the subset of a Kratos identity the drive reads.
type Identity struct {
	ID       string
	Email    string
	Username string
	Name     string
	// EmailVerified is true only when Kratos lists Email as a verified address.
	// People can edit their traits, so an unverified email proves nothing.
	EmailVerified bool
	// Role and LegacyCasdoorID come from metadata_public, which only the
	// Kratos admin API can write.
	Role            string
	LegacyCasdoorID string
}

// Client calls the Kratos public API over the internal network.
type Client struct {
	base string
	http *http.Client
}

// NewClient returns a Client for the internal URL of the public API.
func NewClient(internalURL string) *Client {
	return &Client{base: strings.TrimRight(internalURL, "/"), http: &http.Client{
		Timeout: requestTimeout,
		// Following a redirect could carry the session cookie somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type whoamiResponse struct {
	ID              string    `json:"id"`
	Active          bool      `json:"active"`
	ExpiresAt       time.Time `json:"expires_at"`
	AuthenticatedAt time.Time `json:"authenticated_at"`
	Identity        struct {
		ID     string `json:"id"`
		State  string `json:"state"`
		Traits struct {
			Email    looseString `json:"email"`
			Username looseString `json:"username"`
			Name     nameTrait   `json:"name"`
		} `json:"traits"`
		VerifiableAddresses []struct {
			Value    string `json:"value"`
			Verified bool   `json:"verified"`
			Via      string `json:"via"`
		} `json:"verifiable_addresses"`
		MetadataPublic json.RawMessage `json:"metadata_public"`
	} `json:"identity"`
}

// looseString reads a JSON string and treats any other type as empty, so an
// unusual identity schema can neither break sign-in nor be misread.
type looseString string

func (s *looseString) UnmarshalJSON(b []byte) error {
	var v string
	if json.Unmarshal(b, &v) == nil {
		*s = looseString(strings.TrimSpace(v))
	}
	return nil
}

// nameTrait accepts "Ada Lovelace" and {"first": "Ada", "last": "Lovelace"}.
type nameTrait string

func (n *nameTrait) UnmarshalJSON(b []byte) error {
	var v string
	var parts struct{ First, Last looseString }
	switch {
	case json.Unmarshal(b, &v) == nil:
		*n = nameTrait(strings.TrimSpace(v))
	case json.Unmarshal(b, &parts) == nil:
		*n = nameTrait(strings.TrimSpace(string(parts.First) + " " + string(parts.Last)))
	}
	return nil
}

// Whoami resolves a session cookie. It returns active sessions of active
// identities only; the errors are the three declared above.
func (c *Client) Whoami(ctx context.Context, cookie string) (Session, error) {
	if cookie == "" || len(cookie) > maxCookieBytes {
		return Session{}, ErrNoSession
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/sessions/whoami", nil)
	if err != nil {
		return Session{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	// Other cookies of this origin are none of Kratos's business.
	req.Header.Set("Cookie", SessionCookie+"="+cookie)
	status, body, err := c.do(req)
	if err != nil {
		return Session{}, err
	}
	switch status {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return Session{}, ErrNoSession
	case http.StatusForbidden:
		var e struct {
			Error struct {
				ID string `json:"id"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &e) == nil && e.Error.ID == "session_aal2_required" {
			return Session{}, ErrSecondFactorRequired
		}
		return Session{}, ErrNoSession
	default:
		return Session{}, fmt.Errorf("%w: whoami status %d", ErrUnavailable, status)
	}
	var w whoamiResponse
	if err := json.Unmarshal(body, &w); err != nil {
		return Session{}, fmt.Errorf("%w: decode whoami: %w", ErrUnavailable, err)
	}
	if !w.Active || w.ID == "" || w.Identity.ID == "" || (w.Identity.State != "" && w.Identity.State != "active") {
		return Session{}, ErrNoSession
	}
	id := Identity{ID: w.Identity.ID, Email: string(w.Identity.Traits.Email),
		Username: string(w.Identity.Traits.Username), Name: string(w.Identity.Traits.Name)}
	for _, a := range w.Identity.VerifiableAddresses {
		if a.Verified && a.Via == "email" && id.Email != "" && strings.EqualFold(a.Value, id.Email) {
			id.EmailVerified = true
		}
	}
	var meta struct {
		Role            looseString `json:"role"`
		LegacyCasdoorID looseString `json:"legacy_casdoor_id"`
	}
	if json.Unmarshal(w.Identity.MetadataPublic, &meta) == nil {
		id.Role, id.LegacyCasdoorID = string(meta.Role), string(meta.LegacyCasdoorID)
	}
	return Session{ID: w.ID, ExpiresAt: w.ExpiresAt, AuthenticatedAt: w.AuthenticatedAt, Identity: id}, nil
}

func (c *Client) do(req *http.Request) (int, []byte, error) {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, fmt.Errorf("%w: read response: %w", ErrUnavailable, err)
	}
	return resp.StatusCode, body, nil
}

var (
	// ErrIdentityExists means the email or username is already registered.
	ErrIdentityExists = errors.New("kratos: identity exists")
	// ErrEmailRejected means Kratos did not accept the email address.
	ErrEmailRejected = errors.New("kratos: email rejected")
	// ErrPasswordRejected means the password violates the Kratos policy.
	ErrPasswordRejected = errors.New("kratos: password rejected")
	// ErrRegistrationRejected covers every other refusal, including a server
	// that does not allow registration.
	ErrRegistrationRejected = errors.New("kratos: registration rejected")
)

// Registration is a new identity that signs in with a password.
type Registration struct{ Email, Username, Password string }

type flowMessage struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type registrationFlow struct {
	ID string `json:"id"`
	UI struct {
		Messages []flowMessage `json:"messages"`
		Nodes    []struct {
			Attributes struct {
				Name string `json:"name"`
			} `json:"attributes"`
			Messages []flowMessage `json:"messages"`
		} `json:"nodes"`
	} `json:"ui"`
}

// identifierTaken is the message "an account with the same identifier exists already".
const identifierTaken = 4000007

// Register creates an identity through the registration flow for API clients.
// The browser signs in on its own afterwards.
func (c *Client) Register(ctx context.Context, in Registration) (Identity, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/self-service/registration/api", nil)
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	status, body, err := c.do(req)
	if err != nil {
		return Identity{}, err
	}
	if status >= 400 && status < 500 {
		return Identity{}, ErrRegistrationRejected
	}
	var flow registrationFlow
	if status != http.StatusOK || json.Unmarshal(body, &flow) != nil || flow.ID == "" {
		return Identity{}, fmt.Errorf("%w: registration flow status %d", ErrUnavailable, status)
	}
	payload, err := json.Marshal(map[string]any{"method": "password", "password": in.Password,
		"traits": map[string]string{"email": in.Email, "username": in.Username}})
	if err != nil {
		return Identity{}, err
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost,
		c.base+"/self-service/registration?flow="+url.QueryEscape(flow.ID), bytes.NewReader(payload))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	status, body, err = c.do(req)
	if err != nil {
		return Identity{}, err
	}
	if status == http.StatusBadRequest {
		return Identity{}, registrationError(body)
	}
	var done struct {
		Identity struct {
			ID string `json:"id"`
		} `json:"identity"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &done) != nil || done.Identity.ID == "" {
		return Identity{}, fmt.Errorf("%w: registration status %d", ErrUnavailable, status)
	}
	return Identity{ID: done.Identity.ID, Email: in.Email, Username: in.Username}, nil
}

func registrationError(body []byte) error {
	var flow registrationFlow
	_ = json.Unmarshal(body, &flow)
	for _, m := range flow.UI.Messages {
		if m.ID == identifierTaken {
			return ErrIdentityExists
		}
	}
	for _, n := range flow.UI.Nodes {
		for _, m := range n.Messages {
			switch {
			case m.Type != "error":
			case n.Attributes.Name == "password":
				return ErrPasswordRejected
			case n.Attributes.Name == "traits.email":
				return ErrEmailRejected
			}
		}
	}
	return ErrRegistrationRejected
}
