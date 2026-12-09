package gotd

import (
	"context"
	"os"
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// liveEnv returns the live environment (see LoadLiveEnv). It skips unless
// TELEGRAMDRIVE_LIVE=1.
func liveEnv(t *testing.T) (s *Storage, bot, user tg.AccountID, peer tg.Peer) {
	t.Helper()
	if os.Getenv("TELEGRAMDRIVE_LIVE") != "1" {
		t.Skip("live Telegram test: set TELEGRAMDRIVE_LIVE=1")
	}
	env, err := LoadLiveEnv(context.Background())
	if err != nil {
		t.Fatalf("live env: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Storage.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return env.Storage, env.Bot, env.User, env.Peer
}
