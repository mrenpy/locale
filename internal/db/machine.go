package db

import (
	"database/sql"

	"locale/internal/qa"
)

// Translations a model writes when it is given a whole file (see package
// llm, file.go). They are stored as ordinary translations — "translated",
// counted in the progress, exported — and marked as the model's until a
// person edits or approves them, so that they can be found and read.

// StatusMachine is the Filter.Status that lists translations a model wrote
// and nobody has checked yet.
const StatusMachine = "machine"

// FileStrings returns the strings of one source file that are in the game,
// in script order, with their translations into lang.
func (d *DB) FileStrings(projectID int64, lang, file string) ([]StringRow, error) {
	from, args := Filter{Lang: lang, File: file}.from(projectID)
	return d.stringRows(`SELECT `+stringCols+`, `+transCols+from+` ORDER BY `+stringOrder, args...)
}

// MachineLine is a translation a model made for a string.
type MachineLine struct {
	StringID int64
	Text     string
}

// SaveMachineTranslations stores what a model translated, for the strings
// that still have no translation into lang: a person who got there first is
// not overwritten, and a string that has left the game meanwhile — deleted,
// or marked obsolete — is passed over. It returns how many translations were
// written and how many strings were gone. userID is who started the model;
// the versions in the history are signed with it.
func (d *DB) SaveMachineTranslations(lang string, lines []MachineLine, userID int64) (written, gone int, err error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var user any
	if userID > 0 {
		user = userID
	}
	for _, l := range lines {
		if l.Text == "" {
			continue
		}
		var source string
		switch err := tx.QueryRow(`SELECT source_text FROM strings WHERE id = ? AND obsolete = 0`, l.StringID).Scan(&source); err {
		case nil:
		case sql.ErrNoRows:
			gone++
			continue
		default:
			return 0, 0, err
		}
		var current string
		if err := tx.QueryRow(`SELECT text FROM translations WHERE string_id = ? AND language = ?`, l.StringID, lang).Scan(&current); err != nil && err != sql.ErrNoRows {
			return 0, 0, err
		}
		if current != "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, machine, updated_by, updated_at)
			VALUES(?,?,?,'translated',?,1,?,datetime('now'))
			ON CONFLICT(string_id, language) DO UPDATE SET
				text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 1,
				updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			l.StringID, lang, l.Text, qa.Verdict(source, l.Text), user); err != nil {
			return 0, 0, err
		}
		if err := addHistory(tx, l.StringID, lang, l.Text, "translated", userID, SourceMachine); err != nil {
			return 0, 0, err
		}
		written++
	}
	return written, gone, tx.Commit()
}

// MachineCount returns how many translations into lang are still as a model
// wrote them, in the project or in one of its files.
func (d *DB) MachineCount(projectID int64, lang, file string) (int, error) {
	q := `SELECT COUNT(*) FROM strings s JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND t.text != '' AND t.machine = 1`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}
