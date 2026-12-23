package recover

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/GokhanOfficial/telegramdrive/internal/caption"
	"github.com/GokhanOfficial/telegramdrive/internal/contenthash"
	"github.com/GokhanOfficial/telegramdrive/internal/db"
	"github.com/GokhanOfficial/telegramdrive/internal/tg"
	"github.com/GokhanOfficial/telegramdrive/internal/tg/fake"
)

const (
	lowUID  = "11111111111111111111111111111111"
	highUID = "ffffffffffffffffffffffffffffffff"
)

var day = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// channelHistory is the fake backend with chosen message dates.
type channelHistory struct {
	*fake.Storage
	dates map[int]time.Time
	reads map[int]int
	top   int
}

func (h *channelHistory) GetMessages(ctx context.Context, acct tg.AccountID, channel int64, ids []int) ([]tg.Message, error) {
	messages, err := h.Storage.GetMessages(ctx, acct, channel, ids)
	for i := range messages {
		messages[i].Date = h.dates[messages[i].Ref.MessageID]
	}
	return messages, err
}

func (h *channelHistory) ReadRange(ctx context.Context, acct tg.AccountID, ref tg.MessageRef, offset int64, limit int) ([]byte, error) {
	h.reads[ref.MessageID]++
	return h.Storage.ReadRange(ctx, acct, ref, offset, limit)
}

// post stores a single-part file that should contain content. The stored
// bytes are damaged when corrupt is set.
func (h *channelHistory) post(t *testing.T, path, uid, content string, date time.Time, corrupt bool) int {
	t.Helper()
	hash := contenthash.New()
	hash.Write([]byte(content))
	text, err := caption.Encode(caption.Meta{Path: path, User: "owner", ID: uid, Size: int64(len(content)),
		Part: 1, Parts: 1, PartHash: contenthash.Hex(hash.Sum())}, caption.Plain, nil)
	if err != nil {
		t.Fatal(err)
	}
	stored := []byte(content)
	if corrupt {
		stored[0] ^= 1
	}
	id := h.NewUploadID()
	if err := h.SavePiece(t.Context(), 1, id, 0, 1, stored); err != nil {
		t.Fatal(err)
	}
	msg, err := h.SendDocument(t.Context(), 1, tg.Peer{ChannelID: 100}, id, 1, uid+".p01", text)
	if err != nil {
		t.Fatal(err)
	}
	h.top = msg.Ref.MessageID
	h.dates[h.top] = date
	return h.top
}

func newHistory() *channelHistory {
	return &channelHistory{Storage: fake.New(fake.Options{}), dates: make(map[int]time.Time), reads: make(map[int]int)}
}

