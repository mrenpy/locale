package db

import (
	"database/sql"

	"locale/internal/qa"
	"locale/internal/rpy"
)

// SetTranslation stores a translation made by a person — typed in the editor
// (SourceEdit) or brought back from the history (SourceRestore) — and adds it
// to the history as a new version. Whatever a model wrote there before, the
// text is a person's now: it has been edited, or read and approved.
func (d *DB) SetTranslation(stringID int64, lang, text, status string, userID int64, source string) error {
	if text == "" {
		status = "untranslated"
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind, sourceText string
	if err := tx.QueryRow(`SELECT kind, source_text FROM strings WHERE id = ?`, stringID).Scan(&kind, &sourceText); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, updated_by, updated_at)
		VALUES(?,?,?,?,?,?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
			updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		stringID, lang, text, status, verdict(kind, sourceText, text), userID); err != nil {
		return err
	}
	if err := addHistory(tx, stringID, lang, text, status, userID, source); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------- checks ----------

// Statuses of Filter that list translations by the verdict of the checks.
const (
	StatusErrors   = "errors"   // markup the game will choke on
	StatusWarnings = "warnings" // lesser slips
)

// verdict is what the checks say about text as a translation of a string of
// this kind: Ren'Py formats a line of dialogue with %, and an interface
// string it does not (see qa.Check).
func verdict(kind, source, text string) qa.Severity {
	return qa.Verdict(source, text, kind == rpy.KindDialog)
}

// recheckString checks all translations of one string against a new source.
func recheckString(tx *sql.Tx, stringID int64, kind, source string) error {
	rows, err := tx.Query(`SELECT language, text FROM translations WHERE string_id = ? AND text != ''`, stringID)
	if err != nil {
		return err
	}
	texts := map[string]string{}
	for rows.Next() {
		var lang, text string
		if err := rows.Scan(&lang, &text); err != nil {
			rows.Close()
			return err
		}
		texts[lang] = text
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for lang, text := range texts {
		if _, err := tx.Exec(`UPDATE translations SET qa = ? WHERE string_id = ? AND language = ?`,
			verdict(kind, source, text), stringID, lang); err != nil {
			return err
		}
	}
	return nil
}

// recheckIfRulesChanged brings the stored verdicts in line with the rules of
// this build: all translations are checked again when the rules are newer
// than the ones the database was last checked with — including the first run
// of a version that has checks at all.
func (d *DB) recheckIfRulesChanged() error {
	var have string
	err := d.QueryRow(`SELECT value FROM meta WHERE key = 'qa_version'`).Scan(&have)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if have == qa.Version {
		return nil
	}
	return d.RecheckAll()
}

// RecheckAll runs the checks over every translation and stores the verdicts.
func (d *DB) RecheckAll() error {
	type item struct {
		id   int64
		lang string
		qa   qa.Severity
	}
	rows, err := d.Query(`SELECT t.string_id, t.language, s.kind, s.source_text, t.text, t.qa
		FROM translations t JOIN strings s ON s.id = t.string_id WHERE t.text != ''`)
	if err != nil {
		return err
	}
	var changed []item
	for rows.Next() {
		var it item
		var kind, source, text string
		var stored qa.Severity
		if err := rows.Scan(&it.id, &it.lang, &kind, &source, &text, &stored); err != nil {
			rows.Close()
			return err
		}
		if it.qa = verdict(kind, source, text); it.qa != stored {
			changed = append(changed, it)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, it := range changed {
		if _, err := tx.Exec(`UPDATE translations SET qa = ? WHERE string_id = ? AND language = ?`, it.qa, it.id, it.lang); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE translations SET qa = 0 WHERE text = '' AND qa != 0`); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES('qa_version', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`, qa.Version); err != nil {
		return err
	}
	return tx.Commit()
}

// IssueCounts returns how many translations into lang have errors and how
// many have only warnings, in the project or in one of its files. A warning
// on an approved translation is not counted: whoever approved it has seen
// that it differs from the original and meant it to. An error is counted
// whatever the status — the game cannot show the line either way.
func (d *DB) IssueCounts(projectID int64, lang, file string) (errors, warnings int, err error) {
	q := `SELECT COALESCE(SUM(t.qa = 2),0), COALESCE(SUM(t.qa = 1 AND t.status != 'approved'),0)
		FROM strings s JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND t.text != ''`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	err = d.read.QueryRow(q, args...).Scan(&errors, &warnings)
	return
}

// ---------- history ----------

// Where a version of a translation came from:
// edit | import | restore | initial | replace | machine | auto | revert | review.
const (
	SourceEdit    = "edit"    // saved in the editor
	SourceImport  = "import"  // read from an imported .rpy file
	SourceRestore = "restore" // an earlier version brought back
	SourceInitial = "initial" // already there when history started being kept
	SourceReplace = "replace" // changed by a search-and-replace over the project
	SourceMachine = "machine" // written by a model translating a file
	SourceAuto    = "auto"    // filled in from what was known already, see autofill.go
	SourceRevert  = "revert"  // someone's edits undone by an admin, see edits.go
	SourceReview  = "review"  // accepted from a model review suggestion
)

// Version is one state a translation has been in. Every change of text or
// status adds one; nothing is ever removed, so any of them can be restored.
type Version struct {
	ID        int64
	StringID  int64
	Language  string
	Text      string
	Status    string
	Source    string
	User      string // who made it; "" if unknown or the account is gone
	CreatedAt string
}

func addHistory(tx *sql.Tx, stringID int64, lang, text, status string, userID int64, source string) error {
	return addVersion(tx, stringID, lang, text, status, userID, source, source == SourceMachine)
}

// addVersion is addHistory for a version whose text may be a model's without
// a model having written it just now: one brought back by undoing edits.
func addVersion(tx *sql.Tx, stringID int64, lang, text, status string, userID int64, source string, machine bool) error {
	var user any
	if userID > 0 {
		user = userID
	}
	_, err := tx.Exec(`INSERT INTO translation_history(string_id, language, text, status, user_id, source, machine)
		VALUES(?,?,?,?,?,?,?)`, stringID, lang, text, status, user, source, machine)
	return err
}

const versionCols = `h.id, h.string_id, h.language, h.text, h.status, h.source, COALESCE(u.username,''), h.created_at
	FROM translation_history h LEFT JOIN users u ON u.id = h.user_id`

// History returns the versions of a translation, newest first.
func (d *DB) History(stringID int64, lang string, limit int) ([]Version, error) {
	rows, err := d.read.Query(`SELECT `+versionCols+` WHERE h.string_id = ? AND h.language = ? ORDER BY h.id DESC LIMIT ?`,
		stringID, lang, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Version
	for rows.Next() {
		var v Version
		if err := rows.Scan(&v.ID, &v.StringID, &v.Language, &v.Text, &v.Status, &v.Source, &v.User, &v.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// VersionByID returns one version.
func (d *DB) VersionByID(id int64) (*Version, error) {
	var v Version
	err := d.QueryRow(`SELECT `+versionCols+` WHERE h.id = ?`, id).
		Scan(&v.ID, &v.StringID, &v.Language, &v.Text, &v.Status, &v.Source, &v.User, &v.CreatedAt)
	if err != nil {
		return nil, err
	}
	return &v, nil
}
