package gotd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"

	"github.com/gotd/td/pool"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// forbiddenErrors mean that the account may not act on the channel.
var forbiddenErrors = []string{
	"CHANNEL_PRIVATE",
	"CHAT_ADMIN_REQUIRED",
	"CHAT_WRITE_FORBIDDEN",
	"USER_BANNED_IN_CHANNEL",
}

// revokedTokenErrors mean that a bot token no longer signs in.
var revokedTokenErrors = []string{"ACCESS_TOKEN_INVALID", "ACCESS_TOKEN_EXPIRED"}

// mapErr turns Telegram RPC errors into the errors of package tg:
// FLOOD_WAIT_X (and FLOOD_PREMIUM_WAIT_X) into tg.FloodWait, permission
// errors into tg.ErrForbidden, MESSAGE_ID_INVALID into tg.ErrNotFound, lost
// authorizations and rejected bot tokens into tg.ErrAuthRevoked, incomplete
// uploads into tg.ErrUploadIncomplete and RANDOM_ID_DUPLICATE (a send that
// may already have been posted) into tg.ErrOutcomeUnknown. The mapped errors
// wrap err, so context such as the channel and the RPC error is kept.
// MESSAGE_NOT_MODIFIED, returned only by edits that change nothing, becomes
// nil. Other errors, and errors mapped already, are returned unchanged.
func mapErr(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || isMapped(err) {
		return err
	}
	if d, ok := tgerr.AsFloodWait(err); ok {
		rpcErr, _ := tgerr.As(err)
		return fmt.Errorf("%w: %w", tg.FloodWait{Seconds: int(d.Seconds()), Type: rpcErr.Type}, err)
	}
	if telegram.IsAuthLost(err) || isDeactivated(err) || tgerr.Is(err, revokedTokenErrors...) {
		return fmt.Errorf("%w: %w", tg.ErrAuthRevoked, err)
	}
	rpcErr, ok := tgerr.As(err)
	if !ok {
		return err
	}
	switch {
	case rpcErr.IsOneOf(forbiddenErrors...):
		return fmt.Errorf("%w: %w", tg.ErrForbidden, err)
	case rpcErr.IsType("MESSAGE_ID_INVALID"):
		return fmt.Errorf("%w: %w", tg.ErrNotFound, err)
	case rpcErr.IsOneOf("FILE_PARTS_INVALID", "FILE_PART_MISSING"):
		return fmt.Errorf("%w: %w", tg.ErrUploadIncomplete, err)
	case rpcErr.IsType("RANDOM_ID_DUPLICATE"):
		return fmt.Errorf("%w: %w", tg.ErrOutcomeUnknown, err)
	case rpcErr.IsType("MESSAGE_NOT_MODIFIED"):
		return nil
	}
	return err
}

// isMapped reports whether err already carries a tg error.
func isMapped(err error) bool {
	var fw tg.FloodWait
	return errors.As(err, &fw) ||
		errors.Is(err, tg.ErrForbidden) || errors.Is(err, tg.ErrNotFound) ||
		errors.Is(err, tg.ErrAuthRevoked) || errors.Is(err, tg.ErrUploadIncomplete) ||
		errors.Is(err, tg.ErrOutcomeUnknown) || errors.Is(err, tg.ErrBadPiece)
}

// isDeactivated matches USER_DEACTIVATED and its variants.
func isDeactivated(err error) bool {
	rpcErr, ok := tgerr.As(err)
	return ok && strings.HasPrefix(rpcErr.Type, "USER_DEACTIVATED")
}

// isTransient reports whether err is a network failure or a temporary
// server error after which the same request may succeed.
func isTransient(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if rpcErr, ok := tgerr.As(err); ok {
		return rpcErr.Code == 500 || rpcErr.Code == -503 ||
			rpcErr.IsOneOf("RPC_CALL_FAIL", "RPC_MCGET_FAIL", "TIMEOUT")
	}
	var netErr net.Error
	return errors.Is(err, pool.ErrConnDead) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.As(err, &netErr)
}