// recovered returns the message ID behind each recovered file path.
func (h *channelHistory) recovered(t *testing.T) (map[string]int, Result) {
	t.Helper()
	d, err := db.Open(t.Context(), "sqlite", filepath.Join(t.TempDir(), "recovered.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	result, err := Run(t.Context(), d, h, 1, Options{Channels: []int64{100}, Tops: map[int64]int{100: h.top}})
	if err != nil {
		t.Fatal(err)
	}
	rows, err := d.QueryContext(t.Context(), `WITH RECURSIVE tree(id, path) AS (
		SELECT id, '/' || name FROM nodes WHERE parent_id IS NULL
		UNION ALL SELECT n.id, tree.path || '/' || n.name FROM nodes n JOIN tree ON n.parent_id = tree.id)
		SELECT path, message_id FROM tree JOIN file_parts ON node_id = id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	files := make(map[string]int)
	for rows.Next() {
		var path string
		var message int
		if err := rows.Scan(&path, &message); err != nil {
			t.Fatal(err)
		}
		files[path] = message
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return files, result
}

// Both UID orders, so that neither a lucky UID nor the message order alone
// can pick the right version.
func TestRecoverNewestVersion(t *testing.T) {
	for _, uids := range [][2]string{{lowUID, highUID}, {highUID, lowUID}} {
		for name, gap := range map[string]time.Duration{"later second": time.Second, "same second": 0} {
			t.Run(name, func(t *testing.T) {
				h := newHistory()
				old := h.post(t, "/docs/a.txt", uids[0], "old", day, false)
				live := h.post(t, "/docs/a.txt", uids[1], "live", day.Add(gap), false)
				files, result := h.recovered(t)
				if files["/docs/a.txt"] != live || result != (Result{Files: 1, Superseded: 1}) {
					t.Fatalf("recovered %v, want message %d; %+v", files, live, result)
				}
				if h.reads[old] != 0 {
					t.Fatal("downloaded a version that cannot win")
				}
			})
		}
		t.Run("corrupt newest", func(t *testing.T) {
			h := newHistory()
			oldest := h.post(t, "/a.txt", lowUID[:31]+"2", "oldest", day.Add(-time.Hour), false)
			old := h.post(t, "/a.txt", uids[0], "old", day, false)
			h.post(t, "/a.txt", uids[1], "live", day.Add(time.Hour), true)
			files, result := h.recovered(t)
			if files["/a.txt"] != old || result != (Result{Files: 1, Superseded: 1, Skipped: 1}) || h.reads[oldest] != 0 {
				t.Fatalf("recovered %v, want message %d; %+v", files, old, result)
			}
		})
	}
}

func TestRecoverNameUsedByFileAndFolder(t *testing.T) {
	for _, uids := range [][2]string{{lowUID, highUID}, {highUID, lowUID}} {
		for _, paths := range [][2]string{{"/name", "/name/sub/file"}, {"/name/sub/file", "/name"}} {
			h := newHistory()
			old := h.post(t, paths[0], uids[0], "old", day, false)
			live := h.post(t, paths[1], uids[1], "live", day.Add(time.Hour), false)
			files, result := h.recovered(t)
			if len(files) != 1 || files[paths[1]] != live || result != (Result{Files: 1, Superseded: 1}) || h.reads[old] != 0 {
				t.Fatalf("%v over %v: recovered %v; %+v", paths[1], paths[0], files, result)
			}
		}
	}
}

func TestRecoverRepeatedPart(t *testing.T) {
	for name, damaged := range map[string]int{"both intact": 0, "original damaged": 1, "copy damaged": 2} {
		t.Run(name, func(t *testing.T) {
			h := newHistory()
			first := h.post(t, "/a.txt", lowUID, "content", day, damaged == 1)
			second := h.post(t, "/a.txt", lowUID, "content", day.Add(time.Hour), damaged == 2)
			want := first
			if damaged == 1 {
				want = second
			}
			files, result := h.recovered(t)
			if files["/a.txt"] != want || result != (Result{Files: 1}) {
				t.Fatalf("recovered %v, want message %d; %+v", files, want, result)
			}
		})
	}
	t.Run("forwarded old version stays old", func(t *testing.T) {
		h := newHistory()
		h.post(t, "/a.txt", lowUID, "old", day, false)
		live := h.post(t, "/a.txt", highUID, "live", day.Add(time.Hour), false)
		h.post(t, "/a.txt", lowUID, "old", day.Add(2*time.Hour), false)
		files, result := h.recovered(t)
		if files["/a.txt"] != live || result != (Result{Files: 1, Superseded: 1}) {
			t.Fatalf("recovered %v, want message %d; %+v", files, live, result)
		}
	})
	t.Run("copy made before a rename", func(t *testing.T) {
		h := newHistory()
		h.post(t, "/old.txt", lowUID, "content", day, false)
		renamed := h.post(t, "/new.txt", lowUID, "content", day.Add(time.Hour), false)
		files, result := h.recovered(t)
		if len(files) != 1 || files["/new.txt"] != renamed || result != (Result{Files: 1}) {
			t.Fatalf("recovered %v; %+v", files, result)
		}
	})
}
