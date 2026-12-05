package db

import (
	"database/sql"

	"locale/internal/qa"
)

// What one person changed in translations, and undoing it: for an admin
// who finds a translator's work spoiled, by mistake or on purpose. The
// history of every translation (translation_history) says who made each
// version; undoing brings back the version before the person's own.

// Edit is a version a person made, with where it is.
type Edit struct {
	Version
	Project string // the project's name
	Slug    string
	Num     int // the string's number in its project
}

// UserEdits returns the versions user made since (a time.DateTime in UTC;
// "" for all), newest first and at most limit, and how many there are.
func (d *DB) UserEdits(userID int64, since string, limit int) ([]Edit, int, error) {
	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*) FROM translation_history WHERE user_id = ? AND created_at >= ?`, userID, since).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := d.read.Query(`SELECT h.id, h.string_id, h.language, h.text, h.status, h.source, h.created_at, p.name, p.slug, s.num
		FROM translation_history h JOIN strings s ON s.id = h.string_id JOIN projects p ON p.id = s.project_id
		WHERE h.user_id = ? AND h.created_at >= ? ORDER BY h.id DESC LIMIT ?`, userID, since, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []Edit
	for rows.Next() {
		var e Edit
		if err := rows.Scan(&e.ID, &e.StringID, &e.Language, &e.Text, &e.Status, &e.Source, &e.CreatedAt, &e.Project, &e.Slug, &e.Num); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// RevertEdits undoes what user changed in translations since (a
// time.DateTime in UTC): every translation whose latest version is theirs
// gets back the latest version before their own run of changes — someone
// else's, or one older than since — and a translation they began is
// cleared. A translation someone else changed after them is left as it is:
// it is not theirs any more. byID is who undoes; the versions brought back
// go into the history as new ones (SourceRevert). It returns how many
// translations were brought back and how many were left.
func (d *DB) RevertEdits(userID int64, since string, byID int64) (reverted, left int, err error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	type key struct {
		id   int64
		lang string
	}
	var touched []key
	rows, err := tx.Query(`SELECT DISTINCT string_id, language FROM translation_history WHERE user_id = ? AND created_at >= ? ORDER BY string_id, language`, userID, since)
	if err != nil {
		return 0, 0, err
	}
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.id, &k.lang); err != nil {
			rows.Close()
			return 0, 0, err
		}
		touched = append(touched, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, 0, err
	}
	for _, k := range touched {
		back, machine, theirs, err := versionBefore(tx, k.id, k.lang, userID, since)
		if err != nil {
			return 0, 0, err
		}
		if !theirs {
			left++
			continue
		}
		var source string
		if err := tx.QueryRow(`SELECT source_text FROM strings WHERE id = ?`, k.id).Scan(&source); err != nil {
			return 0, 0, err
		}
		status := back.Status
		if back.Text == "" {
			status = "untranslated"
		}
		// a model's text stays a model's: the «От модели» tab lists it again
		if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, machine, updated_by, updated_at)
			VALUES(?,?,?,?,?,?,?,datetime('now'))
			ON CONFLICT(string_id, language) DO UPDATE SET
				text = excluded.text, status = excluded.status, qa = excluded.qa, machine = excluded.machine,
				updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			k.id, k.lang, back.Text, status, qa.Verdict(source, back.Text), machine, byID); err != nil {
			return 0, 0, err
		}
		if err := addVersion(tx, k.id, k.lang, back.Text, status, byID, SourceRevert, machine); err != nil {
			return 0, 0, err
		}
		reverted++
	}
	return reverted, left, tx.Commit()
}

// versionBefore finds what undoing user's changes since brings back for a
// translation: the latest version before their latest run of versions —
// an empty one if they began it — and whether it is a model's text nobody
// checked. theirs is false when the latest version is not theirs, or older
// than since: then nothing is to be undone.
func versionBefore(tx *sql.Tx, stringID int64, lang string, userID int64, since string) (back Version, machine, theirs bool, err error) {
	rows, err := tx.Query(`SELECT text, status, source, machine, COALESCE(user_id, 0), created_at FROM translation_history
		WHERE string_id = ? AND language = ? ORDER BY id DESC`, stringID, lang)
	if err != nil {
		return back, false, false, err
	}
	defer rows.Close()
	back = Version{Status: "untranslated", Source: SourceEdit}
	for rows.Next() {
		var v Version
		var by int64
		if err := rows.Scan(&v.Text, &v.Status, &v.Source, &machine, &by, &v.CreatedAt); err != nil {
			return back, false, false, err
		}
		if by == userID && v.CreatedAt >= since {
			theirs = true // one more of their run, newest first
			continue
		}
		return v, machine, theirs, nil
	}
	return back, false, theirs, rows.Err()
}
