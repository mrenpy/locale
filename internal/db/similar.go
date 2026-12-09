package db

import (
	"sort"
	"strings"
	"unicode"
)

// Similar is an obsolete string that reads like another one — most likely
// the wording a line had before it was edited in the game — together with
// the translation the team made for it.
type Similar struct {
	StringRow
	Score int // likeness of the source texts, percent
}

// SimilarObsolete finds obsolete strings of the same project whose source is
// close to that of s and which have a translation into lang. When a line is
// reworded in the game it comes back as a new, untranslated string; this is
// how the old translation finds its way to it.
//
// Strings with exactly the same source are left to FindSuggestions.
func (d *DB) SimilarObsolete(s *String, lang string, minScore, limit int) ([]Similar, error) {
	n := len([]rune(s.SourceText))
	if lang == "" || n < 4 {
		return nil, nil // too short to tell a rewording from another line
	}
	// a rewording does not double or halve a line; this keeps the candidates few
	rows, err := d.stringRows(`SELECT `+stringCols+`, `+transCols+`
		FROM strings s JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 1 AND s.kind = ? AND t.text != ''
		  AND s.source_text != ? AND length(s.source_text) BETWEEN ? AND ?
		ORDER BY s.id DESC LIMIT 3000`, lang, s.ProjectID, s.Kind, s.SourceText, n/2, n*2)
	if err != nil {
		return nil, err
	}
	src := []rune(normalize(s.SourceText))
	var prev, cur []int
	var out []Similar
	for _, r := range rows {
		if score := likenessRunes(src, []rune(normalize(r.SourceText)), &prev, &cur); score >= minScore {
			out = append(out, Similar{r, score})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Likeness says how alike two texts are, from 0 to 100: the share of
// characters that survive turning one into the other. Case, punctuation
// spacing and runs of spaces do not count as differences.
func Likeness(a, b string) int {
	var prev, cur []int
	return likenessRunes([]rune(normalize(a)), []rune(normalize(b)), &prev, &cur)
}

func likenessRunes(x, y []rune, prev, cur *[]int) int {
	longest := max(len(x), len(y))
	if longest == 0 {
		return 100
	}
	return (longest - editDistanceBuf(x, y, prev, cur)) * 100 / longest
}

func normalize(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), unicode.IsSpace), " ")
}

// editDistanceBuf is the Levenshtein distance kept in two reusable row buffers.
func editDistanceBuf(a, b []rune, prevBuf, curBuf *[]int) int {
	if len(a) < len(b) {
		a, b = b, a
	}
	need := len(b) + 1
	if cap(*prevBuf) < need {
		*prevBuf = make([]int, need)
		*curBuf = make([]int, need)
	}
	prev, cur := (*prevBuf)[:need], (*curBuf)[:need]
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}
