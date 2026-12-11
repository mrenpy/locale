package db

import (
	"database/sql"
	"strings"
)

// Review findings produced by the two-phase LLM review pass.
//
// Phase A (blind read of target text only) creates rows with state "open",
// capturing TextMark of the translation as it stood when flagged and whether
// it was approved. Phase B compares open findings with the source text and
// updates them to "suggested" or "false_positive". A human then resolves a
// finding to "accepted" or "rejected"; if the translation changed meanwhile,
// the finding is lazily marked "outdated". A fresh Phase A run over the same
// scope supersedes earlier live findings.

// StatusReview is the Filter.Status that lists strings with a live finding.
const StatusReview = "review"

// States of a review_findings row.
const (
	FindingOpen          = "open"
	FindingSuggested     = "suggested"
	FindingFalsePositive = "false_positive"
	FindingAccepted      = "accepted"
	FindingRejected      = "rejected"
	FindingSuperseded    = "superseded"
	FindingOutdated      = "outdated"
)

// Finding is one row in review_findings.
type Finding struct {
	ID              int64
	ProjectID       int64
	StringID        int64
	Language        string
	RunAID          int64
	RunBID          int64
	Scope           string // project | file
	ScopeRef        string // ref_file when Scope == "file"
	Category        string
	Reason          string
	State           string // open | suggested | false_positive | accepted | rejected | superseded | outdated
	TranslationMark string
	WasApproved     bool
	Suggestion      string
	Rationale       string
	CreatedAt       string // UTC, "YYYY-MM-DD HH:MM:SS"
	UpdatedAt       string // UTC, "YYYY-MM-DD HH:MM:SS"
	ResolvedBy      int64
	ResolvedAt      string // UTC, "YYYY-MM-DD HH:MM:SS"; "" while unresolved
}

const findingCols = `rf.id, rf.project_id, rf.string_id, rf.language,
	COALESCE(rf.run_a_id, 0), COALESCE(rf.run_b_id, 0),
	rf.scope, rf.scope_ref, rf.category, rf.reason, rf.state,
	rf.translation_mark, rf.was_approved, rf.suggestion, rf.rationale,
	rf.created_at, rf.updated_at, COALESCE(rf.resolved_by, 0), COALESCE(rf.resolved_at, '')`

func scanFinding(row interface{ Scan(...any) error }) (Finding, error) {
	var f Finding
	err := row.Scan(
		&f.ID, &f.ProjectID, &f.StringID, &f.Language,
		&f.RunAID, &f.RunBID,
		&f.Scope, &f.ScopeRef, &f.Category, &f.Reason, &f.State,
		&f.TranslationMark, &f.WasApproved, &f.Suggestion, &f.Rationale,
		&f.CreatedAt, &f.UpdatedAt, &f.ResolvedBy, &f.ResolvedAt,
	)
	return f, err
}

func nullableID(id int64) any {
	if id > 0 {
		return id
	}
	return nil
}

