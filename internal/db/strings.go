package db

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"locale/internal/qa"
)

// ---------- strings & translations ----------

type String struct {
	ID         int64
	ProjectID  int64
	Kind       string
	RenpyID    string
	SourceText string
	Speaker    string
	SayFlags   string
	Pre        string
	SourceRef  string
	RefFile    string // source_ref without "game/" and the line number
	RefLine    int
	RefRank    int // 0 = game file, 1 = Ren'Py built-in file
	Seq        int
	// Obsolete: the game no longer has this string (see SyncSources). It is
	// kept with its translations, but left out of lists, progress and export.
	Obsolete bool
	// Num is the string's number within its project: what addresses use
	// (/Game/russian/37). Given once, on import, and never changed.
	Num int
}

// ShortRef is the source location without directories, e.g. "script.rpy:19".
func (s String) ShortRef() string {
	if i := strings.LastIndex(s.SourceRef, "/"); i >= 0 {
		return s.SourceRef[i+1:]
	}
	return s.SourceRef
}

type Translation struct {
	Text          string
	Status        string // untranslated | translated | approved
	UpdatedBy     int64
	UpdatedAt     string
	UpdatedByName string
	// QA is the stored verdict of the checks in package qa for this text:
	// 0 clean, 1 warnings, 2 errors. Kept up to date on every write.
	QA qa.Severity
	// Machine: the text was written by a model translating a file, and no
	// person has edited or approved it since.
	Machine bool
}

type StringRow struct {
	String
	Translation
}

const (
	stringCols = `s.id, s.project_id, s.kind, s.renpy_id, s.source_text, s.speaker, s.say_flags, s.say_pre,
		s.source_ref, s.ref_file, s.ref_line, s.ref_rank, s.seq, s.obsolete, s.num`
	// an empty text always reads as untranslated, whatever the stored status
	transCols = `COALESCE(t.text,''),
		CASE WHEN COALESCE(t.text,'') = '' THEN 'untranslated' ELSE t.status END,
		COALESCE(t.updated_by,0), COALESCE(t.updated_at,''), COALESCE(t.qa,0), COALESCE(t.machine,0)`

	// Script order: game files first, then Ren'Py's own interface strings;
	// within a file by line, so menu choices sit between the dialogue lines
	// around them. stringKey is the same tuple for keyset comparisons.
	stringOrder     = `s.ref_rank, s.ref_file, s.ref_line, s.id`
	stringOrderDesc = `s.ref_rank DESC, s.ref_file DESC, s.ref_line DESC, s.id DESC`
	stringKey       = `(s.ref_rank, s.ref_file, s.ref_line, s.id)`
)

func (s *String) scanDest() []any {
	return []any{&s.ID, &s.ProjectID, &s.Kind, &s.RenpyID, &s.SourceText, &s.Speaker, &s.SayFlags, &s.Pre,
		&s.SourceRef, &s.RefFile, &s.RefLine, &s.RefRank, &s.Seq, &s.Obsolete, &s.Num}
}

func (s *String) key() []any { return []any{s.RefRank, s.RefFile, s.RefLine, s.ID} }

// splitRef takes a location like "game/script.rpy:19" apart. Older Ren'Py
// versions write "script.rpy:19" for strings of the same file, so the game/
// prefix is dropped to keep both together. Ren'Py's built-in files
// (renpy/common/00library.rpy, _developer/…) get rank 1 and sort last.
func splitRef(ref string) (file string, line, rank int) {
	file = ref
	if i := strings.LastIndex(ref, ":"); i > 0 {
		if n, err := strconv.Atoi(ref[i+1:]); err == nil {
			file, line = ref[:i], n
		}
	}
	inGame := strings.HasPrefix(file, "game/")
	file = strings.TrimPrefix(file, "game/")
	// A path under game/ is the game's own file whatever it is called. Without
	// a directory (older Ren'Py), the engine's files are told by their names.
	if !inGame && (strings.HasPrefix(file, "renpy/common/") || strings.HasPrefix(file, "00") || strings.HasPrefix(file, "_")) {
		rank = 1
	}
	return file, line, rank
}

