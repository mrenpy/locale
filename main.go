// locale — lightweight self-hosted localization tool for Ren'Py games.
// Stack: Go + SQLite + HTMX. Single binary, minimal resources.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/web"
)

// version is the release this program was built as. The release workflow
// sets it from the tag (-ldflags "-X main.version=v0.1.0"); a build from the
// source as it is says "dev".
var version = "dev"

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version", "-v":
			fmt.Println("locale", version)
			return
		}
	}

	addr := envOr("ADDR", ":8080")
	dbPath := envOr("DB", "data/locale.db")

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		log.Fatalf("mkdir: %v", err)
	}
	database, err := db.Open(dbPath)
	if err != nil {
		log.Fatalf("db open: %v", err)
	}
	defer database.Close()

	// Machine suggestions are optional: they turn on when the environment
	// names a language-model provider and its key (see README).
	suggester, err := llm.FromEnv()
	switch {
	case err != nil:
		log.Fatalf("machine suggestions: %v", err)
	case suggester != nil:
		log.Printf("machine suggestions: on (%s)", suggester.Describe())
	default:
		log.Printf("machine suggestions: off (see README to turn on)")
	}

	dataDir := filepath.Dir(dbPath)
	srv, err := web.New(database, dataDir, suggester)
	if err != nil {
		log.Fatalf("server init: %v", err)
	}
	srv.SetVersion(version)

	// How a whole file is given to the model: lines per request, and about
	// how many tokens of the file go along as context. Unset keeps the defaults.
	srv.SetFileTranslation(envInt("LLM_BATCH_LINES", 1, 200), envInt("LLM_CONTEXT_TOKENS", 2000, 2000000))

	// Copies of the database: one a day into <data dir>/backups, the newest
	// BACKUP_KEEP kept (0 turns them off).
	keep := 14
	if v := os.Getenv("BACKUP_KEEP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Fatalf("BACKUP_KEEP=%q: want a number of copies to keep, 0 to turn backups off", v)
		}
		keep = n
	}
	srv.StartBackups(keep)

	// Ctrl+C, or the service manager's stop (SIGTERM), ends the server cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	log.Printf("locale %s listening on %s (db: %s)", version, addr, dbPath)
	if err := serve(ctx, web.HTTPServer(addr, srv.Handler()), srv.Close); err != nil {
		log.Fatal(err)
	}
	log.Printf("locale stopped")
}

// shutdownWait is how long requests under way get to finish once the server
// is told to stop.
const shutdownWait = 30 * time.Second

// serve runs hs until ctx is done, then stops it in order: no new requests,
// those under way finish (for up to shutdownWait), the server's own work —
// backups, the model's runs — is stopped with closeWork, and serve returns,
// so that the database is closed after all of them. An error is returned
// only when the server could not run at all, such as a port already taken.
func serve(ctx context.Context, hs *http.Server, closeWork func()) error {
	failed := make(chan error, 1)
	go func() {
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			failed <- err
		}
	}()
	select {
	case err := <-failed:
		closeWork()
		return err
	case <-ctx.Done():
	}
	log.Printf("stopping: finishing requests under way (up to %s)", shutdownWait)
	sctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		log.Printf("stopping: %v", err)
	}
	closeWork()
	return nil
}

// envInt reads a whole number between lo and hi from the environment; 0 if
// the variable is not set.
func envInt(key string, lo, hi int) int {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		log.Fatalf("%s=%q: want a number from %d to %d", key, v, lo, hi)
	}
	return n
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
