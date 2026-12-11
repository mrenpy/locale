package db

import (
	"database/sql"
	"errors"
)

// Persistent LLM runs (project-wide translation passes and two-phase review
// passes). State is checkpointed in SQLite so progress, cursor position and
// outcomes survive server restarts; on startup any run left in "running" is
// moved to "paused" by MarkOrphanedRuns so an admin decides whether to resume.

// Kinds of persistent LLM runs.
const (
	RunKindTranslate = "translate"
	RunKindReviewA   = "review_a"
	RunKindReviewB   = "review_b"
)

// Scopes of persistent LLM runs.
const (
	RunScopeProject = "project"
	RunScopeFile    = "file"
)

// States of a persistent LLM run.
const (
	RunStatusRunning = "running"
	RunStatusPaused  = "paused"
	RunStatusDone    = "done"
	RunStatusFailed  = "failed"
	RunStatusStopped = "stopped"
)

// LLMRun is one persistent background model run stored in llm_runs.
type LLMRun struct {
	ID              int64
	ProjectID       int64
	Language        string
	Kind            string // translate | review_a | review_b
	Scope           string // project | file
	ScopeRef        string // ref_file when Scope == "file"
	Status          string // running | paused | done | failed | stopped
	CursorFile      string
	CursorSeq       int
	IncludeApproved bool
	CreatedBy       int64
	CreatedByName   string // username, "" if unknown or account deleted
	CreatedAt       string // UTC, "YYYY-MM-DD HH:MM:SS"
	UpdatedAt       string // UTC, "YYYY-MM-DD HH:MM:SS"
	FinishedAt      string // UTC, "YYYY-MM-DD HH:MM:SS"; "" while open
	Note            string
	Stats           string // free-form JSON counters
}

const llmRunCols = `r.id, r.project_id, r.language, r.kind, r.scope, r.scope_ref, r.status,
	r.cursor_file, r.cursor_seq, r.include_approved, COALESCE(r.created_by, 0), COALESCE(u.username, ''),
	r.created_at, r.updated_at, COALESCE(r.finished_at, ''), r.note, r.stats`

func scanLLMRun(row interface{ Scan(...any) error }) (LLMRun, error) {
	var r LLMRun
	err := row.Scan(
		&r.ID, &r.ProjectID, &r.Language, &r.Kind, &r.Scope, &r.ScopeRef, &r.Status,
		&r.CursorFile, &r.CursorSeq, &r.IncludeApproved, &r.CreatedBy, &r.CreatedByName,
		&r.CreatedAt, &r.UpdatedAt, &r.FinishedAt, &r.Note, &r.Stats,
	)
	return r, err
}

func runStatusFinished(status string) bool {
	return status == RunStatusDone || status == RunStatusFailed || status == RunStatusStopped
}

