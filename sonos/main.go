package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	socket := flag.String("socket", "/run/bungled98-sonos/smapi.sock", "Unix socket to listen on")
	playbackDB := flag.String("playback-db", "playback.sqlite3", "Path to the SQLite playback database")
	flag.Parse()
	if err := run(*socket, *playbackDB); err != nil {
		log.Fatal(err)
	}
}

func run(socket, playbackDB string) error {
	base, err := url.Parse(os.Getenv("BUNGLED98_UPSTREAM_URL"))
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Hostname() == "" || base.User != nil {
		return errors.New("BUNGLED98_UPSTREAM_URL must be an HTTP(S) URL without embedded credentials")
	}
	user := os.Getenv("BUNGLED98_UPSTREAM_USER")
	password := os.Getenv("BUNGLED98_UPSTREAM_PASSWORD")
	if user == "" || password == "" {
		return errors.New("BUNGLED98_UPSTREAM_USER and BUNGLED98_UPSTREAM_PASSWORD must be set")
	}
	client := &http.Client{
		Timeout: 8 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	db, err := openPlaybackDB(playbackDB)
	if err != nil {
		return err
	}
	defer db.Close()
	s := &service{playbackDB: db}
	s.catalog.Store(newCatalog(upstreamConfig{
		base: *base, user: user, password: password, artworkToken: os.Getenv("BUNGLED98_ARTWORK_TOKEN"),
	}, client))
	refresh := func(force bool) {
		if err := s.refreshCatalog(force); err != nil {
			log.Printf("Could not refresh root metadata: %v", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /smapi", s.serveSMAPI)
	mux.HandleFunc("POST /timePlayed", s.serveTimePlayed)
	if token := os.Getenv("BUNGLED98_PLAYER_REPORT_TOKEN"); token != "" {
		origin := os.Getenv("BUNGLED98_PLAYER_ORIGIN")
		if origin == "" {
			origin = base.Scheme + "://" + base.Host
		}
		report := s.webReporting(origin, token)
		mux.HandleFunc("OPTIONS /report/web", report)
		mux.HandleFunc("POST /report/web", report)
	}
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM, os.Interrupt)
	defer signal.Stop(signals)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(socket, 0660); err != nil {
		return err
	}

	refresh(false)
	poll := time.NewTicker(15 * time.Minute)
	defer poll.Stop()

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()
	log.Printf("SMAPI listening on %s", socket)

	for {
		select {
		case err := <-serveErr:
			return err
		case <-poll.C:
			refresh(false)
		case received := <-signals:
			if received == syscall.SIGHUP {
				refresh(true)
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := server.Shutdown(ctx); err != nil {
				return err
			}
			if err := <-serveErr; !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		}
	}
}
