// Package plan decides how a file is split into Telegram document parts and
// which account class uploads each part.
//
// All limits are on the stored (uploaded) size of a part, so encryption
// overhead is accounted for: an encrypted part costs one TagSize per started
// crypto block, and part 1 additionally carries the crypto.HeaderSize header.
// Split boundaries are whole multiples of contenthash.SegmentSize, which is a
// multiple of crypto.BlockSize, so they are also crypto block boundaries and
// the parts' stored sizes add up exactly to crypto.StoredSize(size).
package plan

import (
	"errors"
	"fmt"

	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
)

// Class is the kind of account allowed to upload a part.
type Class int

const (
	// ClassBot parts are uploaded by bot accounts.
	ClassBot Class = iota + 1
	// ClassPremium parts need a Premium user session (stored size above the
	// bot limit).
	ClassPremium
	// ClassAny parts prefer a Premium user session but bots are allowed.
	ClassAny
)

// Limits are maximum stored sizes in bytes. Plan rejects limits Telegram
// cannot honour: BotMaxStored above tg.BotMaxPieces pieces, PremiumMaxStored
// above tg.PremiumMaxPieces pieces, or PremiumMaxStored below BotMaxStored.
type Limits struct {
	BotMaxStored     int64 // largest part a bot may upload
	PremiumMaxStored int64 // largest part a Premium user session may upload
	SplitPartStored  int64 // target stored size of non-last parts when splitting
}

// DefaultLimits returns Telegram's limits: 2000 MiB for bots, 4000 MiB for
// Premium, and bot-sized split parts.
func DefaultLimits() Limits {
	return Limits{BotMaxStored: 2097152000, PremiumMaxStored: 4194304000, SplitPartStored: 2097152000}
}

// Part is one Telegram document of a file. Numbering starts at 1.
type Part struct {
	No           int
	PlainOffset  int64 // offset of the part's plaintext in the file
	PlainSize    int64
	StoredOffset int64 // offset in the concatenated stored stream (part 1 starts with the header when encrypted)
	StoredSize   int64
	Class        Class
}

// Span is a byte range within one part's stored bytes.
type Span struct {
	PartNo         int
	Offset, Length int64
}

const segment = int64(contenthash.SegmentSize)

// storedSize is the stored size of a part holding plain bytes. Part
// boundaries are block boundaries, so each part pays for its own blocks only.
func storedSize(plain int64, encrypted, first bool) int64 {
	if !encrypted {
		return plain
	}
	s := plain + (plain+crypto.BlockSize-1)/crypto.BlockSize*crypto.TagSize
	if first {
		s += crypto.HeaderSize
	}
	return s
}

// Plan splits a file of size plaintext bytes into parts. A zero-size file has
// no parts. A file that fits one bot part gets one ClassBot part; otherwise,
// if premium is available and it fits one Premium part, one ClassPremium part.
// Otherwise every part but the last holds the largest whole number of
// segments whose stored size is at most l.SplitPartStored, and all parts are
// ClassAny when premium is available, else ClassBot.
func Plan(size int64, encrypted, premiumAvailable bool, l Limits) ([]Part, error) {
	if size < 0 {
		return nil, fmt.Errorf("plan: negative size %d", size)
	}
	if l.SplitPartStored > l.BotMaxStored {
		return nil, errors.New("plan: SplitPartStored exceeds BotMaxStored")
	}
	if maxBot := int64(tg.BotMaxPieces) * tg.PieceSize; l.BotMaxStored > maxBot {
		return nil, fmt.Errorf("plan: BotMaxStored %d exceeds Telegram's bot limit %d", l.BotMaxStored, maxBot)
	}
	if maxPremium := int64(tg.PremiumMaxPieces) * tg.PieceSize; l.PremiumMaxStored > maxPremium {
		return nil, fmt.Errorf("plan: PremiumMaxStored %d exceeds Telegram's Premium limit %d", l.PremiumMaxStored, maxPremium)
	}
	if l.PremiumMaxStored < l.BotMaxStored {
		return nil, errors.New("plan: PremiumMaxStored is below BotMaxStored")
	}
	minLimit := storedSize(segment, encrypted, true)
	if l.BotMaxStored < minLimit || l.PremiumMaxStored < minLimit || l.SplitPartStored < minLimit {
		return nil, fmt.Errorf("plan: every limit must hold at least one segment (%d stored bytes)", minLimit)
	}
	if size == 0 {
		return nil, nil
	}

	whole := storedSize(size, encrypted, true)
	if whole <= l.BotMaxStored {
		return []Part{{No: 1, PlainSize: size, StoredSize: whole, Class: ClassBot}}, nil
	}
	if premiumAvailable && whole <= l.PremiumMaxStored {
		return []Part{{No: 1, PlainSize: size, StoredSize: whole, Class: ClassPremium}}, nil
	}

	return split(size, encrypted, splitClass(premiumAvailable), func(first bool) int64 {
		return maxSegments(l.SplitPartStored, encrypted, first)
	}), nil
}