// StatusObsolete is the Filter.Status that lists strings the game no longer has.
const StatusObsolete = "obsolete"

// StatusDuplicates is the Filter.Status that lists live strings whose source
// text has more than one distinct translation in the current language.
const StatusDuplicates = "duplicates"

// Filter selects strings of a project for one language.
type Filter struct {
	Lang   string
	Status string // "" | untranslated | translated | approved | errors | warnings | machine | review | duplicates | obsolete
	Q      string
	File   string // "" = all files
}

// from returns the FROM/WHERE clause for a filter and its arguments.
func (f Filter) from(projectID int64) (string, []any) {
	lang := f.Lang
	if lang == "" {
		lang = "\x00" // matches nothing -> everything untranslated
	}
	q := ` FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?`
	args := []any{lang}
	if f.Status == StatusDuplicates {
		q += ` JOIN (SELECT s2.source_text FROM strings s2 LEFT JOIN translations t2 ON t2.string_id = s2.id AND t2.language = ? WHERE s2.project_id = ? AND s2.obsolete = 0 AND s2.source_text != '' AND NOT EXISTS (SELECT 1 FROM ignored_duplicates ig WHERE ig.project_id = s2.project_id AND ig.source_text = s2.source_text) GROUP BY s2.source_text HAVING COUNT(DISTINCT COALESCE(t2.text, '')) > 1) AS dup ON s.source_text = dup.source_text`
		args = append(args, lang, projectID)
	}
	q += ` WHERE s.project_id = ?`
	args = append(args, projectID)
	// obsolete strings are a list of their own; every other one leaves them out
	if f.Status == StatusObsolete {
		q += ` AND s.obsolete = 1`
	} else {
		q += ` AND s.obsolete = 0`
	}
	switch f.Status {
	case "untranslated":
		q += ` AND COALESCE(t.text,'') = ''`
	case "translated":
		q += ` AND t.text != '' AND t.status != 'approved'`
	case "approved":
		q += ` AND t.text != '' AND t.status = 'approved'`
	case StatusErrors:
		q += ` AND t.text != '' AND t.qa = 2`
	case StatusWarnings:
		q += ` AND t.text != '' AND t.qa = 1 AND t.status != 'approved'` // see IssueCounts
	case StatusMachine:
		q += ` AND t.text != '' AND t.machine = 1`
	case StatusReview:
		q += ` AND EXISTS (SELECT 1 FROM review_findings rf WHERE rf.string_id = s.id AND rf.project_id = ? AND rf.language = ? AND rf.state IN ('open','suggested','outdated'))`
		args = append(args, projectID, lang)
	}
	if f.Q != "" {
		q += ` AND (instr(ulower(s.source_text), ?) > 0 OR instr(ulower(COALESCE(t.text,'')), ?) > 0 OR s.renpy_id = ?)`
		needle := strings.ToLower(f.Q)
		args = append(args, needle, needle, f.Q)
	}
	if f.File != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, f.File)
	}
	return q, args
}

