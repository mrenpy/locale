package db

import (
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
