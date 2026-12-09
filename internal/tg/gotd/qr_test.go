package gotd

import (
	"context"
	"fmt"
	"testing"

	"github.com/gotd/td/telegram/auth"
	tdtg "github.com/gotd/td/tg"
)

func TestQRPasswordRetry(t *testing.T) {
	want := &tdtg.AuthAuthorization{User: &tdtg.User{ID: 42}}
	got, err := checkQRPassword(t.Context(), func(_ context.Context, password string) (*tdtg.AuthAuthorization, error) {
		if password == "wrong" {
			return nil, fmt.Errorf("SRP check: %w", auth.ErrPasswordInvalid)
		}
		return want, nil
	}, func(_ context.Context, invalid bool) (string, error) {
		if invalid {
			return "correct", nil
		}
		return "wrong", nil
	})
	if err != nil || got != want {
		t.Fatalf("Telegram password retry failed: authorization=%v, err=%v", got, err)
	}
}
