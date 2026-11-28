package db

import (
	"database/sql"

	"locale/internal/qa"
	"locale/internal/rpy"
)

// Filling in what is already known.
//
// Much of a game needs no translator: lines that are nothing but "..." or
// "!", and the strings every Ren'Py game has — the engine's own menus and
// messages (common.rpy), the stock screens — which someone on this server has
// probably translated before. AutoFill gives such strings their translation
// right away, so a new project starts with them done.
//
// It only ever fills strings that have no translation, and only where the
// match is exact and safe to take without looking:
//
//   - a string without words is its own translation;
//   - an interface string (a `strings` block: menus, buttons, the engine's
//     texts) takes the translation the same string has in any project —
//     the most used one if they differ, the newest among equals;
//   - a line of dialogue takes the translation of the same line said by the
//     same character in the same project, and only if there is just one:
//     a line can mean something else in another mouth or another game.
//
// What a model wrote and nobody has checked, and what the checks call
// broken, is not passed on.

// AutoFillResult says how many strings were filled, by what.
type AutoFillResult struct {
	Symbols int // strings without words, given their own text
	Memory  int // strings given a translation that existed already
}

// Total is the number of strings filled.
func (r AutoFillResult) Total() int { return r.Symbols + r.Memory }

// Add sums results.
func (r *AutoFillResult) Add(o AutoFillResult) {
	r.Symbols += o.Symbols
	r.Memory += o.Memory
}

// AutoFill fills the untranslated strings of a project into lang with the
// translations that are known without a translator (see above). userID signs
// the versions in the history; 0 for none.
func (d *DB) AutoFill(projectID int64, lang string, userID int64) (AutoFillResult, error) {
	var res AutoFillResult
	if lang == "" {
		return res, nil
	}
	type item struct {
		id      int64
		kind    string
		speaker string
		source  string
	}
	rows, err := d.Query(`SELECT s.id, s.kind, s.speaker, s.source_text
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text != '' AND COALESCE(t.text,'') = ''
		ORDER BY s.id`, lang, projectID)
	if err != nil {
		return res, err
	}
	var todo []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.kind, &it.speaker, &it.source); err != nil {
			rows.Close()
			return res, err
		}
		todo = append(todo, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(todo) == 0 {
		return res, err
	}

	tx, err := d.Begin()
	if err != nil {
		return res, err
	}
	defer tx.Rollback()
	var user any
	if userID > 0 {
		user = userID
	}
	for _, it := range todo {
		text, symbols := "", false
		switch {
		case !rpy.HasWords(it.source):
			text, symbols = it.source, true
		case it.kind == rpy.KindStrings:
			text, err = knownString(tx, lang, it.source)
		default:
			text, err = knownLine(tx, projectID, lang, it.speaker, it.source)
		}
		if err != nil {
			return res, err
		}
		if text == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, machine, updated_by, updated_at)
			VALUES(?,?,?,'translated',?,0,?,datetime('now'))
			ON CONFLICT(string_id, language) DO UPDATE SET
				text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
				updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			it.id, lang, text, qa.Verdict(it.source, text), user); err != nil {
			return res, err
		}
		if err := addHistory(tx, it.id, lang, text, "translated", userID, SourceAuto); err != nil {
			return res, err
		}
		if symbols {
			res.Symbols++
		} else {
			res.Memory++
		}
	}
	return res, tx.Commit()
}

// What may be passed on: a text that is there, that a person wrote or
// accepted, and that the checks do not call broken.
const trusted = `t.text != '' AND t.machine = 0 AND t.qa < 2`

// knownString returns the translation an interface string has on this
// server: the one most projects use, the newest of them if it is a draw.
// "" if nobody has translated it.
func knownString(tx *sql.Tx, lang, source string) (string, error) {
	var text string
	err := tx.QueryRow(`SELECT t.text FROM strings o
		JOIN translations t ON t.string_id = o.id AND t.language = ?
		WHERE o.source_text = ? AND o.kind = 'strings' AND `+trusted+`
		GROUP BY t.text ORDER BY COUNT(*) DESC, MAX(COALESCE(t.updated_at,'')) DESC, t.text LIMIT 1`,
		lang, source).Scan(&text)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return text, err
}

// knownLine returns the translation of the same line of dialogue said by the
// same character elsewhere in the project, if it has been translated one way
// only. "" otherwise.
func knownLine(tx *sql.Tx, projectID int64, lang, speaker, source string) (string, error) {
	rows, err := tx.Query(`SELECT DISTINCT o.speaker, t.text FROM strings o
		JOIN translations t ON t.string_id = o.id AND t.language = ?
		WHERE o.project_id = ? AND o.source_text = ? AND o.kind = 'dialog' AND `+trusted,
		lang, projectID, source)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	who, found := SpeakerCode(speaker), ""
	for rows.Next() {
		var otherSpeaker, text string
		if err := rows.Scan(&otherSpeaker, &text); err != nil {
			return "", err
		}
		// `e happy` and `e` are one character; narration matches narration
		if SpeakerCode(otherSpeaker) != who || (who == "" && otherSpeaker != speaker) {
			continue
		}
		if found != "" && found != text {
			return "", nil // translated in more than one way: someone has to choose
		}
		found = text
	}
	return found, rows.Err()
}
