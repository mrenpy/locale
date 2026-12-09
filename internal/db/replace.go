package db

import (
	"strings"
	"unicode/utf8"

	"locale/internal/qa"
)

// ReplaceOptions describe a search-and-replace over the translations of a
// project into one language.
type ReplaceOptions struct {
	Find      string
	Replace   string
	MatchCase bool
	WholeWord bool   // do not match inside a longer word
	File      string // only this source file; "" = all
}

// Span is a stretch of a text, in bytes.
type Span struct{ Start, End int }

// ReplaceHit is a translation the replacement would change.
type ReplaceHit struct {
	String
	Before string
	After  string
	Count  int    // occurrences replaced
	Old    []Span // where they are in Before
	New    []Span // where the replacements are in After
}

// replaceIn replaces the occurrences of o.Find in text.
//
// Ren'Py markup is left alone unless the search itself is about markup:
// replacing "name" must not turn [name] into something the game does not
// know. An occurrence that touches a tag or an interpolation is skipped when
// o.Find has none of the characters { [ %.
func replaceIn(text string, o ReplaceOptions) (after string, old, new []Span) {
	if o.Find == "" || o.Find == o.Replace {
		return text, nil, nil
	}
	hay, needle := []rune(text), []rune(o.Find)
	if !o.MatchCase {
		hay, needle = lowerRunes(text), lowerRunes(o.Find)
	}
	// rune position -> byte offset in text
	offsets := make([]int, 0, len(hay)+1)
	for i := range text {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(text))
	if len(offsets) != len(hay)+1 { // invalid UTF-8; leave such a text alone
		return text, nil, nil
	}

	var markup [][]int
	if !strings.ContainsAny(o.Find, "{[%") {
		markup = qa.Token.FindAllStringIndex(text, -1)
	}
	inMarkup := func(s Span) bool {
		for _, m := range markup {
			if s.Start < m[1] && m[0] < s.End {
				return true
			}
		}
		return false
	}

	var b strings.Builder
	last := 0
	for _, at := range findRunes(hay, needle, o.WholeWord) {
		s := Span{offsets[at], offsets[at+len(needle)]}
		if inMarkup(s) {
			continue
		}
		b.WriteString(text[last:s.Start])
		new = append(new, Span{b.Len(), b.Len() + len(o.Replace)})
		b.WriteString(o.Replace)
		old = append(old, s)
		last = s.End
	}
	if len(old) == 0 {
		return text, nil, nil
	}
	b.WriteString(text[last:])
	return b.String(), old, new
}

// FindReplace lists the translations into lang that o would change, in script
// order. Obsolete strings are left out, and so is a translation the
// replacement would leave empty.
func (d *DB) FindReplace(projectID int64, lang string, o ReplaceOptions) ([]ReplaceHit, error) {
	if o.Find == "" || !utf8.ValidString(o.Find) || !utf8.ValidString(o.Replace) {
		return nil, nil
	}
	f := Filter{Lang: lang, File: o.File}
	from, args := f.from(projectID)
	extra := ` AND t.text != ''`
	// SQL pre-filter drops non-matching translations before rune/offset work.
	if !strings.ContainsRune(o.Find, 0) {
		if o.MatchCase {
			extra += ` AND instr(t.text, ?) > 0`
			args = append(args, o.Find)
		} else if low := strings.ToLower(o.Find); low == string(lowerRunes(o.Find)) {
			extra += ` AND instr(ulower(t.text), ?) > 0`
			args = append(args, low)
		}
	}
	rows, err := d.stringRows(`SELECT `+stringCols+`, `+transCols+from+extra+` ORDER BY `+stringOrder, args...)
	if err != nil {
		return nil, err
	}
	var hits []ReplaceHit
	for _, r := range rows {
		after, old, new := replaceIn(r.Text, o)
		if len(old) == 0 || strings.TrimSpace(after) == "" {
			continue
		}
		hits = append(hits, ReplaceHit{String: r.String, Before: r.Text, After: after, Count: len(old), Old: old, New: new})
	}
	return hits, nil
}

// ApplyReplace carries the replacement out and reports how many translations
// and occurrences it changed. Each changed translation gets a version in its
// history (SourceReplace) and a fresh verdict from the checks; its status is
// kept — renaming a character does not un-approve three hundred lines.
func (d *DB) ApplyReplace(projectID int64, lang string, o ReplaceOptions, userID int64) (translations, occurrences int, err error) {
	hits, err := d.FindReplace(projectID, lang, o)
	if err != nil || len(hits) == 0 {
		return 0, 0, err
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	for _, h := range hits {
		// only if the text is still the one the replacement was computed for
		res, err := tx.Exec(`UPDATE translations SET text = ?, qa = ?, updated_by = ?, updated_at = datetime('now')
			WHERE string_id = ? AND language = ? AND text = ?`,
			h.After, verdict(h.Kind, h.SourceText, h.After), userID, h.ID, lang, h.Before)
		if err != nil {
			return 0, 0, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue
		}
		var status string
		var machine bool
		if err := tx.QueryRow(`SELECT status, machine FROM translations WHERE string_id = ? AND language = ?`, h.ID, lang).Scan(&status, &machine); err != nil {
			return 0, 0, err
		}
		if err := addVersion(tx, h.ID, lang, h.After, status, userID, SourceReplace, machine); err != nil {
			return 0, 0, err
		}
		translations++
		occurrences += h.Count
	}
	return translations, occurrences, tx.Commit()
}
