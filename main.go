// Command pop-the-bubbles serves the Pop! game and keeps its recorded voice
// clips, so the recording page can save takes without a GitHub token.
//
// Configuration comes from flags, with environment variables as defaults:
//
//	POP_PASSWORD     the password the recording page signs in with (required)
//	POP_ADDR         listen address (default ":8080"; PORT is honoured too)
//	POP_DATA         directory for the voice clips and the signing key (default "./data")
//	POP_TRUST_PROXY  "true" behind a reverse proxy, so login rate limiting
//	                 uses the visitor's address from X-Forwarded-For
package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	defaultAddr := envOr("POP_ADDR", ":8080")
	if port := os.Getenv("PORT"); port != "" && os.Getenv("POP_ADDR") == "" {
		defaultAddr = ":" + port
	}
	addr := flag.String("addr", defaultAddr, "listen address")
	dataDir := flag.String("data", envOr("POP_DATA", "./data"), "data directory")
	flag.Parse()

	password := os.Getenv("POP_PASSWORD")
	if strings.TrimSpace(password) == "" {
		log.Fatal("POP_PASSWORD must be set to the recording password")
	}
	trustProxy := strings.EqualFold(os.Getenv("POP_TRUST_PROXY"), "true")

	if err := os.MkdirAll(*dataDir, 0o750); err != nil {
		log.Fatalf("create data directory: %v", err)
	}
	voices, err := OpenVoiceStore(filepath.Join(*dataDir, "voice"), site)
	if err != nil {
		log.Fatalf("open voice clips: %v", err)
	}
	auth, err := NewAuth(*dataDir, password, trustProxy)
	if err != nil {
		log.Fatalf("set up sign-in: %v", err)
	}

	srv := &http.Server{
		Addr:              *addr,
		Handler:           NewServer(voices, auth).Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		log.Printf("pop-the-bubbles listening on %s (data in %s, %d clips)", *addr, *dataDir, voices.Count())
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()

	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Printf("shutdown: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