// CreateRun inserts a new llm_runs row in a short write transaction and
// returns its id. Empty Scope defaults to RunScopeProject and empty Status
// defaults to RunStatusRunning.
func (d *DB) CreateRun(r LLMRun) (int64, error) {
	if r.Scope == "" {
		r.Scope = RunScopeProject
	}
	if r.Status == "" {
		r.Status = RunStatusRunning
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var user any
	if r.CreatedBy > 0 {
		user = r.CreatedBy
	}
	res, err := tx.Exec(`INSERT INTO llm_runs(
		project_id, language, kind, scope, scope_ref, status,
		cursor_file, cursor_seq, include_approved, created_by, note, stats
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ProjectID, r.Language, r.Kind, r.Scope, r.ScopeRef, r.Status,
		r.CursorFile, r.CursorSeq, r.IncludeApproved, user, r.Note, r.Stats)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// UpdateRunCursor advances a run's checkpoint and updates its JSON stats in a
// short write transaction. Returns sql.ErrNoRows if id does not exist.
func (d *DB) UpdateRunCursor(id int64, cursorFile string, cursorSeq int, stats string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE llm_runs
		SET cursor_file = ?, cursor_seq = ?, stats = ?, updated_at = datetime('now')
		WHERE id = ?`, cursorFile, cursorSeq, stats, id)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// SetRunStatus changes a run's status and note in a short write transaction.
// Terminal statuses (done, failed, stopped) stamp finished_at; non-terminal
// statuses (running, paused) clear finished_at. Passing an empty stats string
// preserves the previously stored stats. Returns sql.ErrNoRows if id does not
// exist.
func (d *DB) SetRunStatus(id int64, status, note, stats string) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var res sql.Result
	if runStatusFinished(status) {
		res, err = tx.Exec(`UPDATE llm_runs
			SET status = ?, note = ?,
			    stats = CASE WHEN ? != '' THEN ? ELSE stats END,
			    updated_at = datetime('now'),
			    finished_at = datetime('now')
			WHERE id = ?`, status, note, stats, stats, id)
	} else {
		res, err = tx.Exec(`UPDATE llm_runs
			SET status = ?, note = ?,
			    stats = CASE WHEN ? != '' THEN ? ELSE stats END,
			    updated_at = datetime('now'),
			    finished_at = NULL
			WHERE id = ?`, status, note, stats, stats, id)
	}
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// GetRun returns one run by id through the read pool; sql.ErrNoRows if absent.
func (d *DB) GetRun(id int64) (*LLMRun, error) {
	r, err := scanLLMRun(d.read.QueryRow(`SELECT `+llmRunCols+`
		FROM llm_runs r LEFT JOIN users u ON u.id = r.created_by
		WHERE r.id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// LatestRun returns the newest run for project, language and kind through the
// read pool, or nil if none exists.
func (d *DB) LatestRun(projectID int64, lang, kind string) (*LLMRun, error) {
	r, err := scanLLMRun(d.read.QueryRow(`SELECT `+llmRunCols+`
		FROM llm_runs r LEFT JOIN users u ON u.id = r.created_by
		WHERE r.project_id = ? AND r.language = ? AND r.kind = ?
		ORDER BY r.id DESC LIMIT 1`, projectID, lang, kind))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ListRuns returns the run history of a project, newest first, through the
// read pool. Non-empty lang and kind narrow the list; limit > 0 caps rows.
func (d *DB) ListRuns(projectID int64, lang, kind string, limit int) ([]LLMRun, error) {
	q := `SELECT ` + llmRunCols + ` FROM llm_runs r LEFT JOIN users u ON u.id = r.created_by WHERE r.project_id = ?`
	args := []any{projectID}
	if lang != "" {
		q += ` AND r.language = ?`
		args = append(args, lang)
	}
	if kind != "" {
		q += ` AND r.kind = ?`
		args = append(args, kind)
	}
	q += ` ORDER BY r.id DESC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LLMRun
	for rows.Next() {
		r, err := scanLLMRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ProjectGameFiles returns the distinct non-empty game source files
// (ref_rank = 0) of a project that have at least one live (obsolete = 0)
// string, ordered in script order (matching stringOrder). Engine files
// (ref_rank = 1, e.g. renpy/common) are excluded intentionally in Stage 2a:
// engine translations are handled via the existing single-file translation UI.
func (d *DB) ProjectGameFiles(projectID int64) ([]string, error) {
	rows, err := d.read.Query(`SELECT DISTINCT ref_file FROM strings
		WHERE project_id = ? AND obsolete = 0 AND ref_rank = 0 AND ref_file != ''
		ORDER BY ref_file`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var f string
		if err := rows.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// MarkOrphanedRuns moves every run left in "running" (for example after a
// server crash or ungraceful stop) to "paused" in a short write transaction.
// Runs are not resumed automatically on startup; an admin resumes them.
func (d *DB) MarkOrphanedRuns() (int64, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE llm_runs SET status = ?, updated_at = datetime('now') WHERE status = ?`,
		RunStatusPaused, RunStatusRunning)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}