// CreateFinding inserts a new review_findings row in a short write transaction
// and returns its id. Empty Scope defaults to RunScopeProject and empty State
// defaults to FindingOpen.
func (d *DB) CreateFinding(f Finding) (int64, error) {
	if f.Scope == "" {
		f.Scope = RunScopeProject
	}
	if f.State == "" {
		f.State = FindingOpen
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO review_findings(
		project_id, string_id, language, run_a_id, run_b_id,
		scope, scope_ref, category, reason, state,
		translation_mark, was_approved, suggestion, rationale
	) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.ProjectID, f.StringID, f.Language, nullableID(f.RunAID), nullableID(f.RunBID),
		f.Scope, f.ScopeRef, f.Category, f.Reason, f.State,
		f.TranslationMark, f.WasApproved, f.Suggestion, f.Rationale)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// UpdateFindingB records Phase B's verdict (suggested or false_positive) on an
// open finding in a short write transaction. If the finding is no longer open
// (for example, resolved by a user while Phase B was running), it is left
// untouched and updated is false. Empty category preserves Phase A's category.
func (d *DB) UpdateFindingB(id int64, suggestion, rationale, category, state string, runBID int64) (updated bool, err error) {
	tx, err := d.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE review_findings
		SET suggestion = ?, rationale = ?,
		    category = CASE WHEN ? != '' THEN ? ELSE category END,
		    state = ?,
		    run_b_id = COALESCE(?, run_b_id),
		    updated_at = datetime('now')
		WHERE id = ? AND state = ?`,
		suggestion, rationale, category, category, state, nullableID(runBID), id, FindingOpen)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// ResolveFinding marks a finding as resolved (accepted or rejected) by byUser
// in a short write transaction. Returns sql.ErrNoRows if id does not exist.
func (d *DB) ResolveFinding(id int64, state string, byUser int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE review_findings
		SET state = ?, resolved_by = ?, resolved_at = datetime('now'), updated_at = datetime('now')
		WHERE id = ?`, state, nullableID(byUser), id)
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

// SupersedeOpen moves existing live findings (open, suggested, outdated) in
// the given scope to superseded in a short write transaction, leaving
// accepted, rejected and false_positive records intact as history. When scope
// is RunScopeFile and scopeRef is non-empty, only findings belonging to
// strings of that file are superseded.
func (d *DB) SupersedeOpen(projectID int64, lang, scope, scopeRef string) (int64, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var res sql.Result
	if scope == RunScopeFile && scopeRef != "" {
		res, err = tx.Exec(`UPDATE review_findings
			SET state = ?, updated_at = datetime('now')
			WHERE project_id = ? AND language = ?
			  AND state IN (?, ?, ?)
			  AND string_id IN (SELECT id FROM strings WHERE project_id = ? AND ref_file = ?)`,
			FindingSuperseded, projectID, lang,
			FindingOpen, FindingSuggested, FindingOutdated,
			projectID, scopeRef)
	} else {
		res, err = tx.Exec(`UPDATE review_findings
			SET state = ?, updated_at = datetime('now')
			WHERE project_id = ? AND language = ?
			  AND state IN (?, ?, ?)`,
			FindingSuperseded, projectID, lang,
			FindingOpen, FindingSuggested, FindingOutdated)
	}
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// MarkOutdated moves a live finding (open or suggested) to outdated in a short
// write transaction. Already resolved or superseded findings are left alone.
func (d *DB) MarkOutdated(id int64) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE review_findings
		SET state = ?, updated_at = datetime('now')
		WHERE id = ? AND state IN (?, ?)`,
		FindingOutdated, id, FindingOpen, FindingSuggested); err != nil {
		return err
	}
	return tx.Commit()
}

// Finding returns one review finding by id through the read pool;
// sql.ErrNoRows if absent.
func (d *DB) Finding(id int64) (*Finding, error) {
	f, err := scanFinding(d.read.QueryRow(`SELECT `+findingCols+` FROM review_findings rf WHERE rf.id = ?`, id))
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// ListFindings returns findings of a project and language through the read
// pool, ordered by id ascending. Non-empty states narrows the set; limit > 0
// caps the number of rows returned.
func (d *DB) ListFindings(projectID int64, lang string, states []string, limit int) ([]Finding, error) {
	q := `SELECT ` + findingCols + ` FROM review_findings rf WHERE rf.project_id = ? AND rf.language = ?`
	args := []any{projectID, lang}
	if len(states) > 0 {
		q += ` AND rf.state IN (?` + strings.Repeat(",?", len(states)-1) + `)`
		for _, st := range states {
			args = append(args, st)
		}
	}
	q += ` ORDER BY rf.id ASC`
	if limit > 0 {
		q += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListOpenFindings returns live-string findings in state "open" with id >
// afterID for Phase B, filtered by scopeRef when scope is RunScopeFile, in
// deterministic id ascending order through the read pool.
func (d *DB) ListOpenFindings(projectID int64, lang, scope, scopeRef string, afterID int64) ([]Finding, error) {
	q := `SELECT ` + findingCols + `
		FROM review_findings rf
		JOIN strings s ON s.id = rf.string_id
		WHERE rf.project_id = ? AND rf.language = ? AND rf.state = ? AND s.obsolete = 0 AND rf.id > ?`
	args := []any{projectID, lang, FindingOpen, afterID}
	if scope == RunScopeFile && scopeRef != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, scopeRef)
	}
	q += ` ORDER BY rf.id ASC`
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Finding
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// CountOpenFindings returns how many open findings exist on live strings for
// the given project, language and optional file scope through the read pool.
func (d *DB) CountOpenFindings(projectID int64, lang, scope, scopeRef string) (int, error) {
	q := `SELECT COUNT(*) FROM review_findings rf
		JOIN strings s ON s.id = rf.string_id
		WHERE rf.project_id = ? AND rf.language = ? AND rf.state = ? AND s.obsolete = 0`
	args := []any{projectID, lang, FindingOpen}
	if scope == RunScopeFile && scopeRef != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, scopeRef)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// LiveFindingsCount returns how many live (non-obsolete) strings in project
// and lang have an active finding (open, suggested or outdated), through the
// read pool.
func (d *DB) LiveFindingsCount(projectID int64, lang string) (int, error) {
	return d.LiveFindingsCountInFile(projectID, lang, "")
}

// LiveFindingsCountInFile is LiveFindingsCount optionally narrowed to one
// source file (empty file counts the whole project).
func (d *DB) LiveFindingsCountInFile(projectID int64, lang, file string) (int, error) {
	q := `SELECT COUNT(DISTINCT rf.string_id)
		FROM review_findings rf
		JOIN strings s ON s.id = rf.string_id
		WHERE rf.project_id = ? AND rf.language = ? AND s.obsolete = 0
		  AND rf.state IN (?, ?, ?)`
	args := []any{projectID, lang, FindingOpen, FindingSuggested, FindingOutdated}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// FindingsForStrings returns the latest live finding (open, suggested or
// outdated) for each requested string id in project and lang through the read
// pool.
func (d *DB) FindingsForStrings(projectID int64, lang string, stringIDs []int64) (map[int64]Finding, error) {
	out := make(map[int64]Finding)
	if len(stringIDs) == 0 || lang == "" {
		return out, nil
	}
	q := `SELECT ` + findingCols + `
		FROM review_findings rf
		WHERE rf.project_id = ? AND rf.language = ?
		  AND rf.state IN (?, ?, ?)
		  AND rf.string_id IN (?` + strings.Repeat(",?", len(stringIDs)-1) + `)
		ORDER BY rf.id DESC`
	args := make([]any, 0, 5+len(stringIDs))
	args = append(args, projectID, lang, FindingOpen, FindingSuggested, FindingOutdated)
	for _, id := range stringIDs {
		args = append(args, id)
	}
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		f, err := scanFinding(rows)
		if err != nil {
			return nil, err
		}
		if _, exists := out[f.StringID]; !exists {
			out[f.StringID] = f
		}
	}
	return out, rows.Err()
}

// NextFindingStringID returns the string number (for URLs) of the first
// non-obsolete string after afterID in script order (ref_rank, ref_file,
// ref_line, id — matching Navigate) that has a live review finding (open,
// suggested or outdated) in project and lang, or 0 if none exists. When
// afterID <= 0 it returns the first matching string in script order.
func (d *DB) NextFindingStringID(projectID int64, lang string, afterID int64) (int, error) {
	var num int
	var err error
	if afterID <= 0 {
		err = d.read.QueryRow(`SELECT s.num
			FROM review_findings rf
			JOIN strings s ON s.id = rf.string_id
			WHERE rf.project_id = ? AND rf.language = ?
			  AND rf.state IN (?, ?, ?)
			  AND s.project_id = ? AND s.obsolete = 0
			ORDER BY `+stringOrder+`
			LIMIT 1`,
			projectID, lang, FindingOpen, FindingSuggested, FindingOutdated,
			projectID,
		).Scan(&num)
	} else {
		err = d.read.QueryRow(`SELECT s.num
			FROM strings cur
			JOIN review_findings rf ON rf.project_id = ? AND rf.language = ?
			  AND rf.state IN (?, ?, ?)
			JOIN strings s ON s.id = rf.string_id
			WHERE cur.id = ? AND cur.project_id = ?
			  AND s.project_id = ? AND s.obsolete = 0
			  AND `+stringKey+` > (cur.ref_rank, cur.ref_file, cur.ref_line, cur.id)
			ORDER BY `+stringOrder+`
			LIMIT 1`,
			projectID, lang, FindingOpen, FindingSuggested, FindingOutdated,
			afterID, projectID, projectID,
		).Scan(&num)
	}
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}

// PrevFindingStringID returns the string number (for URLs) of the last
// non-obsolete string before beforeID in script order (ref_rank, ref_file,
// ref_line, id — matching Navigate) that has a live review finding (open,
// suggested or outdated) in project and lang, or 0 if none exists.
func (d *DB) PrevFindingStringID(projectID int64, lang string, beforeID int64) (int, error) {
	if beforeID <= 0 {
		return 0, nil
	}
	var num int
	err := d.read.QueryRow(`SELECT s.num
		FROM strings cur
		JOIN review_findings rf ON rf.project_id = ? AND rf.language = ?
		  AND rf.state IN (?, ?, ?)
		JOIN strings s ON s.id = rf.string_id
		WHERE cur.id = ? AND cur.project_id = ?
		  AND s.project_id = ? AND s.obsolete = 0
		  AND `+stringKey+` < (cur.ref_rank, cur.ref_file, cur.ref_line, cur.id)
		ORDER BY `+stringOrderDesc+`
		LIMIT 1`,
		projectID, lang, FindingOpen, FindingSuggested, FindingOutdated,
		beforeID, projectID, projectID,
	).Scan(&num)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}
