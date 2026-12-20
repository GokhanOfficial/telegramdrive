package plan

import (
	"testing"

	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/crypto"
)

const seg = int64(contenthash.SegmentSize)

func mustPlan(t *testing.T, size int64, enc, premium bool, l Limits) []Part {
	t.Helper()
	parts, err := Plan(size, enc, premium, l)
	if err != nil {
		t.Fatalf("Plan(%d, enc=%v, premium=%v): %v", size, enc, premium, err)
	}
	return parts
}

// checkInvariants verifies numbering, contiguity, stored-size accounting and
// the per-part limit for any plan.
func checkInvariants(t *testing.T, parts []Part, size int64, enc bool, l Limits) {
	t.Helper()
	var plainOff, storedOff int64
	for i, p := range parts {
		if p.No != i+1 {
			t.Fatalf("part %d: No = %d", i, p.No)
		}
		if p.PlainOffset != plainOff || p.StoredOffset != storedOff {
			t.Fatalf("part %d: offsets plain=%d stored=%d, want %d/%d", p.No, p.PlainOffset, p.StoredOffset, plainOff, storedOff)
		}
		if p.PlainSize <= 0 {
			t.Fatalf("part %d: plain size %d", p.No, p.PlainSize)
		}
		want := p.PlainSize
		if enc {
			want += (p.PlainSize + crypto.BlockSize - 1) / crypto.BlockSize * crypto.TagSize
			if p.No == 1 {
				want += crypto.HeaderSize
			}
		}
		if p.StoredSize != want {
			t.Fatalf("part %d: stored %d, want %d", p.No, p.StoredSize, want)
		}
		limit := l.BotMaxStored
		if p.Class == ClassPremium {
			limit = l.PremiumMaxStored
		}
		if len(parts) > 1 {
			limit = l.SplitPartStored
			if i < len(parts)-1 && p.PlainSize%seg != 0 {
				t.Fatalf("part %d: non-last plain size %d not a segment multiple", p.No, p.PlainSize)
			}
		}
		if p.StoredSize > limit {
			t.Fatalf("part %d: stored %d exceeds limit %d", p.No, p.StoredSize, limit)
		}
		plainOff += p.PlainSize
		storedOff += p.StoredSize
	}
	if plainOff != size {
		t.Fatalf("sum plain = %d, want %d", plainOff, size)
	}
	wantStored := size
	if enc && size > 0 {
		wantStored = crypto.StoredSize(size)
	}
	if storedOff != wantStored {
		t.Fatalf("sum stored = %d, want %d", storedOff, wantStored)
	}
}

func TestBoundariesUnencrypted(t *testing.T) {
	l := DefaultLimits()

	for _, premium := range []bool{false, true} {
		// Exactly at the bot limit stays on a bot even when premium exists.
		p := mustPlan(t, 2097152000, false, premium, l)
		if len(p) != 1 || p[0].Class != ClassBot || p[0].StoredSize != 2097152000 {
			t.Fatalf("exact bot max (premium=%v): %+v", premium, p)
		}
	}

	p := mustPlan(t, 2097152001, false, true, l)

	if len(p) != 1 || p[0].Class != ClassPremium {
		t.Fatalf("bot max+1 with premium: %+v", p)
	}

	p = mustPlan(t, 2097152001, false, false, l)
	if len(p) != 2 {
		t.Fatalf("bot max+1 without premium: %d parts", len(p))
	}
	if p[0].PlainSize != 250*seg { // 250*SegmentSize == 2097152000
		t.Fatalf("part 1 plain = %d, want 250 segments", p[0].PlainSize)
	}
	if p[1].PlainSize != 1 {
		t.Fatalf("part 2 plain = %d, want 1", p[1].PlainSize)
	}
	for _, x := range p {
		if x.Class != ClassBot {
			t.Fatalf("part %d class %v, want ClassBot", x.No, x.Class)
		}
	}
	checkInvariants(t, p, 2097152001, false, l)
}