func (d *DB) stringRows(query string, args ...any) ([]StringRow, error) {
	rows, err := d.read.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StringRow
	for rows.Next() {
		var r StringRow
		dest := append(r.String.scanDest(), &r.Text, &r.Status, &r.UpdatedBy, &r.UpdatedAt, &r.QA, &r.Machine)
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListStrings returns one page of the strings matching f, in script order,
// and the total number of matches.
func (d *DB) ListStrings(projectID int64, f Filter, page, perPage int) ([]StringRow, int, error) {
	from, args := f.from(projectID)
	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*)`+from, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := d.stringRows(`SELECT `+stringCols+`, `+transCols+from+` ORDER BY `+stringOrder+` LIMIT ? OFFSET ?`,
		append(args, perPage, (page-1)*perPage)...)
	return rows, total, err
}

// Nav describes where a string sits within a filtered list.
type Nav struct {
	Prev  int  // number of the matching string before this one, 0 if none
	Next  int  // number of the one after, 0 if none
	Pos   int  // number of matching strings before this one
	Total int  // number of matching strings
	In    bool // the string itself matches the filter
}

// Navigate locates s within the strings matching f. The string does not have
// to match the filter itself (it may just have been translated while the
// "untranslated" filter is on): prev/next are then its nearest matches.
func (d *DB) Navigate(s *String, f Filter) (Nav, error) {
	var n Nav
	from, args := f.from(s.ProjectID)

	err := d.read.QueryRow(`SELECT COUNT(*),
		COALESCE(SUM(`+stringKey+` < (?,?,?,?)),0),
		COALESCE(SUM(s.id = ?),0)`+from, append(append(s.key(), s.ID), args...)...).Scan(&n.Total, &n.Pos, &n.In)
	if err != nil {
		return n, err
	}
	err = d.read.QueryRow(`SELECT s.num`+from+` AND `+stringKey+` < (?,?,?,?)
		ORDER BY `+stringOrderDesc+` LIMIT 1`, append(args, s.key()...)...).Scan(&n.Prev)
	if err != nil && err != sql.ErrNoRows {
		return n, err
	}
	n.Next, err = d.NextMatch(s, f)
	return n, err
}

// NextMatch returns the number of the first string after s that matches f, or 0.
func (d *DB) NextMatch(s *String, f Filter) (int, error) {
	from, args := f.from(s.ProjectID)
	var num int
	err := d.read.QueryRow(`SELECT s.num`+from+` AND `+stringKey+` > (?,?,?,?)
		ORDER BY `+stringOrder+` LIMIT 1`, append(args, s.key()...)...).Scan(&num)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}

// FirstMatch returns the number of the first string matching f, or 0.
func (d *DB) FirstMatch(projectID int64, f Filter) (int, error) {
	from, args := f.from(projectID)
	var num int
	err := d.read.QueryRow(`SELECT s.num`+from+` ORDER BY `+stringOrder+` LIMIT 1`, args...).Scan(&num)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return num, err
}

// Context returns up to n strings before and after s in the same file, with
// their translations in lang.
func (d *DB) Context(s *String, lang string, n int) (before, after []StringRow, err error) {
	const q = `SELECT ` + stringCols + `, ` + transCols + `
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.ref_file = ? AND (s.ref_line, s.id) `
	before, err = d.stringRows(q+`< (?,?) ORDER BY s.ref_line DESC, s.id DESC LIMIT ?`,
		lang, s.ProjectID, s.RefFile, s.RefLine, s.ID, n)
	if err != nil {
		return nil, nil, err
	}
	for i, j := 0, len(before)-1; i < j; i, j = i+1, j-1 {
		before[i], before[j] = before[j], before[i]
	}
	after, err = d.stringRows(q+`> (?,?) ORDER BY s.ref_line, s.id LIMIT ?`,
		lang, s.ProjectID, s.RefFile, s.RefLine, s.ID, n)
	return before, after, err
}

func (d *DB) StringByID(id int64) (*String, error) {
	var s String
	err := d.QueryRow(`SELECT `+stringCols+` FROM strings s WHERE s.id = ?`, id).Scan(s.scanDest()...)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func translationFor(q *sql.DB, stringID int64, lang string) (*Translation, error) {
	var t Translation
	err := q.QueryRow(`SELECT t.text, t.status, COALESCE(t.updated_by,0), COALESCE(t.updated_at,''), COALESCE(u.username,''), t.machine
		FROM translations t LEFT JOIN users u ON u.id = t.updated_by
		WHERE t.string_id = ? AND t.language = ?`, stringID, lang).
		Scan(&t.Text, &t.Status, &t.UpdatedBy, &t.UpdatedAt, &t.UpdatedByName, &t.Machine)
	if err == sql.ErrNoRows {
		return &Translation{Status: "untranslated"}, nil
	}
	if err != nil {
		return nil, err
	}
	if t.Text == "" {
		t.Status = "untranslated"
	}
	return &t, nil
}

func (d *DB) TranslationFor(stringID int64, lang string) (*Translation, error) {
	return translationFor(d.DB, stringID, lang)
}

// TranslationForRead loads a translation through the read pool for display.
func (d *DB) TranslationForRead(stringID int64, lang string) (*Translation, error) {
	return translationFor(d.read, stringID, lang)
}

// DuplicateCount returns how many live strings in project (or in one source
// file when file != "") share their source_text with other live strings whose
// translation into lang differs, excluding ignored duplicates, matching
// Filter{Lang: lang, Status: StatusDuplicates, File: file}.
func (d *DB) DuplicateCount(projectID int64, lang, file string) (int, error) {
	if lang == "" {
		lang = "\x00"
	}
	q := `SELECT COUNT(*) FROM strings s
		JOIN (SELECT s2.source_text FROM strings s2
			LEFT JOIN translations t2 ON t2.string_id = s2.id AND t2.language = ?
			WHERE s2.project_id = ? AND s2.obsolete = 0 AND s2.source_text != ''
			  AND NOT EXISTS (SELECT 1 FROM ignored_duplicates ig WHERE ig.project_id = s2.project_id AND ig.source_text = s2.source_text)
			GROUP BY s2.source_text
			HAVING COUNT(DISTINCT COALESCE(t2.text, '')) > 1) AS dup
		  ON s.source_text = dup.source_text
		WHERE s.project_id = ? AND s.obsolete = 0`
	args := []any{lang, projectID, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// DuplicateGroupCount returns how many distinct source texts in project have
// divergent translations into lang (excluding ignored duplicates), optionally
// narrowed to groups that appear in file.
func (d *DB) DuplicateGroupCount(projectID int64, lang, file string) (int, error) {
	if lang == "" {
		lang = "\x00"
	}
	q := `SELECT COUNT(*) FROM (
		SELECT 1 FROM strings s
		LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text != ''
		  AND NOT EXISTS (SELECT 1 FROM ignored_duplicates ig WHERE ig.project_id = s.project_id AND ig.source_text = s.source_text)
		GROUP BY s.source_text
		HAVING COUNT(DISTINCT COALESCE(t.text, '')) > 1`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND MAX(CASE WHEN s.ref_file = ? THEN 1 ELSE 0 END) = 1`
		args = append(args, file)
	}
	q += `)`
	var n int
	err := d.read.QueryRow(q, args...).Scan(&n)
	return n, err
}

// DuplicateVariant is one distinct translation of a repeated source text.
type DuplicateVariant struct {
	Text      string
	StringIDs []int64  // IDs of live strings with this translation
	Nums      []int    // project string numbers matching StringIDs, for editor URLs
	Refs      []string // RefFile:RefLine (or "№ N" if no source location)
}

// DuplicateGroup is a source text that has more than one distinct translation
// in a language, with its occurrences grouped by translation text.
type DuplicateGroup struct {
	SourceText string
	Variants   []DuplicateVariant
}

// ListDuplicateGroups returns every divergent duplicate group in project for
// lang, excluding ignored duplicates, ordered by first appearance in script order.
func (d *DB) ListDuplicateGroups(projectID int64, lang string) ([]DuplicateGroup, error) {
	groups, _, err := d.ListDuplicateGroupsPage(projectID, Filter{Lang: lang}, 1, 0)
	return groups, err
}

// ListDuplicateGroupsPage returns one page of divergent duplicate groups
// matching f (Lang, File, Q), excluding ignored duplicates, in script order,
// along with the total number of matching groups. perPage <= 0 returns all.
func (d *DB) ListDuplicateGroupsPage(projectID int64, f Filter, page, perPage int) ([]DuplicateGroup, int, error) {
	lang := f.Lang
	if lang == "" {
		lang = "\x00"
	}
	base := ` FROM strings s
		LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text != ''
		  AND NOT EXISTS (SELECT 1 FROM ignored_duplicates ig WHERE ig.project_id = s.project_id AND ig.source_text = s.source_text)
		GROUP BY s.source_text
		HAVING COUNT(DISTINCT COALESCE(t.text, '')) > 1`
	args := []any{lang, projectID}
	if f.File != "" {
		base += ` AND MAX(CASE WHEN s.ref_file = ? THEN 1 ELSE 0 END) = 1`
		args = append(args, f.File)
	}
	if f.Q != "" {
		needle := strings.ToLower(f.Q)
		base += ` AND (instr(ulower(s.source_text), ?) > 0 OR MAX(CASE WHEN instr(ulower(COALESCE(t.text, '')), ?) > 0 THEN 1 ELSE 0 END) = 1 OR MAX(CASE WHEN s.renpy_id = ? THEN 1 ELSE 0 END) = 1)`
		args = append(args, needle, needle, f.Q)
	}

	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*) FROM (SELECT 1`+base+`)`, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if total == 0 {
		return nil, 0, nil
	}

	q := `SELECT s.source_text` + base + ` ORDER BY MIN(s.ref_rank), MIN(s.ref_file), MIN(s.ref_line), MIN(s.id)`
	pageArgs := append([]any(nil), args...)
	if perPage > 0 {
		if page < 1 {
			page = 1
		}
		q += ` LIMIT ? OFFSET ?`
		pageArgs = append(pageArgs, perPage, (page-1)*perPage)
	}
	srows, err := d.read.Query(q, pageArgs...)
	if err != nil {
		return nil, 0, err
	}
	var sources []string
	for srows.Next() {
		var src string
		if err := srows.Scan(&src); err != nil {
			srows.Close()
			return nil, 0, err
		}
		sources = append(sources, src)
	}
	srows.Close()
	if err := srows.Err(); err != nil {
		return nil, 0, err
	}
	if len(sources) == 0 {
		return nil, total, nil
	}

	groups := make([]DuplicateGroup, len(sources))
	bySource := make(map[string]int, len(sources))
	varIdx := make([]map[string]int, len(sources))
	for i, src := range sources {
		groups[i].SourceText = src
		bySource[src] = i
		varIdx[i] = map[string]int{}
	}

	// Load occurrences in bounded chunks so large projects never hit SQLite's parameter limit.
	const chunk = 500
	for start := 0; start < len(sources); start += chunk {
		end := min(start+chunk, len(sources))
		batch := sources[start:end]
		in := `(?` + strings.Repeat(",?", len(batch)-1) + `)`
		bargs := make([]any, 0, 2+len(batch))
		bargs = append(bargs, lang, projectID)
		for _, src := range batch {
			bargs = append(bargs, src)
		}
		rows, err := d.read.Query(`SELECT s.id, s.num, s.source_text, s.ref_file, s.ref_line, COALESCE(t.text, '')
			FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
			WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text IN `+in+`
			ORDER BY `+stringOrder, bargs...)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var id int64
			var num, refLine int
			var src, refFile, text string
			if err := rows.Scan(&id, &num, &src, &refFile, &refLine, &text); err != nil {
				rows.Close()
				return nil, 0, err
			}
			gi, ok := bySource[src]
			if !ok {
				continue
			}
			ref := fmt.Sprintf("№ %d", num)
			if refFile != "" {
				if refLine > 0 {
					ref = fmt.Sprintf("%s:%d", refFile, refLine)
				} else {
					ref = refFile
				}
			}
			vi, exists := varIdx[gi][text]
			if !exists {
				vi = len(groups[gi].Variants)
				varIdx[gi][text] = vi
				groups[gi].Variants = append(groups[gi].Variants, DuplicateVariant{Text: text})
			}
			v := &groups[gi].Variants[vi]
			v.StringIDs = append(v.StringIDs, id)
			v.Nums = append(v.Nums, num)
			v.Refs = append(v.Refs, ref)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, 0, err
		}
	}

	// Non-empty translations first, then more frequent variants first (stable on script order).
	for i := range groups {
		vs := groups[i].Variants
		sort.SliceStable(vs, func(a, b int) bool {
			aEmpty, bEmpty := vs[a].Text == "", vs[b].Text == ""
			if aEmpty != bEmpty {
				return !aEmpty
			}
			return len(vs[a].StringIDs) > len(vs[b].StringIDs)
		})
	}
	return groups, total, nil
}

// MergeDuplicates updates every live string in project with sourceText whose
// translation into lang differs from winningText to winningText, recording a
// fresh QA verdict and history entry (SourceEdit) in one write transaction.
// Strings that already match winningText are left untouched. Returns the number
// of updated strings.
func (d *DB) MergeDuplicates(projectID int64, lang, sourceText, winningText string, userID int64) (int, error) {
	if sourceText == "" {
		return 0, nil
	}
	status := "translated"
	if winningText == "" {
		status = "untranslated"
	}
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	type target struct {
		id   int64
		kind string
	}
	rows, err := tx.Query(`SELECT s.id, s.kind
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text = ?
		  AND COALESCE(t.text, '') != ?`,
		lang, projectID, sourceText, winningText)
	if err != nil {
		return 0, err
	}
	var targets []target
	for rows.Next() {
		var t target
		if err := rows.Scan(&t.id, &t.kind); err != nil {
			rows.Close()
			return 0, err
		}
		targets = append(targets, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(targets) == 0 {
		return 0, nil
	}
	var user any
	if userID > 0 {
		user = userID
	}
	for _, t := range targets {
		if _, err := tx.Exec(`INSERT INTO translations(string_id, language, text, status, qa, updated_by, updated_at)
			VALUES(?,?,?,?,?,?,datetime('now'))
			ON CONFLICT(string_id, language) DO UPDATE SET
				text = excluded.text, status = excluded.status, qa = excluded.qa, machine = 0,
				updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
			t.id, lang, winningText, status, verdict(t.kind, sourceText, winningText), user); err != nil {
			return 0, err
		}
		if err := addHistory(tx, t.id, lang, winningText, status, userID, SourceEdit); err != nil {
			return 0, err
		}
	}
	return len(targets), tx.Commit()
}

