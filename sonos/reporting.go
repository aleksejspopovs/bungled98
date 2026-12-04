package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const playbackSchema = `
CREATE TABLE IF NOT EXISTS playback (
    timestamp_ms INTEGER NOT NULL,
    path TEXT NOT NULL,
    duration_played_ms INTEGER NOT NULL CHECK (duration_played_ms >= 0),
    track_duration_ms INTEGER CHECK (track_duration_ms >= 0),
    source TEXT NOT NULL,
    report_id TEXT,
    UNIQUE (source, report_id)
) STRICT;
CREATE INDEX IF NOT EXISTS playback_timestamp ON playback (timestamp_ms);`

func openPlaybackDB(filename string) (*sql.DB, error) {
	abs, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	dsn := url.URL{
		Scheme: "file", Path: abs,
		RawQuery: "_busy_timeout=5000&_journal_mode=WAL&_synchronous=FULL",
	}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(playbackSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize playback database: %w", err)
	}
	return db, nil
}

type playbackReport struct {
	Type          string
	ReportID      string
	ObjectID      string
	ID            string
	MediaURL      string
	PlayedMillis  *int64 `json:"durationPlayedMillis"`
	ElapsedMillis *int64 `json:"timeSincePlaybackMillis"`
}

type playbackRow struct {
	timestampMS, playedMS int64
	trackMS               *int64
	path, reportID        string
}

func (c *catalog) reportedTrackPath(ctx context.Context, report playbackReport) (string, error) {
	// Sonos can report a direct media URL or a Sonos-internal URL with a SMAPI object ID.
	if u, err := url.Parse(report.MediaURL); err == nil && u.Scheme == c.upstream.base.Scheme &&
		strings.EqualFold(u.Host, c.upstream.base.Host) && u.User == nil {
		if relative, ok := strings.CutPrefix(u.EscapedPath(), "/music/"); ok {
			if file, ok := decodeTrackPath(relative); ok {
				return file, nil
			}
		}
	}
	id := report.ObjectID
	if id == "" {
		id = report.ID
	}
	song, err := c.resolve(ctx, id)
	if err == nil && song.kind == track {
		return song.path, nil
	}
	if err == nil || errors.Is(err, errNotFound) {
		return "", nil
	}
	return "", err
}

func (c *catalog) trackDuration(ctx context.Context, file string) (*int64, error) {
	doc, err := c.load(ctx, path.Join("meta", path.Dir(file), "meta.json"))
	if errors.Is(err, errNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for _, song := range doc.Songs {
		if song.Name == path.Base(file) {
			return song.DurationMS, nil
		}
	}
	return nil, nil
}

func (s *service) serveTimePlayed(w http.ResponseWriter, r *http.Request) {
	receivedMS := time.Now().UnixMilli()
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "report too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "could not read report", http.StatusBadRequest)
		return
	}
	var batch struct{ Items []playbackReport }
	if err := json.Unmarshal(body, &batch); err != nil || batch.Items == nil {
		http.Error(w, "expected an items array", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	c := s.catalog.Load()
	var rows []playbackRow
	for _, report := range batch.Items {
		if report.Type != "final" {
			continue
		}
		if report.PlayedMillis == nil || *report.PlayedMillis < 0 || (report.ElapsedMillis != nil && *report.ElapsedMillis < 0) {
			http.Error(w, "invalid playback timing", http.StatusBadRequest)
			return
		}
		file, err := c.reportedTrackPath(ctx, report)
		if err != nil {
			log.Printf("Sonos report track lookup: %v", err)
			http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
			return
		}
		if file == "" {
			log.Print("Skipping Sonos final report for an unknown track")
			continue
		}
		trackMS, err := c.trackDuration(ctx, file)
		if err != nil {
			log.Printf("Sonos report duration lookup: %v", err)
			http.Error(w, "catalog unavailable", http.StatusServiceUnavailable)
			return
		}
		playedMS := *report.PlayedMillis
		timestampMS := receivedMS
		if report.ElapsedMillis != nil {
			timestampMS -= max(0, *report.ElapsedMillis-playedMS)
		}
		rows = append(rows, playbackRow{
			timestampMS: timestampMS, playedMS: playedMS, trackMS: trackMS, path: file, reportID: report.ReportID,
		})
	}
	if len(rows) > 0 {
		if err := s.storePlayback(ctx, "sonos", rows); err != nil {
			log.Printf("Could not save Sonos playback reports: %v", err)
			http.Error(w, "playback database unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}\n")
}

func (s *service) storePlayback(ctx context.Context, source string, rows []playbackRow) error {
	tx, err := s.playbackDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
INSERT INTO playback (timestamp_ms, path, duration_played_ms, track_duration_ms, source, report_id)
VALUES (?, ?, ?, ?, ?, NULLIF(?, ''))
ON CONFLICT (source, report_id) DO NOTHING`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, row := range rows {
		if _, err := stmt.ExecContext(ctx, row.timestampMS, row.path, row.playedMS, row.trackMS, source, row.reportID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
