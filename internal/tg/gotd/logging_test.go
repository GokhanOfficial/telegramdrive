package gotd

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/gotd/log"
)

func TestClientLoggerShowsLifecycleAtDebug(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug, slog.LevelError} {
		t.Run(level.String(), func(t *testing.T) {
			var output bytes.Buffer
			s := New(Config{}, nil, slog.New(slog.NewTextHandler(&output, &slog.HandlerOptions{Level: level})))
			logger := s.clientOptions(&account{id: 7}, Credentials{}, nil).Logger
			logger.Log(t.Context(), log.LevelDebug, "diagnostic")
			logger.Log(t.Context(), log.LevelInfo, "lifecycle")
			logger.Log(t.Context(), log.LevelWarn, "warning")
			logger.Log(t.Context(), log.LevelError, "failure")
			for message, want := range map[string]bool{
				"diagnostic": level == slog.LevelDebug,
				"lifecycle":  level == slog.LevelDebug,
				"warning":    level <= slog.LevelWarn,
				"failure":    true,
				"account=7":  true,
			} {
				if got := strings.Contains(output.String(), message); got != want {
					t.Errorf("log contains %q = %t, want %t: %s", message, got, want, output.String())
				}
			}
		})
	}
}
