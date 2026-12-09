package db

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The reads of pages do not wait for a write under way: they see what was
// committed before it began, and what it commits once it has. Their
// connections cannot write.
func TestPagesReadWhileAWriteRuns(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	var id int64
	if err := d.QueryRow(`SELECT id FROM strings WHERE source_text = 'Hello.'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	text := func(rows []StringRow) string {
		for _, r := range rows {
			if r.ID == id {
				return r.Text
			}
		}
		return "(none)"
	}

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE translations SET text = 'Пока.' WHERE string_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	type read struct {
		rows []StringRow
		err  error
	}
	done := make(chan read, 1)
	go func() {
		rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50)
		if err == nil {
			_, err = d.History(id, "russian", 10)
		}
		if err == nil {
			_, _, err = d.LanguageProgress(pid)
		}
		if err == nil {
			_, err = d.AllStringsForExport(pid, "russian")
		}
		done <- read{rows, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || text(r.rows) != "Привет." {
			t.Errorf("read during the write: %q, %v", text(r.rows), r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a page's read waited for the write")
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if rows, _, err := d.ListStrings(pid, Filter{Lang: "russian"}, 1, 50); err != nil || text(rows) != "Пока." {
		t.Errorf("read after the write: %q, %v", text(rows), err)
	}

	if _, err := d.read.Exec(`DELETE FROM meta`); err == nil {
		t.Errorf("a connection for reads wrote")
	}
}

// Special URI characters (#, %) in the database path must be escaped so they
// do not truncate WAL, foreign_keys, busy_timeout or query_only pragmas.
func TestOpenPathWithSpecialURICharacters(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "C# 100%")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "locale.db")
	d, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	defer d.Close()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("database file was not created at %q: %v", path, err)
	}

	var mode string
	if err := d.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q (%v), want wal", mode, err)
	}
	var fk, timeout int
	if err := d.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Errorf("foreign_keys = %d (%v), want 1", fk, err)
	}
	if err := d.QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil || timeout != 15000 {
		t.Errorf("write busy_timeout = %d (%v), want 15000", timeout, err)
	}
	var ro, rTimeout int
	if err := d.read.QueryRow(`PRAGMA query_only`).Scan(&ro); err != nil || ro != 1 {
		t.Errorf("read query_only = %d (%v), want 1", ro, err)
	}
	if err := d.read.QueryRow(`PRAGMA busy_timeout`).Scan(&rTimeout); err != nil || rTimeout != 15000 {
		t.Errorf("read busy_timeout = %d (%v), want 15000", rTimeout, err)
	}
	if _, err := d.read.Exec(`DELETE FROM meta`); err == nil {
		t.Errorf("read pool allowed a write when path had #")
	}
}

// Two separate DB handles on the same WAL file (e.g. server + CLI command)
// running SELECT-then-WRITE transactions at once must wait on busy_timeout
// instead of failing immediately with SQLITE_BUSY_SNAPSHOT.
func TestConcurrentConnectionsAvoidBusySnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	d1, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d1.Close()
	d2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d2.Close()

	// Both transactions read first, then write; with BEGIN DEFERRED both take
	// a shared snapshot and the second one fails immediately on upgrade with
	// SQLITE_BUSY_SNAPSHOT, bypassing busy_timeout. With _txlock=immediate the
	// second Begin() waits cleanly until the first commits.
	tx1, err := d1.Begin()
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := tx1.QueryRow(`SELECT COUNT(*) FROM meta`).Scan(&count); err != nil {
		tx1.Rollback()
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		tx2, err := d2.Begin()
		if err != nil {
			errCh <- err
			return
		}
		defer tx2.Rollback()
		var n int
		if err := tx2.QueryRow(`SELECT COUNT(*) FROM meta`).Scan(&n); err != nil {
			errCh <- err
			return
		}
		if _, err := tx2.Exec(`INSERT INTO meta(key, value) VALUES('from_d2', 'ok')`); err != nil {
			errCh <- err
			return
		}
		errCh <- tx2.Commit()
	}()

	// let d2 start its transaction while tx1 is still open and has not written yet
	time.Sleep(80 * time.Millisecond)
	if _, err := tx1.Exec(`INSERT INTO meta(key, value) VALUES('from_d1', 'ok')`); err != nil {
		tx1.Rollback()
		t.Fatalf("tx1 write: %v", err)
	}
	if err := tx1.Commit(); err != nil {
		t.Fatalf("tx1 commit: %v", err)
	}
	wg.Wait()
	if err := <-errCh; err != nil {
		t.Fatalf("tx2 failed under concurrent write: %v", err)
	}
}

// Healthy and page-rendering helpers must use the read pool so a long write
// (such as VACUUM INTO or import) does not block health checks or page views.
func TestHealthyAndPageHelpersReadWhileAWriteRuns(t *testing.T) {
	d := open(t)
	uid, _ := d.CreateUser("ann", "x", "admin")
	if err := d.OpenSession("read-tok", uid, "x", "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)
	var id int64
	if err := d.QueryRow(`SELECT id FROM strings WHERE source_text = 'Hello.'`).Scan(&id); err != nil {
		t.Fatal(err)
	}

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := d.Healthy(ctx); err != nil {
			done <- err
			return
		}
		if _, err := d.UserBySessionRead("read-tok"); err != nil {
			done <- err
			return
		}
		if _, err := d.ProjectBySlugRead("Game"); err != nil {
			done <- err
			return
		}
		if ok, err := d.CanAccessProjectRead(uid, pid, false); err != nil || ok {
			done <- err
			return
		}
		if _, err := d.StringByNumRead(pid, 1); err != nil {
			done <- err
			return
		}
		if _, err := d.TranslationForRead(id, "russian"); err != nil {
			done <- err
			return
		}
		if _, err := d.Characters(pid); err != nil {
			done <- err
			return
		}
		if _, err := d.MachineSuggestionsFor(id, "russian"); err != nil {
			done <- err
			return
		}
		if _, err := d.ListProjects(uid, true); err != nil {
			done <- err
			return
		}
		if _, err := d.ListMembers(pid); err != nil {
			done <- err
			return
		}
		if _, err := d.ListTranslators(); err != nil {
			done <- err
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("read helper failed during write tx: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Healthy or a page helper blocked on the write connection")
	}
}
