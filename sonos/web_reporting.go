package main

import (
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

func (s *service) webReporting(origin, token string) http.HandlerFunc {
	authorization := []byte("Bearer " + token)
	return func(w http.ResponseWriter, r *http.Request) {
		receivedMS := time.Now().UnixMilli()
		w.Header().Set("Vary", "Origin")
		if r.Header.Get("Origin") != origin {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "POST")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), authorization) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "invalid reporting token", http.StatusUnauthorized)
			return
		}

		var report struct {
			Path       string `json:"path"`
			PositionMS *int64 `json:"position_ms"`
			DurationMS int64  `json:"duration_ms"`
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil || json.Unmarshal(body, &report) != nil || report.DurationMS <= 0 ||
			report.PositionMS == nil || *report.PositionMS < 0 || *report.PositionMS > report.DurationMS {
			http.Error(w, "invalid playback report", http.StatusBadRequest)
			return
		}
		for _, segment := range strings.Split(report.Path, "/") {
			if !validSegment(segment) {
				http.Error(w, "invalid track path", http.StatusBadRequest)
				return
			}
		}
		if *report.PositionMS >= 1000 {
			row := playbackRow{timestampMS: receivedMS, playedMS: *report.PositionMS, trackMS: &report.DurationMS, path: report.Path}
			if err := s.storePlayback(r.Context(), "web", []playbackRow{row}); err != nil {
				log.Printf("Could not save web playback report: %v", err)
				http.Error(w, "playback database unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
