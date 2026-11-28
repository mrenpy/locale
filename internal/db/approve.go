package db

import (
	"crypto/sha1"
	"encoding/hex"
)

// Approving many translations at once.
//
// A reviewer reads a page of the list faster than they can open its lines
// one by one, so the list lets them approve what they have read in one go.
// What they approve is what they saw: every translation comes with a mark of
// its text as the page showed it, and one that has changed since — someone
// edited it, a model wrote over it — is left for another look.

// TextMark is a short fingerprint of a translation's text.
func TextMark(text string) string {
	sum := sha1.Sum([]byte(text))
	return hex.EncodeToString(sum[:6])
}

// Pick names a translation as a page showed it: the string by its number in
// the project, the text by its mark.
type Pick struct {
	Num  int
	Mark string
}

// ApproveShown approves the translations into lang that picks name, where
// the text is still the one that was shown. It returns how many were
// approved and how many were not because they had changed — edited, emptied,
// or gone from the project. One that is approved already is passed over
// without a word. Each approval is a version in the history, signed by
// userID, and makes a model's draft the reviewer's own.
func (d *DB) ApproveShown(projectID int64, lang string, picks []Pick, userID int64) (approved, changed int, err error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	seen := map[int]bool{}
	for _, p := range picks {
		if seen[p.Num] {
			continue
		}
		seen[p.Num] = true
		var id int64
		var text, status string
		err := tx.QueryRow(`SELECT s.id, COALESCE(t.text,''), COALESCE(t.status,'')
			FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
			WHERE s.project_id = ? AND s.num = ? AND s.obsolete = 0`, lang, projectID, p.Num).Scan(&id, &text, &status)
		switch {
		case err != nil: // no such string any more
			changed++
			continue
		case text == "" || TextMark(text) != p.Mark:
			changed++
			continue
		case status == "approved":
			continue
		}
		if _, err := tx.Exec(`UPDATE translations SET status = 'approved', machine = 0, updated_by = ?, updated_at = datetime('now')
			WHERE string_id = ? AND language = ?`, userID, id, lang); err != nil {
			return 0, 0, err
		}
		if err := addHistory(tx, id, lang, text, "approved", userID, SourceEdit); err != nil {
			return 0, 0, err
		}
		approved++
	}
	return approved, changed, tx.Commit()
}

// ClearShown removes the translations into lang that picks name, where the
// text is still the one that was shown — for taking back a batch that turned
// out wrong: everything a search for a mistranslated word found, say. It
// returns how many were removed and how many were not because they had
// changed. A removed translation is not lost: the string becomes
// untranslated, and the text stays in its history, signed by userID, to be
// brought back from there.
func (d *DB) ClearShown(projectID int64, lang string, picks []Pick, userID int64) (cleared, changed int, err error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	seen := map[int]bool{}
	for _, p := range picks {
		if seen[p.Num] {
			continue
		}
		seen[p.Num] = true
		var id int64
		var text string
		err := tx.QueryRow(`SELECT s.id, COALESCE(t.text,'')
			FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
			WHERE s.project_id = ? AND s.num = ? AND s.obsolete = 0`, lang, projectID, p.Num).Scan(&id, &text)
		if err != nil || text == "" || TextMark(text) != p.Mark {
			changed++ // gone, emptied already, or not what was shown
			continue
		}
		if _, err := tx.Exec(`UPDATE translations SET text = '', status = 'untranslated', qa = 0, machine = 0,
			updated_by = ?, updated_at = datetime('now') WHERE string_id = ? AND language = ?`, userID, id, lang); err != nil {
			return 0, 0, err
		}
		if err := addHistory(tx, id, lang, "", "untranslated", userID, SourceEdit); err != nil {
			return 0, 0, err
		}
		cleared++
	}
	return cleared, changed, tx.Commit()
}
