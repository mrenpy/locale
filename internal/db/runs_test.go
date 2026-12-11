package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestLLMRuns(t *testing.T) {
	d := open(t)
	projID, err := d.CreateProject("Game")
	if err != nil {
		t.Fatal(err)
	}
	annID, err := d.CreateUser("ann", "hash", "admin")
	if err != nil {
		t.Fatal(err)
	}

	// LatestRun returns nil when no runs exist yet.
	if latest, err := d.LatestRun(projID, "russian", RunKindTranslate); err != nil || latest != nil {
		t.Fatalf("empty LatestRun: %+v, %v", latest, err)
	}

	// CreateRun applies default scope ("project") and status ("running").
	id1, err := d.CreateRun(LLMRun{
		ProjectID: projID,
		Language:  "russian",
		Kind:      RunKindTranslate,
		CreatedBy: annID,
		Stats:     `{"written":0}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.GetRun(id1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Scope != RunScopeProject || got.Status != RunStatusRunning || got.CreatedBy != annID || got.CreatedByName != "ann" || got.FinishedAt != "" {
		t.Fatalf("created run: %+v", got)
	}

	// UpdateRunCursor updates cursor_file, cursor_seq and stats.
	if err := d.UpdateRunCursor(id1, "script.rpy", 42, `{"written":30,"skipped":1}`); err != nil {
		t.Fatal(err)
	}
	got, err = d.GetRun(id1)
	if err != nil {
		t.Fatal(err)
	}
	if got.CursorFile != "script.rpy" || got.CursorSeq != 42 || got.Stats != `{"written":30,"skipped":1}` {
		t.Errorf("after cursor update: %+v", got)
	}
	if err := d.UpdateRunCursor(999999, "a.rpy", 1, ""); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("missing run cursor update: %v", err)
	}

	// SetRunStatus preserves stats when stats == "" and stamps finished_at on terminal status.
	if err := d.SetRunStatus(id1, RunStatusDone, "completed", ""); err != nil {
		t.Fatal(err)
	}
	got, err = d.GetRun(id1)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != RunStatusDone || got.Note != "completed" || got.Stats != `{"written":30,"skipped":1}` || got.FinishedAt == "" {
		t.Errorf("after done status: %+v", got)
	}
	// Moving back to paused clears finished_at.
	if err := d.SetRunStatus(id1, RunStatusPaused, "reopened", `{"written":30}`); err != nil {
		t.Fatal(err)
	}
	got, _ = d.GetRun(id1)
	if got.Status != RunStatusPaused || got.FinishedAt != "" || got.Stats != `{"written":30}` {
		t.Errorf("after paused status: %+v", got)
	}
	if err := d.SetRunStatus(999999, RunStatusFailed, "x", ""); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("missing run status update: %v", err)
	}

	// Create additional runs to test LatestRun, ListRuns and MarkOrphanedRuns.
	id2, err := d.CreateRun(LLMRun{
		ProjectID:       projID,
		Language:        "russian",
		Kind:            RunKindReviewA,
		Scope:           RunScopeFile,
		ScopeRef:        "script.rpy",
		IncludeApproved: true,
		CreatedBy:       annID,
	})
	if err != nil {
		t.Fatal(err)
	}
	id3, err := d.CreateRun(LLMRun{
		ProjectID: projID,
		Language:  "russian",
		Kind:      RunKindTranslate,
		Status:    RunStatusRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	latest, err := d.LatestRun(projID, "russian", RunKindTranslate)
	if err != nil || latest == nil || latest.ID != id3 {
		t.Fatalf("LatestRun translate: %+v, %v", latest, err)
	}
	latestRev, err := d.LatestRun(projID, "russian", RunKindReviewA)
	if err != nil || latestRev == nil || latestRev.ID != id2 || !latestRev.IncludeApproved || latestRev.ScopeRef != "script.rpy" {
		t.Fatalf("LatestRun review_a: %+v, %v", latestRev, err)
	}

	list, err := d.ListRuns(projID, "russian", "", 10)
	if err != nil || len(list) != 3 || list[0].ID != id3 || list[2].ID != id1 {
		t.Fatalf("ListRuns all: %+v, %v", list, err)
	}
	onlyTr, err := d.ListRuns(projID, "russian", RunKindTranslate, 1)
	if err != nil || len(onlyTr) != 1 || onlyTr[0].ID != id3 {
		t.Fatalf("ListRuns translate limit 1: %+v, %v", onlyTr, err)
	}

	// MarkOrphanedRuns moves only "running" rows (id2 and id3) to "paused".
	if err := d.SetRunStatus(id1, RunStatusDone, "done", ""); err != nil {
		t.Fatal(err)
	}
	n, err := d.MarkOrphanedRuns()
	if err != nil || n != 2 {
		t.Fatalf("MarkOrphanedRuns: n=%d err=%v", n, err)
	}
	for _, id := range []int64{id2, id3} {
		r, err := d.GetRun(id)
		if err != nil || r.Status != RunStatusPaused {
			t.Errorf("run %d after MarkOrphanedRuns: %+v, %v", id, r, err)
		}
	}
	if r1, _ := d.GetRun(id1); r1.Status != RunStatusDone {
		t.Errorf("completed run changed by MarkOrphanedRuns: %+v", r1)
	}
	// Running it again is a no-op.
	if n, err := d.MarkOrphanedRuns(); err != nil || n != 0 {
		t.Errorf("second MarkOrphanedRuns: n=%d err=%v", n, err)
	}

	// Deleting the project cascades to llm_runs.
	if err := d.DeleteProject(projID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRun(id3); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("run survived DeleteProject: %v", err)
	}
}

func TestProjectGameFiles(t *testing.T) {
	d := open(t)
	projID, err := d.CreateProject("Game")
	if err != nil {
		t.Fatal(err)
	}
	// Seed game files out of order, an engine file (ref_rank=1), an obsolete-only
	// game file, and a string without a ref_file.
	_, err = d.Exec(`INSERT INTO strings(project_id, kind, renpy_id, source_text, source_ref, ref_file, ref_line, ref_rank, obsolete, num) VALUES
		(?, 'dialog', 'z1', 'Z', 'game/z_end.rpy:10', 'z_end.rpy', 10, 0, 0, 1),
		(?, 'dialog', 'a1', 'A1', 'game/a_start.rpy:5', 'a_start.rpy', 5, 0, 0, 2),
		(?, 'dialog', 'a2', 'A2', 'game/a_start.rpy:9', 'a_start.rpy', 9, 0, 0, 3),
		(?, 'dialog', 'm1', 'M', 'game/chapters/mid.rpy:1', 'chapters/mid.rpy', 1, 0, 0, 4),
		(?, 'strings', '', 'Engine', 'renpy/common/00library.rpy:5', 'renpy/common/00library.rpy', 5, 1, 0, 5),
		(?, 'dialog', 'o1', 'Old', 'game/gone.rpy:1', 'gone.rpy', 1, 0, 1, 6),
		(?, 'strings', '', 'NoRef', '', '', 0, 0, 0, 7)`,
		projID, projID, projID, projID, projID, projID, projID)
	if err != nil {
		t.Fatal(err)
	}
	got, err := d.ProjectGameFiles(projID)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"a_start.rpy", "chapters/mid.rpy", "z_end.rpy"}
	if len(got) != len(want) {
		t.Fatalf("ProjectGameFiles: %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("file %d: %q, want %q", i, got[i], want[i])
		}
	}
}

func TestCharacterSpeechStyle(t *testing.T) {
	// Verify migrating an existing characters table without speech_style works twice.
	path := filepath.Join(t.TempDir(), "chars.db")
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = raw.Exec(`
CREATE TABLE projects(id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL, created_at TEXT NOT NULL DEFAULT (datetime('now')));
CREATE TABLE characters(project_id INTEGER NOT NULL, code TEXT NOT NULL, name TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '', PRIMARY KEY(project_id, code));
INSERT INTO projects(name) VALUES('Old');
INSERT INTO characters(project_id, code, name, note) VALUES(1, 's', 'Сильви', 'подруга');
`)
	if err != nil {
		t.Fatal(err)
	}
	raw.Close()

	for i := 0; i < 2; i++ {
		d, err := Open(path)
		if err != nil {
			t.Fatalf("pass %d: %v", i, err)
		}
		chars, err := d.Characters(1)
		if err != nil {
			t.Fatal(err)
		}
		if chars["s"].Name != "Сильви" || chars["s"].Note != "подруга" || chars["s"].SpeechStyle != "" {
			t.Errorf("pass %d migrated character: %+v", i, chars["s"])
		}
		d.Close()
	}

	d, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.SaveCharacters(1, []Character{
		{Code: "s", Name: "Сильви", Note: "подруга", SpeechStyle: "живо, на «ты»"},
		{Code: "m", SpeechStyle: "коротко и сухо"}, // speech style alone must be kept
	}); err != nil {
		t.Fatal(err)
	}
	chars, err := d.Characters(1)
	if err != nil {
		t.Fatal(err)
	}
	if chars["s"].SpeechStyle != "живо, на «ты»" || chars["m"].SpeechStyle != "коротко и сухо" {
		t.Errorf("saved characters: %+v", chars)
	}
	// Clearing all three fields removes the row.
	if err := d.SaveCharacters(1, []Character{{Code: "m"}}); err != nil {
		t.Fatal(err)
	}
	chars, _ = d.Characters(1)
	if _, ok := chars["m"]; ok {
		t.Errorf("empty character row was not removed: %+v", chars)
	}
}
