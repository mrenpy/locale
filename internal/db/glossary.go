package db

import (
	"sort"
	"strings"
	"unicode"
)

// Term is one entry of a project's glossary for a language: how a name or a
// recurring term of the original is to be translated, everywhere.
type Term struct {
	Term        string // as it stands in the source text
	Translation string
	Note        string // "не склоняется", "мужской род", …
}

// Glossary returns the terms of a project for a language, in alphabetical
// order regardless of case.
func (d *DB) Glossary(projectID int64, lang string) ([]Term, error) {
	rows, err := d.read.Query(`SELECT term, translation, note FROM glossary
		WHERE project_id = ? AND language = ? ORDER BY ulower(term), term`, projectID, lang)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Term
	for rows.Next() {
		var t Term
		if err := rows.Scan(&t.Term, &t.Translation, &t.Note); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SaveGlossary replaces the glossary of a project for a language with terms.
// Entries without a term are dropped; of two entries for the same term the
// later one wins.
func (d *DB) SaveGlossary(projectID int64, lang string, terms []Term) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM glossary WHERE project_id = ? AND language = ?`, projectID, lang); err != nil {
		return err
	}
	for _, t := range terms {
		if t.Term == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO glossary(project_id, language, term, translation, note) VALUES(?,?,?,?,?)
			ON CONFLICT(project_id, language, term) DO UPDATE SET translation = excluded.translation, note = excluded.note`,
			projectID, lang, t.Term, t.Translation, t.Note); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MatchTerms returns the glossary terms that occur in text as whole words,
// whatever their case, in the order they appear. Where terms overlap ("Student
// Council" and "Council") the longer one is taken.
func MatchTerms(terms []Term, text string) []Term {
	if len(terms) == 0 || text == "" {
		return nil
	}
	hay := lowerRunes(text)
	byLength := append([]Term(nil), terms...)
	sort.SliceStable(byLength, func(i, j int) bool { return len(byLength[i].Term) > len(byLength[j].Term) })

	type hit struct {
		at   int
		term Term
	}
	var hits []hit
	taken := make([]bool, len(hay))
	for _, t := range byLength {
		needle := lowerRunes(strings.TrimSpace(t.Term))
		if len(needle) == 0 {
			continue
		}
		for _, at := range findRunes(hay, needle, true) {
			if taken[at] {
				continue // inside a longer term already matched
			}
			for i := at; i < at+len(needle); i++ {
				taken[i] = true
			}
			hits = append(hits, hit{at, t})
			break // once per term is enough
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].at < hits[j].at })
	out := make([]Term, len(hits))
	for i, h := range hits {
		out[i] = h.term
	}
	return out
}

// lowerRunes lowers a text rune by rune, so that positions in the result are
// positions in the original (strings.ToLower may change the length).
func lowerRunes(s string) []rune {
	r := []rune(s)
	for i, c := range r {
		r[i] = unicode.ToLower(c)
	}
	return r
}

// findRunes returns the positions of needle in hay. With wholeWord, a match
// must not touch a letter, digit or underscore on either side.
func findRunes(hay, needle []rune, wholeWord bool) []int {
	var out []int
	for i := 0; i+len(needle) <= len(hay); i++ {
		match := true
		for j := range needle {
			if hay[i+j] != needle[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if wholeWord && (i > 0 && wordRune(hay[i-1]) || i+len(needle) < len(hay) && wordRune(hay[i+len(needle)])) {
			continue
		}
		out = append(out, i)
		i += len(needle) - 1 // matches do not overlap
	}
	return out
}

func wordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' }
