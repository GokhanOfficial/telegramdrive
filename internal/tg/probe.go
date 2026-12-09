package tg

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// probeWindow is how many consecutive ids probeByReading asks
	// GetMessages for per call.
	probeWindow = 100
	// probeEmptyRun is how many consecutive empty full-width probes end
	// probeByReading's exponential phase. More than one lets the search step over holes
	// (deleted messages) wider than a window.
	probeEmptyRun = 3
	// maxMessageID bounds the search; message ids are 32-bit.
	maxMessageID = math.MaxInt32
	// probeDeleteTimeout bounds the deletion of the probe message, which
	// does not stop when the caller's context is canceled.
	probeDeleteTimeout = 30 * time.Second
)

// ErrProbeApproximate: ProbeTopMessageID could not post its probe and
// searched with GetMessages instead. The returned id is still the best
// bound found, but newer messages may lie above it (behind a long run of
// deleted ones), so a recovery scan bounded by it is partial and must be
// reported as such.
var ErrProbeApproximate = errors.New("tg: top message id is approximate")

// probePrefix starts every probe text; 16 random hex digits follow.
const probePrefix = "#tgdprobe "

// probeMarkerLen is the length of the random marker of a probe text.
const probeMarkerLen = 16

// newProbeText returns a probe text with a fresh random marker, so that a
// probe left behind (a failed delete, a crash) is recognizable and two
// probes are never confused.
func newProbeText() string {
	var b [probeMarkerLen / 2]byte
	_, _ = rand.Read(b[:]) // crypto/rand does not fail
	return probePrefix + hex.EncodeToString(b[:])
}

// IsProbeText reports whether text is the text of a ProbeTopMessageID
// probe: "#tgdprobe " followed by 16 lowercase hex digits.
func IsProbeText(text string) bool {
	marker, ok := strings.CutPrefix(text, probePrefix)
	if !ok || len(marker) != probeMarkerLen {
		return false
	}
	for _, c := range marker {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ProbeTopMessageID returns the highest message id assigned in peer before
// the call (that message may since have been deleted), or 0 for a channel
// that never had a message. It works for bots, which cannot read channel
// history.
//
// It posts a probe text message (see IsProbeText), which gets the next id
// N, deletes it and returns N-1; message ids in a channel are assigned in
// sequence, so this is exact however many messages were deleted. The probe
// is deleted even if ctx is canceled after the send (the delete has its own
// 30s timeout); if the delete fails, the error is returned so that the
// caller notices the stray message, which its marker identifies.
//
// Only if the account may not post (tg.ErrForbidden) does it fall back to
// searching with GetMessages (see probeByReading), which can miss messages
// above a long run of deleted ones. That result is returned together with
// ErrProbeApproximate: callers that need an exact bound (a full recovery)
// must check errors.Is(err, ErrProbeApproximate) and treat the value as a
// partial bound rather than as a failure or as exact.
func ProbeTopMessageID(ctx context.Context, s Storage, acct AccountID, peer Peer) (int, error) {
	m, err := s.SendText(ctx, acct, peer, newProbeText())
	if errors.Is(err, ErrForbidden) {
		top, err := probeByReading(ctx, s, acct, peer.ChannelID)
		if err != nil {
			return 0, err
		}
		return top, ErrProbeApproximate
	}
	if err != nil {
		return 0, err
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeDeleteTimeout)
	defer cancel()
	if err := s.DeleteMessages(dctx, acct, peer.ChannelID, []int{m.Ref.MessageID}); err != nil {
		return 0, fmt.Errorf("tg: delete probe message %d in channel %d: %w", m.Ref.MessageID, peer.ChannelID, err)
	}
	return m.Ref.MessageID - 1, nil
}

// probeByReading finds the highest existing message id in channel, or 0 if
// it finds no message, using only GetMessages.
//
// A probe at id p asks for the window of ids (p-probeWindow, p] and counts
// as a hit if any of them exists. Probes run at p = 1, 2, 4, … until
// probeEmptyRun consecutive full-width windows are empty, then a binary
// search narrows the gap between the last hit and the first empty probe
// after it to under a window. The result is the highest id any probe
// returned.
//
// Limitation: holes (deleted messages) narrower than a window never mislead
// the search, but wider ones do unless a later power-of-two window happens
// to land on surviving messages before probeEmptyRun empty probes in a row.
// A long deleted run, such as a trash purge, can therefore hide every newer
// message, and a hole inside the binary search range can lower the result.
func probeByReading(ctx context.Context, s Storage, acct AccountID, channel int64) (int, error) {
	top := 0
	hit := func(p int) (bool, error) {
		ids := make([]int, 0, probeWindow)
		for id := max(1, p-probeWindow+1); id <= p; id++ {
			ids = append(ids, id)
		}
		msgs, err := s.GetMessages(ctx, acct, channel, ids)
		if err != nil {
			return false, err
		}
		for _, m := range msgs {
			top = max(top, m.Ref.MessageID)
		}
		return len(msgs) > 0, nil
	}

	// lo is the highest probe that hit (0: none); hi is the first probe
	// above lo whose window was empty.
	lo, hi := 0, maxMessageID+1
	empty := 0
	for p := 1; empty < probeEmptyRun; p = min(2*p, maxMessageID) {
		ok, err := hit(p)
		if err != nil {
			return 0, err
		}
		if ok {
			lo, hi, empty = p, maxMessageID+1, 0
		} else {
			hi = min(hi, p)
			if p >= probeWindow {
				empty++
			}
		}
		if p == maxMessageID {
			break
		}
	}
	if lo == 0 {
		return 0, nil
	}
	// No message lies in (lo, hi) once the gap fits in hi's empty window.
	for hi-lo > probeWindow {
		mid := lo + (hi-lo)/2
		ok, err := hit(mid)
		if err != nil {
			return 0, err
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	return top, nil
}