const (
	// ParallelMinSize is the smallest file PlanParallel splits for parallel
	// upload.
	ParallelMinSize = 512 << 20
	// ParallelPartMin is the smallest plaintext part PlanParallel creates
	// when splitting a file Plan would keep in fewer parts.
	ParallelPartMin = 256 << 20
)

// PlanParallel is Plan for clients that upload a file's parts concurrently,
// such as the resumable browser API. A file of at least ParallelMinSize bytes
// that Plan keeps in fewer than ways parts is split on segment boundaries into
// at most ways parts of about equal size, each at least ParallelPartMin bytes
// except the last, so each part can upload through a different account.
// Every part stays within l.SplitPartStored and uses Plan's split class.
// ways below 2 or a smaller file returns Plan's result.
func PlanParallel(size int64, encrypted, premiumAvailable bool, l Limits, ways int) ([]Part, error) {
	parts, err := Plan(size, encrypted, premiumAvailable, l)
	if err != nil || ways < 2 || size < ParallelMinSize {
		return parts, err
	}
	n := min(int64(ways), size/ParallelPartMin)
	if int64(len(parts)) >= n {
		return parts, nil
	}
	segments := (size + segment - 1) / segment
	// The first part pays for the header, so its limit holds for every part.
	per := min((segments+n-1)/n, maxSegments(l.SplitPartStored, encrypted, true))
	return split(size, encrypted, splitClass(premiumAvailable), func(bool) int64 { return per }), nil
}

func splitClass(premiumAvailable bool) Class {
	if premiumAvailable {
		return ClassAny
	}
	return ClassBot
}

// split cuts size plaintext bytes into parts of segments(first) whole
// segments each; the last part holds the rest.
func split(size int64, encrypted bool, class Class, segments func(first bool) int64) []Part {
	var parts []Part
	var plainOff, storedOff int64
	for plainOff < size {
		first := len(parts) == 0
		plain := min(segments(first)*segment, size-plainOff)
		stored := storedSize(plain, encrypted, first)
		parts = append(parts, Part{
			No: len(parts) + 1, PlainOffset: plainOff, PlainSize: plain,
			StoredOffset: storedOff, StoredSize: stored, Class: class,
		})
		plainOff += plain
		storedOff += stored
	}
	return parts
}

// maxSegments is the largest n with storedSize(n*segment) <= limit (n >= 1
// is guaranteed by Plan's limit validation).
func maxSegments(limit int64, encrypted, first bool) int64 {
	return (limit - storedSize(0, encrypted, first)) / storedSize(segment, encrypted, false)
}

// LocateStored maps the stored-stream range [storedOff, storedOff+storedLen)
// onto the parts, returning one span per touched part in order. The range is
// clipped to the end of the stream; a zero or negative length, a negative
// offset, or an offset at or past the end yields no spans.
//
// parts must be ordered by No and contiguous in the stored stream (each
// StoredOffset is the previous part's StoredOffset+StoredSize, starting at
// 0), as Plan returns them; LocateStored does not check this.
func LocateStored(parts []Part, storedOff, storedLen int64) []Span {
	if storedOff < 0 || storedLen <= 0 {
		return []Span{}
	}
	end := storedOff + storedLen
	spans := []Span{}
	for _, p := range parts {
		pEnd := p.StoredOffset + p.StoredSize
		if pEnd <= storedOff {
			continue
		}
		if p.StoredOffset >= end {
			break
		}
		from := max(storedOff, p.StoredOffset)
		to := min(end, pEnd)
		spans = append(spans, Span{PartNo: p.No, Offset: from - p.StoredOffset, Length: to - from})
	}
	return spans
}