// IgnoreDuplicate marks sourceText in project as an intentional duplicate so
// it no longer appears in the Duplicates tab or editor duplicate warnings.
func (d *DB) IgnoreDuplicate(projectID int64, sourceText string) error {
	if sourceText == "" {
		return nil
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO ignored_duplicates(project_id, source_text) VALUES(?, ?)`,
		projectID, sourceText); err != nil {
		return err
	}
	return tx.Commit()
}

// DuplicateOccurrences returns the other non-obsolete strings in project with
// the exact same sourceText whose translation into lang differs from
// currentText, excluding excludeStringID and ignored duplicates, in script order.
func (d *DB) DuplicateOccurrences(projectID int64, lang, sourceText string, excludeStringID int64, currentText string) ([]StringRow, error) {
	if sourceText == "" {
		return nil, nil
	}
	if lang == "" {
		lang = "\x00"
	}
	return d.stringRows(`SELECT `+stringCols+`, `+transCols+`
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 AND s.source_text = ? AND s.id != ?
		  AND COALESCE(t.text, '') != ?
		  AND NOT EXISTS (SELECT 1 FROM ignored_duplicates ig WHERE ig.project_id = s.project_id AND ig.source_text = s.source_text)
		ORDER BY `+stringOrder,
		lang, projectID, sourceText, excludeStringID, currentText)
}

// Suggestion is an existing translation of the same source text.
type Suggestion struct {
	Text        string
	Count       int    // how many strings use this translation
	SameProject bool   // at least one of them is in the current project
	Project     string // project of the first occurrence, and where to find it there:
	ProjectID   int64
	Slug        string
	Num         int
	StringID    int64
}

// FindSuggestions returns distinct translations into lang of other live
// strings with exactly the same source text, from this project (repeated
// lines) and from other projects the user may access (every project for an
// admin, only projects they are a member of for everyone else). Translations
// used in this project come first.
func (d *DB) FindSuggestions(s *String, lang string, limit int, userID int64, isAdmin bool) ([]Suggestion, error) {
	if lang == "" || s.SourceText == "" {
		return nil, nil
	}
	q := `SELECT t.text, s.id, s.project_id, p.name, p.slug, s.num
		FROM strings s
		JOIN projects p ON p.id = s.project_id
		JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.source_text = ? AND s.id != ? AND s.obsolete = 0 AND t.text != ''`
	args := []any{lang, s.SourceText, s.ID}
	if !isAdmin {
		q += ` AND (s.project_id = ? OR EXISTS (SELECT 1 FROM project_members pm WHERE pm.project_id = s.project_id AND pm.user_id = ?))`
		args = append(args, s.ProjectID, userID)
	}
	q += ` ORDER BY s.project_id != ?, s.id LIMIT 200`
	args = append(args, s.ProjectID)
	rows, err := d.read.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Suggestion
	byText := map[string]*Suggestion{}
	for rows.Next() {
		var sg Suggestion
		if err := rows.Scan(&sg.Text, &sg.StringID, &sg.ProjectID, &sg.Project, &sg.Slug, &sg.Num); err != nil {
			return nil, err
		}
		same := sg.ProjectID == s.ProjectID
		if prev, ok := byText[sg.Text]; ok {
			prev.Count++
			prev.SameProject = prev.SameProject || same
			continue
		}
		sg.Count, sg.SameProject = 1, same
		byText[sg.Text] = &sg
		out = append(out, &sg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SameProject != out[j].SameProject {
			return out[i].SameProject
		}
		return out[i].Count > out[j].Count
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]Suggestion, len(out))
	for i, sg := range out {
		res[i] = *sg
	}
	return res, nil
}

// MachineVariant is one translation offered by a language model.
type MachineVariant struct {
	Text string `json:"text"`
	Note string `json:"note"`
}

// MachineSuggestions is the last answer a model gave for a string. It is kept
// so the same line is not paid for twice; asking again replaces it.
type MachineSuggestions struct {
	Variants  []MachineVariant
	Model     string
	CreatedAt string
}

func (d *DB) SaveMachineSuggestions(stringID int64, lang string, variants []MachineVariant, model string, userID int64) error {
	raw, err := json.Marshal(variants)
	if err != nil {
		return err
	}
	_, err = d.Exec(`INSERT INTO machine_suggestions(string_id, language, variants, model, created_by, created_at)
		VALUES(?,?,?,?,?,datetime('now'))
		ON CONFLICT(string_id, language) DO UPDATE SET
			variants = excluded.variants, model = excluded.model,
			created_by = excluded.created_by, created_at = excluded.created_at`,
		stringID, lang, string(raw), model, userID)
	return err
}

// MachineSuggestionsFor returns the stored answer for a string, or nil.
func (d *DB) MachineSuggestionsFor(stringID int64, lang string) (*MachineSuggestions, error) {
	var m MachineSuggestions
	var raw string
	err := d.read.QueryRow(`SELECT variants, model, created_at FROM machine_suggestions WHERE string_id = ? AND language = ?`,
		stringID, lang).Scan(&raw, &m.Model, &m.CreatedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(raw), &m.Variants); err != nil {
		return nil, err
	}
	return &m, nil
}

// ExportRow is a string with its translation, for export.
type ExportRow struct {
	String
	Text string      // "" if the string is not translated
	QA   qa.Severity // the verdict of the checks on Text, as Translation.QA
}

// AllStringsForExport returns the strings of a project that are in the game,
// each with its translation into lang, in script order.
func (d *DB) AllStringsForExport(projectID int64, lang string) ([]ExportRow, error) {
	rows, err := d.read.Query(`SELECT `+stringCols+`, COALESCE(t.text,''), COALESCE(t.qa,0)
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 ORDER BY `+stringOrder, lang, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportRow
	for rows.Next() {
		var r ExportRow
		if err := rows.Scan(append(r.String.scanDest(), &r.Text, &r.QA)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
