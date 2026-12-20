package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"

	"github.com/gotd/td/tgerr"

	"github.com/GokhanOfficial/telegramdrive/internal/s3auth"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// bodyReadError marks a failure while reading the client's request body, so
// it is not mistaken for a Telegram transport error.
func bodyReadError(err error) error { return fmt.Errorf("%w: %w", errChunkBody, err) }

// clientReadTimeout reports a request body that stopped arriving within the
// read deadline. Clients such as rclone retry 408 responses.
func clientReadTimeout(err error) bool {
	if !errors.Is(err, errChunkBody) {
		return false
	}
	var timeout net.Error
	return errors.Is(err, os.ErrDeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout()
}

// telegramTransient reports a Telegram failure worth retrying shortly: a
// post whose outcome is being reconciled, a network failure, or a Telegram
// server-side RPC error. Client body errors never count.
func telegramTransient(err error) bool {
	if err == nil || errors.Is(err, errChunkBody) {
		return false
	}
	if errors.Is(err, tg.ErrOutcomeUnknown) {
		return true
	}
	if rpc, ok := tgerr.As(err); ok {
		return rpc.Code >= 500
	}
	var network net.Error
	return errors.As(err, &network)
}

// errorCategory names an error's class for logs. It never includes paths,
// file names, tokens or other request data.
func errorCategory(err error) string {
	var flood tg.FloodWait
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case clientReadTimeout(err):
		return "client_read_timeout"
	case errors.Is(err, s3auth.ErrPayloadDigest), errors.Is(err, s3auth.ErrBodyTooLarge), errors.Is(err, s3auth.ErrBodyIncomplete),
		errors.Is(err, errChunkBody):
		return "client_body"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, tg.ErrOutcomeUnknown):
		return "telegram_outcome_unknown"
	case errors.As(err, &flood):
		return "telegram_flood_wait"
	case errors.Is(err, tg.ErrForbidden), errors.Is(err, tg.ErrAuthRevoked):
		return "telegram_forbidden"
	case errors.Is(err, tg.ErrUploadIncomplete), errors.Is(err, tg.ErrUploadExpired), errors.Is(err, tg.ErrBadPiece),
		errors.Is(err, tg.ErrPieceMismatch):
		return "telegram_upload"
	case telegramTransient(err):
		return "telegram_transport"
	case errors.Is(err, errSpoolFull), errors.Is(err, errSpoolIO), errors.Is(err, errStageSize):
		return "spool"
	case errors.Is(err, sql.ErrNoRows), errors.Is(err, sql.ErrTxDone), errors.Is(err, sql.ErrConnDone):
		return "database"
	}
	if _, ok := tgerr.As(err); ok {
		return "telegram_rpc"
	}
	return "internal"
}

// errorAttrs are structured, data-free log attributes for err: its category,
// the Go type at the root of its chain, and a Telegram RPC error type.
func errorAttrs(err error) []any {
	root := err
	for {
		var next error
		switch e := root.(type) {
		case interface{ Unwrap() error }:
			next = e.Unwrap()
		case interface{ Unwrap() []error }:
			if inner := e.Unwrap(); len(inner) != 0 {
				next = inner[0]
			}
		}
		if next == nil {
			break
		}
		root = next
	}
	attrs := []any{"category", errorCategory(err), "error_type", fmt.Sprintf("%T", root)}
	if rpc, ok := tgerr.As(err); ok {
		// RPC types are Telegram's fixed error names, such as FILE_PARTS_INVALID.
		attrs = append(attrs, "telegram_error", rpc.Type, "telegram_code", rpc.Code)
	}
	return attrs
}