func TestBoundariesEncrypted(t *testing.T) {
	l := DefaultLimits()
	p := mustPlan(t, 2097152000, true, false, l)
	if len(p) != 2 {
		t.Fatalf("encrypted bot max: %d parts, want 2", len(p))
	}
	if p[0].PlainSize != 249*seg {
		t.Fatalf("part 1 plain = %d, want %d", p[0].PlainSize, 249*seg)
	}
	if p[0].StoredSize > 2097152000 {
		t.Fatalf("part 1 stored %d > bot max", p[0].StoredSize)
	}
	if p[0].Class != ClassBot || p[1].Class != ClassBot {
		t.Fatalf("classes %v/%v, want ClassBot", p[0].Class, p[1].Class)
	}
	checkInvariants(t, p, 2097152000, true, l)

	// Largest encrypted file that still fits one bot part: stored == limit
	// would need a non-integral plain size, so check plain sizes around it.
	p = mustPlan(t, 249*seg, true, false, l)
	if len(p) != 1 || p[0].Class != ClassBot {
		t.Fatalf("249 segments encrypted: %+v", p)
	}

	// Encrypted with premium: overhead pushes it past the bot limit only.
	p = mustPlan(t, 2097152000, true, true, l)
	if len(p) != 1 || p[0].Class != ClassPremium || p[0].StoredSize != crypto.StoredSize(2097152000) {
		t.Fatalf("encrypted bot max with premium: %+v", p)
	}
}

func TestPremiumLimitEncrypted(t *testing.T) {
	l := DefaultLimits()
	// Plain exactly the premium limit: encrypted overhead must force a split.
	p := mustPlan(t, 4194304000, true, true, l)
	if len(p) < 2 {
		t.Fatalf("encrypted premium max must split, got %d parts", len(p))
	}
	for _, x := range p {
		if x.Class != ClassAny {
			t.Fatalf("part %d class %v, want ClassAny", x.No, x.Class)
		}
	}
	checkInvariants(t, p, 4194304000, true, l)

	p = mustPlan(t, 4194304000, false, true, l)
	if len(p) != 1 || p[0].Class != ClassPremium {
		t.Fatalf("unencrypted premium max: %+v", p)
	}
}

func TestLargeFile(t *testing.T) {
	const size = 62597101568
	l := DefaultLimits()
	p := mustPlan(t, size, false, true, l)
	if len(p) != 30 {
		t.Fatalf("%d parts, want 30", len(p))
	}
	for _, x := range p {
		if x.Class != ClassAny {
			t.Fatalf("part %d class %v, want ClassAny", x.No, x.Class)
		}
	}
	checkInvariants(t, p, size, false, l)
}

func TestZero(t *testing.T) {
	for _, enc := range []bool{false, true} {
		p, err := Plan(0, enc, true, DefaultLimits())
		if err != nil || len(p) != 0 {
			t.Fatalf("enc=%v: parts=%v err=%v", enc, p, err)
		}
	}
}

func TestStoredSumInvariant(t *testing.T) {
	// Small limits so many sizes exercise splitting cheaply: split parts hold
	// at most 3 segments' worth of stored bytes.
	small := Limits{BotMaxStored: 3*seg + 4096, PremiumMaxStored: 5 * seg, SplitPartStored: 3*seg + 4096}
	bs := int64(crypto.BlockSize)
	sizes := []int64{1, 2, bs - 1, bs, bs + 1, 2 * bs, seg - 1, seg, seg + 1, 2 * seg, 3 * seg, 3*seg + 1,
		4 * seg, 5 * seg, 5*seg + bs, 6 * seg, 7*seg + 12345, 20 * seg, 20*seg + 1}
	for _, l := range []Limits{small, DefaultLimits()} {
		for _, enc := range []bool{false, true} {
			for _, premium := range []bool{false, true} {
				for _, size := range sizes {
					p := mustPlan(t, size, enc, premium, l)
					checkInvariants(t, p, size, enc, l)
				}
			}
		}
	}
	for _, enc := range []bool{false, true} {
		for _, size := range []int64{2097152000, 2097152001, 4194304000, 4194304001, 62597101568, 250 * seg, 500 * seg} {
			for _, premium := range []bool{false, true} {
				p := mustPlan(t, size, enc, premium, DefaultLimits())
				checkInvariants(t, p, size, enc, DefaultLimits())
			}
		}
	}
}

func TestSplitUsesLargestSegmentMultiple(t *testing.T) {
	// Split limit leaves room for exactly 3 encrypted segments after part 1's
	// header, so part 1 gets 2 segments only when the header pushes it over.
	segStored := seg + seg/crypto.BlockSize*crypto.TagSize
	l := Limits{BotMaxStored: 3 * segStored, PremiumMaxStored: 3 * segStored, SplitPartStored: 3 * segStored}
	p := mustPlan(t, 10*seg, true, false, l)
	if p[0].PlainSize != 2*seg {
		t.Fatalf("part 1 plain = %d segments, want 2 (header must count)", p[0].PlainSize/seg)
	}
	if p[1].PlainSize != 3*seg {
		t.Fatalf("part 2 plain = %d segments, want 3", p[1].PlainSize/seg)
	}
	checkInvariants(t, p, 10*seg, true, l)

	// Unencrypted: no overhead, 3 segments per part exactly.
	p = mustPlan(t, 10*seg, false, false, Limits{BotMaxStored: 3 * seg, PremiumMaxStored: 3 * seg, SplitPartStored: 3 * seg})
	if len(p) != 4 || p[0].PlainSize != 3*seg || p[3].PlainSize != seg {
		t.Fatalf("unencrypted split: %+v", p)
	}
}

