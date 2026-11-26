// locale — lightweight self-hosted localization tool for Ren'Py games.
// Stack: Go + SQLite + HTMX. Single binary, minimal resources.
package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/web"
)

func main() {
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

	log.Printf("locale listening on %s (db: %s)", addr, dbPath)
	log.Fatal(http.ListenAndServe(addr, srv.Handler()))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
