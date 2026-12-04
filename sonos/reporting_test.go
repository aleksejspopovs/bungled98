package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTimePlayedStoresFinalReports(t *testing.T) {
	db, err := openPlaybackDB(filepath.Join(t.TempDir(), "playback.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &service{playbackDB: db}
	c := testCatalog(t, map[string]string{
		"/playlists/meta.json":  `{"folders":[],"playlists":[{"file":"mix.json","title":"Mix"}]}`,
		"/playlists/mix.json":   `{"tracks":[{"name":"Example","url":"../music/Album/A%20%23.flac"}]}`,
		"/meta/Album/meta.json": `{"folders":[],"songs":[{"name":"A #.flac","duration_ms":215432},{"name":"old.mp3"}]}`,
	}, make(map[string]int))
	s.catalog.Store(c)
	mix := playlists.child(playlist, "mix.json", "Mix", nil)
	trackID := mix.child(track, "Album/A #.flac", "Example", nil).id
	post := func(body string, wantStatus int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.serveTimePlayed(w, httptest.NewRequest(http.MethodPost, "/timePlayed", strings.NewReader(body)))
		if w.Code != wantStatus {
			t.Fatalf("got HTTP %d, want %d: %s", w.Code, wantStatus, w.Body)
		}
	}
	final := fmt.Sprintf(`{"type":"final","objectId":%q,"mediaUrl":"x-sonos-http:track","reportId":"0e5614b9-fcc7-4eec-b087-1892b7e64fa6","durationPlayedMillis":230000,"timeSincePlaybackMillis":2030000}`, trackID)
	legacy := `{"type":"final","mediaUrl":"https://example.test/music/Album/old.mp3","durationPlayedMillis":2200,"timeSincePlaybackMillis":2000}`
	update := fmt.Sprintf(`{"type":"update","objectId":%q,"durationPlayedMillis":3000}`, trackID)
	before := time.Now().UnixMilli()
	post(`{"items":[`+final+`,`+update+`,`+legacy+`]}`, http.StatusOK)
	post(`{"items":[`+final+`,`+legacy+`]}`, http.StatusOK)
	post(`{"items":[`+legacy+`,{"type":"final","durationPlayedMillis":-1}]}`, http.StatusBadRequest)
	after := time.Now().UnixMilli()

	var ts, played, total int64
	var file, source string
	err = db.QueryRow(`SELECT timestamp_ms, path, duration_played_ms, track_duration_ms, source
		FROM playback ORDER BY timestamp_ms LIMIT 1`).Scan(&ts, &file, &played, &total, &source)
	if err != nil {
		t.Fatal(err)
	}
	if file != "Album/A #.flac" || played != 230000 || total != 215432 || source != "sonos" || ts < before-1800000 || ts > after-1800000 {
		t.Fatalf("unexpected final report row: %d, %s, %d, %d, %s", ts, file, played, total, source)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM playback`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("got %d rows, want 3: %v", count, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM playback WHERE timestamp_ms BETWEEN ? AND ?
		AND path = 'Album/old.mp3' AND track_duration_ms IS NULL`, before, after).Scan(&count); err != nil || count != 2 {
		t.Fatalf("got %d legacy reports with receipt timestamps and unknown duration, want 2: %v", count, err)
	}
}