func TestPlanErrors(t *testing.T) {
	d := DefaultLimits()
	if _, err := Plan(-1, false, false, d); err == nil {
		t.Fatal("negative size accepted")
	}
	bad := d
	bad.SplitPartStored = d.BotMaxStored + 1
	if _, err := Plan(10, false, true, bad); err == nil {
		t.Fatal("SplitPartStored > BotMaxStored accepted")
	}
	// Each limit below one encrypted segment (header included) is rejected.
	segStored := crypto.HeaderSize + seg + seg/crypto.BlockSize*crypto.TagSize
	for i := 0; i < 3; i++ {
		l := Limits{BotMaxStored: segStored, PremiumMaxStored: segStored, SplitPartStored: segStored}
		switch i {
		case 0:
			l.BotMaxStored, l.SplitPartStored = segStored-1, segStored-1
		case 1:
			l.PremiumMaxStored = segStored - 1
		case 2:
			l.SplitPartStored = segStored - 1
		}
		if _, err := Plan(10, true, false, l); err == nil {
			t.Fatalf("case %d: limit below one segment accepted: %+v", i, l)
		}
	}
	// Exactly one segment is fine and yields one segment per part.
	l := Limits{BotMaxStored: segStored, PremiumMaxStored: segStored, SplitPartStored: segStored}
	p := mustPlan(t, 3*seg, true, false, l)
	if p[0].PlainSize != seg {
		t.Fatalf("part 1 plain %d, want one segment", p[0].PlainSize)
	}
	checkInvariants(t, p, 3*seg, true, l)
}

func TestLocateStoredAcrossParts(t *testing.T) {
	// Part 2 must be longer than 200 bytes for the range to stay inside it.
	p := mustPlan(t, 2097152000+4096, true, false, DefaultLimits())
	if len(p) != 2 {
		t.Fatalf("%d parts, want 2", len(p))
	}
	end := p[0].StoredSize
	got := LocateStored(p, end-100, 300)
	want := []Span{{1, end - 100, 100}, {2, 0, 200}}
	assertSpans(t, got, want)
}

func TestLocateStored(t *testing.T) {
	l := Limits{BotMaxStored: 3*seg + 4096, PremiumMaxStored: 3*seg + 4096, SplitPartStored: 3*seg + 4096}
	p := mustPlan(t, 10*seg+5, true, false, l)
	if len(p) < 4 {
		t.Fatalf("want >= 4 parts, got %d", len(p))
	}
	total := p[len(p)-1].StoredOffset + p[len(p)-1].StoredSize

	// Header region of part 1.
	assertSpans(t, LocateStored(p, 0, crypto.HeaderSize), []Span{{1, 0, crypto.HeaderSize}})
	assertSpans(t, LocateStored(p, 10, 200), []Span{{1, 10, 200}})

	// Entirely inside a middle part.
	assertSpans(t, LocateStored(p, p[1].StoredOffset+7, 1000), []Span{{2, 7, 1000}})

	// Spanning many parts.
	off := p[0].StoredOffset + p[0].StoredSize - 1
	length := p[1].StoredSize + p[2].StoredSize + 2
	assertSpans(t, LocateStored(p, off, length), []Span{
		{1, p[0].StoredSize - 1, 1},
		{2, 0, p[1].StoredSize},
		{3, 0, p[2].StoredSize},
		{4, 0, 1},
	})

	// Range ending exactly on a part boundary must not touch the next part.
	assertSpans(t, LocateStored(p, 0, p[0].StoredSize), []Span{{1, 0, p[0].StoredSize}})
	assertSpans(t, LocateStored(p, p[1].StoredOffset, p[1].StoredSize), []Span{{2, 0, p[1].StoredSize}})

	// Whole stream covers every part completely.
	all := LocateStored(p, 0, total)
	if len(all) != len(p) {
		t.Fatalf("whole stream: %d spans, want %d", len(all), len(p))
	}
	for i, s := range all {
		if s.PartNo != p[i].No || s.Offset != 0 || s.Length != p[i].StoredSize {
			t.Fatalf("whole stream span %d = %+v", i, s)
		}
	}

	// Zero length → empty, non-nil-error-free result.
	if s := LocateStored(p, 5, 0); len(s) != 0 {
		t.Fatalf("zero length: %+v", s)
	}
	// Range running past the end is clipped to the stream.
	last := p[len(p)-1]
	assertSpans(t, LocateStored(p, total-3, 100), []Span{{last.No, last.StoredSize - 3, 3}})
	// Range starting at or after the end, or negative, yields nothing.
	if s := LocateStored(p, total, 10); len(s) != 0 {
		t.Fatalf("past end: %+v", s)
	}
	if s := LocateStored(p, -1, 10); len(s) != 0 {
		t.Fatalf("negative offset: %+v", s)
	}
}

