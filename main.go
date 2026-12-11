// locale — lightweight self-hosted localization tool for Ren'Py games.
// Stack: Go + SQLite + HTMX. Single binary, minimal resources.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/web"
)

// version is the release this program was built as. The release workflow
// sets it from the tag (-ldflags "-X main.version=v0.1.0"); a build from the
// source as it is says "dev".
var version = "dev"

func main() {
	// under systemd the journal stamps every line itself: two dates would
	// only get in the way, of fail2ban among others (README)
	if stderrIsJournal() {
		log.SetFlags(0)
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "version", "-version", "--version", "-v":
			fmt.Println("locale", version)
			return
		}
	}
	// a command on the server — adduser, passwd — instead of serving (cmd.go)
	if handled, err := command(os.Args[1:], envOr("DB", "data/locale.db"), os.Stdin, os.Stdout); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// how locale is reached: plain HTTP, behind an HTTPS proxy, or HTTPS of its own (listen.go)
	nc, err := netConfigFrom(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	accessLog, err := accessLogFrom(os.Getenv)
	if err != nil {
		log.Fatal(err)
	}
	dbPath := envOr("DB", "data/locale.db")

	// the database: refused if it is gone or not the one its folder had,
	// and made private (data.go)
	database, st, err := openData(dbPath, true)
	if err != nil {
		log.Fatal(identityAdvice(err))
	}
	defer database.Close()
	if st.adopted {
		log.Printf("note: the database was made by an earlier version and had no identity; it took the one noted in %s", db.IdentityFile(dbPath))
	}
	if st.private != nil {
		log.Printf("note: could not make all the data private: %v", st.private)
	}
	if len(st.narrowed) > 0 {
		log.Printf("note: made private, readable by this user only from now on: %s", strings.Join(st.narrowed, ", "))
	}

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
	if err := srv.SetNetwork(nc.web); err != nil {
		log.Fatal(err)
	}
	if accessLog {
		srv.SetAccessLog(true)
		log.Printf("access log: on (every request, with who made it)")
	}

	// How a whole file is given to the model: lines per request, and about
	// how many tokens of the file go along as context. Unset keeps the defaults.
	srv.SetFileTranslation(envInt("LLM_BATCH_LINES", 1, 200), envInt("LLM_CONTEXT_TOKENS", 2000, 2000000))
	srv.SetReviewBatches(envInt("LLM_REVIEW_BATCH_LINES", 10, 80), envInt("LLM_REVIEW_B_BATCH_LINES", 5, 30))

	// Copies of the database: one a day into <data dir>/backups. Kept are the
	// newest few and one for each of the last BACKUP_KEEP days (0 turns the
	// copies off).
	keep := 14
	if v := os.Getenv("BACKUP_KEEP"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Fatalf("BACKUP_KEEP=%q: want a number of days to keep copies for, 0 to turn backups off", v)
		}
		keep = n
	}
	srv.StartBackups(keep)
	srv.StartHousekeeping()

	// Ctrl+C, or the service manager's stop (SIGTERM), ends the server cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	absDB, _ := filepath.Abs(dbPath)
	log.Printf("locale %s (db: %s)", version, absDB)
	for _, note := range nc.notes {
		log.Printf("note: %s", note)
	}
	if n, err := database.CountAdmins(); err == nil && n == 0 {
		// the website cannot make one: whoever came first would be admin
		log.Printf("note: there is no admin yet; make one on this machine with:\n\t%s", adminCommand(dbPath))
	}
	if err := serve(ctx, nc.listeners(srv.Handler(), srv.LogRequests, dataDir), srv.Close); err != nil {
		log.Fatal(err)
	}
	log.Printf("locale stopped")
}

// accessLogFrom reads ACCESS_LOG: 1 writes a line for every request to the
// log (README), 0 or nothing does not. Security events are logged either
// way.
func accessLogFrom(getenv func(string) string) (bool, error) {
	switch v := getenv("ACCESS_LOG"); v {
	case "", "0":
		return false, nil
	case "1":
		return true, nil
	default:
		return false, fmt.Errorf("ACCESS_LOG=%q: want 1 to log every request, or 0 not to", v)
	}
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
