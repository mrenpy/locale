// locale — lightweight self-hosted localization tool for Ren'Py games.
// Stack: Go + SQLite + HTMX. Single binary, minimal resources.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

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

	log.Printf("locale %s listening on %s (db: %s)", version, addr, dbPath)
	log.Fatal(http.ListenAndServe(addr, srv.Handler()))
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