func assertSpans(t *testing.T, got, want []Span) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("spans = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("span %d = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
		}
	}
}

// TestPlanRejectsLimitsTelegramCannotHonour: a part above Telegram's piece
// limits could never be uploaded (SavePiece rejects it after the bytes were
// streamed), and a Premium limit below the bot limit would route a part to
// ClassPremium that bots could not carry either, so such Limits are a
// configuration error up front.
func TestPlanRejectsLimitsTelegramCannotHonour(t *testing.T) {
	const piece = 524288
	d := DefaultLimits()
	if d.BotMaxStored != 4000*piece || d.PremiumMaxStored != 8000*piece {
		t.Fatalf("defaults %+v are not Telegram's exact limits", d)
	}
	if _, err := Plan(10, true, true, d); err != nil {
		t.Fatalf("defaults rejected: %v", err)
	}
	bot := d
	bot.BotMaxStored = 4000*piece + 1
	if _, err := Plan(10, false, false, bot); err == nil {
		t.Error("BotMaxStored above 4000 pieces accepted")
	}
	prem := d
	prem.PremiumMaxStored = 8000*piece + 1
	if _, err := Plan(10, false, true, prem); err == nil {
		t.Error("PremiumMaxStored above 8000 pieces accepted")
	}
	inverted := Limits{BotMaxStored: 3 * seg, PremiumMaxStored: 2 * seg, SplitPartStored: 3 * seg}
	if _, err := Plan(10, false, true, inverted); err == nil {
		t.Error("PremiumMaxStored below BotMaxStored accepted")
	}
}

func TestPlanParallelSplitsLargeFilesAcrossAccounts(t *testing.T) {
	l := DefaultLimits()
	const mib = int64(1 << 20)
	for _, tc := range []struct {
		name  string
		size  int64
		enc   bool
		ways  int
		parts int
	}{
		{"single account keeps one part", 1900 * mib, false, 1, 1},
		{"below threshold keeps one part", ParallelMinSize - 1, true, 4, 1},
		{"threshold splits in two", ParallelMinSize, false, 4, 2},
		{"one GiB across four bots", 1024 * mib, true, 4, 4},
		{"parts stay at least 256 MiB", 900 * mib, false, 8, 3},
		{"bot count caps the split", 1900*mib + 5, true, 2, 2},
		{"already split by size", 5000 * mib, true, 2, 3},
		{"more parts than the size split", 5000 * mib, false, 4, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts, err := PlanParallel(tc.size, tc.enc, false, l, tc.ways)
			if err != nil {
				t.Fatal(err)
			}
			checkInvariants(t, parts, tc.size, tc.enc, l)
			if len(parts) != tc.parts {
				t.Fatalf("%d parts, want %d", len(parts), tc.parts)
			}
			if tc.parts == 1 {
				if parts[0].Class != ClassBot {
					t.Fatalf("single part class %v", parts[0].Class)
				}
				return
			}
			for _, p := range parts[:len(parts)-1] {
				if p.PlainSize < ParallelPartMin && len(parts) > len(mustPlan(t, tc.size, tc.enc, false, l)) {
					t.Fatalf("part %d holds %d bytes, below %d", p.No, p.PlainSize, int64(ParallelPartMin))
				}
				if p.Class != ClassBot {
					t.Fatalf("part %d class %v", p.No, p.Class)
				}
			}
		})
	}
	parts, err := PlanParallel(1024*mib, false, true, l, 4)
	if err != nil || len(parts) != 4 || parts[0].Class != ClassAny {
		t.Fatalf("premium split = %+v, %v", parts, err)
	}
}
