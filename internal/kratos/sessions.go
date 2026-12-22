package kratos

import (
	"context"
	"crypto/sha256"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// CacheTTL is how long a whoami answer is reused. A session revoked elsewhere
// keeps working here for at most this long.
const CacheTTL = 20 * time.Second

const maxCacheEntries = 10_000

type cacheKey = [sha256.Size]byte

// Sessions resolves session cookies and remembers active ones for CacheTTL,
// keyed by the SHA-256 of the cookie. Failures are never cached.
type Sessions struct {
	client *Client
	now    func() time.Time
	flight singleflight.Group

	mu      sync.Mutex
	entries map[cacheKey]cacheEntry
	// ended holds the IDs of sessions that just signed out. An entry outlives
	// every whoami call already in flight, so a late answer cannot revive it.
	ended map[string]time.Time
}

type cacheEntry struct {
	session Session
	until   time.Time
}

// NewSessions returns an empty cache in front of c. now may be nil.
func NewSessions(c *Client, now func() time.Time) *Sessions {
	if now == nil {
		now = time.Now
	}
	return &Sessions{client: c, now: now, entries: make(map[cacheKey]cacheEntry), ended: make(map[string]time.Time)}
}

// Get returns the active session behind a cookie. Errors are those of
// Client.Whoami.
func (s *Sessions) Get(ctx context.Context, cookie string) (Session, error) {
	key := sha256.Sum256([]byte(cookie))
	s.mu.Lock()
	entry, ok := s.entries[key]
	s.mu.Unlock()
	if ok && s.now().Before(entry.until) {
		return entry.session, nil
	}
	return s.fetch(ctx, key, cookie)
}

// Refresh is Get without the cache, for facts that must be current.
func (s *Sessions) Refresh(ctx context.Context, cookie string) (Session, error) {
	return s.fetch(ctx, sha256.Sum256([]byte(cookie)), cookie)
}

func (s *Sessions) fetch(ctx context.Context, key cacheKey, cookie string) (Session, error) {
	// A page load fires several requests at once; they share one whoami call,
	// which must not die with whichever request happened to start it.
	result := s.flight.DoChan(string(key[:]), func() (any, error) {
		callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), requestTimeout)
		defer cancel()
		session, err := s.client.Whoami(callCtx, cookie)
		if err == nil && !s.store(key, session) {
			err = ErrNoSession
		}
		return session, err
	})
	select {
	case <-ctx.Done():
		return Session{}, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return Session{}, r.Err
		}
		return r.Val.(Session), nil
	}
}

// store caches session and reports whether it may still be used.
func (s *Sessions) store(key cacheKey, session Session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if until, ok := s.ended[session.ID]; ok && now.Before(until) {
		return false
	}
	until := now.Add(CacheTTL)
	if !session.ExpiresAt.IsZero() && session.ExpiresAt.Before(until) {
		until = session.ExpiresAt
	}
	if !now.Before(until) {
		return false
	}
	if len(s.entries) >= maxCacheEntries {
		s.sweep(now)
	}
	if len(s.entries) < maxCacheEntries {
		s.entries[key] = cacheEntry{session: session, until: until}
	}
	return true
}

// End forgets a session at once, whichever cookie it was seen with, and
// refuses it until every answer obtained before now has expired.
func (s *Sessions) End(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for key, entry := range s.entries {
		if entry.session.ID == id {
			delete(s.entries, key)
		}
	}
	s.sweep(now)
	s.ended[id] = now.Add(CacheTTL + requestTimeout)
}

func (s *Sessions) sweep(now time.Time) {
	for key, entry := range s.entries {
		if !now.Before(entry.until) {
			delete(s.entries, key)
		}
	}
	for id, until := range s.ended {
		if !now.Before(until) {
			delete(s.ended, id)
		}
	}
}
