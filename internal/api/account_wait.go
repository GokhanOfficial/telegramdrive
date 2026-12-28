package api

import (
	"context"
	"errors"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/accounts"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// accountWaitLimit bounds how long one step of a whole-body upload (routing or
// posting a part) waits for a Telegram account. The client cannot resume such
// an upload, so a short wait is cheaper than sending everything again.
var accountWaitLimit = 2 * time.Minute

const (
	// vaultPoll is the pause between two checks for a published vault.
	vaultPoll = 2 * time.Second
	// minAccountWait keeps a pause that ends right now from causing a busy loop.
	minAccountWait = 50 * time.Millisecond
)

// accountWait reports how long to wait before an operation that failed with
// err can be tried again. A send with an unknown outcome must be reconciled
// rather than repeated.
func accountWait(err error) (time.Duration, bool) {
	if err == nil || errors.Is(err, tg.ErrOutcomeUnknown) {
		return 0, false
	}
	if errors.Is(err, errVaultPending) {
		return vaultPoll, true
	}
	at, ok := pauseEnd(err)
	return max(time.Until(at), minAccountWait), ok
}

// waitForAccount repeats step while it fails with an error that retry accepts
// and that a wait can fix. It gives up with step's error rather than wait
// longer than accountWaitLimit in total.
func waitForAccount(ctx context.Context, retry func(error) bool, step func() error) error {
	left := accountWaitLimit
	for {
		err := step()
		wait, ok := accountWait(err)
		if !ok || wait > left || !retry(err) {
			return err
		}
		left -= wait
		if err := pause(ctx, wait); err != nil {
			return err
		}
	}
}

// noRoute reports that a part could not be routed. Together with
// ConfirmedPieces == 0 it means that no byte of the part was sent.
func noRoute(err error) bool {
	return errors.As(err, new(accounts.ErrNoAccount)) || errors.Is(err, errVaultPending)
}

func pause(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
