package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWebReporting(t *testing.T) {
	db, err := openPlaybackDB(filepath.Join(t.TempDir(), "playback.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &service{playbackDB: db}
	const origin = "https://player.example.test"
	const token = "web-report-token"
	handler := s.webReporting(origin, token)
	valid := `{"path":"Album/Track #1.flac","position_ms":1000,"duration_ms":45000}`
	request := func(method, requestOrigin, auth, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "/report/web", strings.NewReader(body))
		r.Header.Set("Origin", requestOrigin)
		r.Header.Set("Authorization", auth)
		r.Header.Set("Access-Control-Request-Method", "POST")
		r.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != status {
			t.Fatalf("got HTTP %d, want %d: %s", w.Code, status, w.Body)
		}
		return w
	}
	w := request(http.MethodOptions, origin, "", "", http.StatusNoContent)
	if w.Header().Get("Access-Control-Allow-Origin") != origin || w.Header().Get("Access-Control-Allow-Methods") != "POST" ||
		w.Header().Get("Access-Control-Allow-Headers") != "Authorization, Content-Type" {
		t.Fatalf("invalid preflight headers: %v", w.Header())
	}
	w = request(http.MethodPost, "https://elsewhere.example.test", "Bearer "+token, valid, http.StatusForbidden)
	if w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("disallowed origin received a CORS allow header")
	}
	request(http.MethodPost, origin, "", valid, http.StatusUnauthorized)
	request(http.MethodPost, origin, "Bearer "+token, strings.Replace(valid, "Album/", "../", 1), http.StatusBadRequest)
	request(http.MethodPost, origin, "Bearer "+token, strings.Replace(valid, "1000", "50000", 1), http.StatusBadRequest)
	request(http.MethodPost, origin, "Bearer "+token, strings.Replace(valid, "1000", "999", 1), http.StatusNoContent)
	before := time.Now().UnixMilli()
	request(http.MethodPost, origin, "Bearer "+token, valid, http.StatusNoContent)
	after := time.Now().UnixMilli()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM playback`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("got %d rows, want 1: %v", count, err)
	}
	var ts, played, total int64
	var file, source string
	if err := db.QueryRow(`SELECT timestamp_ms, path, duration_played_ms, track_duration_ms, source FROM playback`).Scan(&ts, &file, &played, &total, &source); err != nil {
		t.Fatal(err)
	}
	if file != "Album/Track #1.flac" || played != 1000 || total != 45000 || source != "web" || ts < before || ts > after {
		t.Fatalf("unexpected playback row: %d, %s, %d, %d, %s", ts, file, played, total, source)
	}
}
