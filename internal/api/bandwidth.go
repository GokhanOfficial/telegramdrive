package api

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"
)

type bandwidthTotals struct {
	UploadedBytes   int64 `json:"uploaded_bytes"`
	DownloadedBytes int64 `json:"downloaded_bytes"`
}

// Write one atomic delta per transfer, after the last read or write. The
// transfer context can already be canceled by a client disconnect.
func (s *server) recordBandwidth(ctx context.Context, owner, uploaded, downloaded int64) {
	if uploaded == 0 && downloaded == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	day := time.Now().UTC().Format(time.DateOnly)
	var uploads, downloads int64
	if uploaded > 0 {
		uploads = 1
	}
	if downloaded > 0 {
		downloads = 1
	}
	err := s.db.InTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO user_bandwidth (user_id, uploaded_bytes, downloaded_bytes)
			SELECT id, ?, ? FROM users WHERE id = ?
			ON CONFLICT (user_id) DO UPDATE SET
				uploaded_bytes = user_bandwidth.uploaded_bytes + excluded.uploaded_bytes,
				downloaded_bytes = user_bandwidth.downloaded_bytes + excluded.downloaded_bytes`), uploaded, downloaded, owner)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.db.Rebind(`INSERT INTO user_bandwidth_daily
			(user_id, day, uploaded_bytes, downloaded_bytes, upload_count, download_count)
			SELECT id, ?, ?, ?, ?, ? FROM users WHERE id = ?
			ON CONFLICT (user_id, day) DO UPDATE SET
				uploaded_bytes = user_bandwidth_daily.uploaded_bytes + excluded.uploaded_bytes,
				downloaded_bytes = user_bandwidth_daily.downloaded_bytes + excluded.downloaded_bytes,
				upload_count = user_bandwidth_daily.upload_count + excluded.upload_count,
				download_count = user_bandwidth_daily.download_count + excluded.download_count`),
			day, uploaded, downloaded, uploads, downloads, owner)
		return err
	})
	if err != nil {
		slog.ErrorContext(ctx, "persist bandwidth usage failed", "user_id", owner)
	}
}

type bandwidthDay struct {
	Date string `json:"date"`
	bandwidthTotals
}

type bandwidthWindow struct {
	bandwidthTotals
	UploadCount   int64 `json:"upload_count"`
	DownloadCount int64 `json:"download_count"`
}

func (s *server) storageBandwidth(w http.ResponseWriter, r *http.Request, auth user, _ string) {
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		requested, err := strconv.Atoi(raw)
		if err != nil {
			problem(w, http.StatusBadRequest, "invalid_days", "Invalid bandwidth window")
			return
		}
		days = max(7, min(requested, 90))
	}
	now := time.Now().UTC()
	daily := make([]bandwidthDay, days)
	byDate := make(map[string]*bandwidthDay, days)
	for i := range daily {
		daily[i].Date = now.AddDate(0, 0, i-days+1).Format(time.DateOnly)
		byDate[daily[i].Date] = &daily[i]
	}
	owner, _ := strconv.ParseInt(auth.ID, 10, 64)
	// Read both counters in one statement so they reflect the same snapshot.
	rows, err := s.db.QueryContext(r.Context(), s.db.Rebind(`SELECT
		COALESCE(b.uploaded_bytes, 0), COALESCE(b.downloaded_bytes, 0),
		d.day, d.uploaded_bytes, d.downloaded_bytes, d.upload_count, d.download_count
		FROM users u LEFT JOIN user_bandwidth b ON b.user_id = u.id
		LEFT JOIN user_bandwidth_daily d ON d.user_id = u.id AND d.day BETWEEN ? AND ?
		WHERE u.id = ?`), daily[0].Date, daily[days-1].Date, owner)
	if err != nil {
		failed(w, r, err)
		return
	}
	defer rows.Close()
	var allTime bandwidthTotals
	var window bandwidthWindow
	for rows.Next() {
		var date sql.NullString
		var uploaded, downloaded, uploads, downloads sql.NullInt64
		err := rows.Scan(&allTime.UploadedBytes, &allTime.DownloadedBytes, &date, &uploaded, &downloaded, &uploads, &downloads)
		if err != nil {
			failed(w, r, err)
			return
		}
		if day := byDate[date.String]; day != nil {
			day.UploadedBytes = uploaded.Int64
			day.DownloadedBytes = downloaded.Int64
			window.UploadedBytes += uploaded.Int64
			window.DownloadedBytes += downloaded.Int64
			window.UploadCount += uploads.Int64
			window.DownloadCount += downloads.Int64
		}
	}
	if err := rows.Err(); err != nil {
		failed(w, r, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"generated_at": now,
		"days":         days,
		"window":       window,
		"today":        daily[days-1].bandwidthTotals,
		"all_time":     allTime,
		"daily":        daily,
	})
}

type uploadMeter struct {
	io.Reader
	bytes int64
}

func (m *uploadMeter) Read(p []byte) (int, error) {
	n, err := m.Reader.Read(p)
	m.bytes += int64(n)
	return n, err
}

type downloadMeter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (m *downloadMeter) Unwrap() http.ResponseWriter { return m.ResponseWriter }

func (m *downloadMeter) WriteHeader(status int) {
	m.ResponseWriter.WriteHeader(status)
	if m.status == 0 && status >= 200 {
		m.status = status
	}
}

func (m *downloadMeter) Write(p []byte) (int, error) {
	if m.status == 0 {
		m.status = http.StatusOK
	}
	n, err := m.ResponseWriter.Write(p)
	if m.status == http.StatusOK || m.status == http.StatusPartialContent {
		m.bytes += int64(n)
	}
	return n, err
}

func (s *server) serveFileContent(w http.ResponseWriter, r *http.Request, owner int64, n node, reader io.ReadSeeker) {
	if r.Method == http.MethodGet {
		meter := &downloadMeter{ResponseWriter: w}
		defer func() { s.recordBandwidth(r.Context(), owner, 0, meter.bytes) }()
		w = meter
	}
	http.ServeContent(w, r, n.Name, n.Modified, reader)
}
