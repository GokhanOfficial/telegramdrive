package kratos_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/kratos"
	"github.com/GokhanOfficial/telegramdrive/internal/kratos/kratostest"
)

func TestWhoami(t *testing.T) {
	server := kratostest.New(t)
	client := kratos.NewClient(server.URL + "/")
	id := server.AddIdentity(kratostest.Identity{Email: "Ada@Example.com", Username: "ada", Name: "Ada Lovelace", Verified: true,
		Metadata: map[string]any{"role": "admin", "legacy_casdoor_id": "legacy-1"}})
	cookie := server.SignIn(id)

	session, err := client.Whoami(t.Context(), cookie.Value)
	want := kratos.Identity{ID: id, Email: "Ada@Example.com", Username: "ada", Name: "Ada Lovelace",
		EmailVerified: true, Role: "admin", LegacyCasdoorID: "legacy-1"}
	if err != nil || session.Identity != want || session.ID == "" || time.Since(session.AuthenticatedAt) > time.Minute {
		t.Fatalf("active session = %+v, %v", session, err)
	}

	// Metadata of the wrong type must not turn into a role.
	server.Update(id, func(i *kratostest.Identity) {
		i.Verified = false
		i.Metadata = map[string]any{"role": []string{"admin"}}
	})
	if session, err = client.Whoami(t.Context(), cookie.Value); err != nil || session.Identity.Role != "" || session.Identity.EmailVerified {
		t.Fatalf("odd metadata = %+v, %v", session.Identity, err)
	}

	for name, value := range map[string]string{"missing": "", "unknown": "made-up"} {
		if _, err := client.Whoami(t.Context(), value); !errors.Is(err, kratos.ErrNoSession) {
			t.Errorf("%s cookie: %v", name, err)
		}
	}
	second := server.SignIn(id)
	server.UpdateSession(second, func(s *kratostest.Session) { s.NeedsSecondFactor = true })
	if _, err := client.Whoami(t.Context(), second.Value); !errors.Is(err, kratos.ErrSecondFactorRequired) {
		t.Errorf("first factor only: %v", err)
	}
	// Kratos answers 200 with active: false for these in some versions.
	server.Revoke(second)
	server.UpdateSession(second, func(s *kratostest.Session) { s.NeedsSecondFactor = false })
	if _, err := client.Whoami(t.Context(), second.Value); !errors.Is(err, kratos.ErrNoSession) {
		t.Errorf("inactive session: %v", err)
	}
	server.Update(id, func(i *kratostest.Identity) { i.State = "inactive" })
	if _, err := client.Whoami(t.Context(), cookie.Value); !errors.Is(err, kratos.ErrNoSession) {
		t.Errorf("inactive identity: %v", err)
	}
	server.SetDown(true)
	if _, err := client.Whoami(t.Context(), cookie.Value); !errors.Is(err, kratos.ErrUnavailable) {
		t.Errorf("server down: %v", err)
	}
}

func TestSessionsCache(t *testing.T) {
	server := kratostest.New(t)
	now := time.Now()
	sessions := kratos.NewSessions(kratos.NewClient(server.URL), func() time.Time { return now })
	id := server.AddIdentity(kratostest.Identity{Username: "ada"})
	cookie := server.SignIn(id)
	get := func(want error) {
		t.Helper()
		if _, err := sessions.Get(t.Context(), cookie.Value); !errors.Is(err, want) {
			t.Fatalf("Get = %v, want %v", err, want)
		}
	}
	get(nil)
	server.Revoke(cookie)
	get(nil)
	if calls := server.WhoamiCalls(); calls != 1 {
		t.Fatalf("%d whoami calls inside the TTL", calls)
	}
	now = now.Add(kratos.CacheTTL)
	get(kratos.ErrNoSession)

	// An outage is not remembered and never outlives the cached answer.
	cookie = server.SignIn(id)
	server.SetDown(true)
	get(kratos.ErrUnavailable)
	server.SetDown(false)
	get(nil)

	// A session never outlives its own expiry.
	cookie = server.SignIn(id)
	server.UpdateSession(cookie, func(s *kratostest.Session) { s.ExpiresAt = now.Add(5 * time.Second) })
	get(nil)
	now = now.Add(5 * time.Second)
	get(kratos.ErrNoSession)
}

func TestSessionsEndIsImmediate(t *testing.T) {
	server := kratostest.New(t)
	sessions := kratos.NewSessions(kratos.NewClient(server.URL), nil)
	cookie := server.SignIn(server.AddIdentity(kratostest.Identity{Username: "ada"}))
	session, err := sessions.Get(t.Context(), cookie.Value)
	if err != nil {
		t.Fatal(err)
	}
	// A whoami call that started before the logout answers after it.
	release := server.HoldWhoami()
	late := make(chan error, 1)
	go func() {
		_, err := sessions.Refresh(context.Background(), cookie.Value)
		late <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); server.WhoamiCalls() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("whoami was not called")
		}
	}
	sessions.End(session.ID)
	release()
	if err := <-late; !errors.Is(err, kratos.ErrNoSession) {
		t.Fatalf("late answer revived the session: %v", err)
	}
	if _, err := sessions.Get(t.Context(), cookie.Value); !errors.Is(err, kratos.ErrNoSession) {
		t.Fatalf("ended session: %v", err)
	}
}

func TestSessionsShareOneCall(t *testing.T) {
	server := kratostest.New(t)
	sessions := kratos.NewSessions(kratos.NewClient(server.URL), nil)
	cookie := server.SignIn(server.AddIdentity(kratostest.Identity{Username: "ada"}))
	release := server.HoldWhoami()
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if _, err := sessions.Get(context.Background(), cookie.Value); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	release()
	wg.Wait()
	if calls := server.WhoamiCalls(); calls != 1 {
		t.Fatalf("%d whoami calls for one page load", calls)
	}
}

func TestRegister(t *testing.T) {
	server := kratostest.New(t)
	client := kratos.NewClient(server.URL)
	in := kratos.Registration{Email: "ada@example.com", Username: "ada", Password: "a long password"}
	id, err := client.Register(t.Context(), in)
	if err != nil || id.ID == "" || id.EmailVerified {
		t.Fatalf("Register = %+v, %v", id, err)
	}
	for name, test := range map[string]struct {
		in   kratos.Registration
		want error
	}{
		"taken":         {in, kratos.ErrIdentityExists},
		"bad email":     {kratos.Registration{Email: "nope", Username: "b", Password: "x"}, kratos.ErrEmailRejected},
		"weak password": {kratos.Registration{Email: "b@example.com", Username: "b", Password: "breached"}, kratos.ErrPasswordRejected},
	} {
		if _, err := client.Register(t.Context(), test.in); !errors.Is(err, test.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	server.DisableRegistration()
	if _, err := client.Register(t.Context(), in); !errors.Is(err, kratos.ErrRegistrationRejected) {
		t.Errorf("registration disabled: %v", err)
	}
}
