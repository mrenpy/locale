package db

import (
	"sort"
	"strings"
)

// ---------- projects & membership ----------

type Project struct {
	ID         int64
	Name       string
	Slug       string // the project's name in addresses; see slug.go
	CreatedAt  string
	Member     bool
	MemberRole string
	Notes      string // context for translators; only loaded by ProjectByID and ProjectBySlug
}

// CreateProject creates a project and gives it the slug it will keep.
func (d *DB) CreateProject(name string) (int64, error) {
	tx, err := d.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	slug, err := freeSlug(tx, Slugify(name))
	if err != nil {
		return 0, err
	}
	res, err := tx.Exec(`INSERT INTO projects(name, slug) VALUES(?, ?)`, name, slug)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (d *DB) ProjectByID(id int64) (*Project, error) {
	var p Project
	err := d.QueryRow(`SELECT id, name, slug, created_at, notes FROM projects WHERE id = ?`, id).
		Scan(&p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Notes)
	return &p, err
}

func (d *DB) SetProjectNotes(id int64, notes string) error {
	_, err := d.Exec(`UPDATE projects SET notes = ? WHERE id = ?`, notes, id)
	return err
}

// ---------- characters ----------

// Character says who stands behind a speaker code such as `m` or `e`.
type Character struct {
	Code        string // the Ren'Py character variable, as written before the text
	Name        string // who that is, in the translators' words
	Note        string // anything that helps: gender, role, «ты»/«вы»…
	SpeechStyle string // how the character talks: register, tone, verbal quirks
}

// SpeakerCode returns the character of a say statement: the first word of
// its who part ("m" for `m happy`). A speaker written as a string literal
// (`"Narrator"`) already is a name and has no code.
func SpeakerCode(speaker string) string {
	if speaker == "" || speaker[0] == '"' || speaker[0] == '\'' {
		return ""
	}
	code, _, _ := strings.Cut(speaker, " ")
	return code
}

// Characters returns what is known about the project's characters by code.
func (d *DB) Characters(projectID int64) (map[string]Character, error) {
	rows, err := d.read.Query(`SELECT code, name, note, speech_style FROM characters WHERE project_id = ?`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Character{}
	for rows.Next() {
		var c Character
		if err := rows.Scan(&c.Code, &c.Name, &c.Note, &c.SpeechStyle); err != nil {
			return nil, err
		}
		out[c.Code] = c
	}
	return out, rows.Err()
}

// SaveCharacters stores names, notes and speech styles; an entry with none is removed.
func (d *DB) SaveCharacters(projectID int64, chars []Character) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range chars {
		if c.Code == "" {
			continue
		}
		if c.Name == "" && c.Note == "" && c.SpeechStyle == "" {
			_, err = tx.Exec(`DELETE FROM characters WHERE project_id = ? AND code = ?`, projectID, c.Code)
		} else {
			_, err = tx.Exec(`INSERT INTO characters(project_id, code, name, note, speech_style) VALUES(?,?,?,?,?)
				ON CONFLICT(project_id, code) DO UPDATE SET name = excluded.name, note = excluded.note, speech_style = excluded.speech_style`,
				projectID, c.Code, c.Name, c.Note, c.SpeechStyle)
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Speaker is a character as found in the project's dialogue.
type Speaker struct {
	Character
	Lines  int    // how many lines they say
	Sample string // one of their lines
}

// Speakers lists every speaker code used in the project's dialogue, busiest
// first, with the names and notes entered so far. Characters that were
// described but no longer speak are kept at the end.
func (d *DB) Speakers(projectID int64) ([]Speaker, error) {
	chars, err := d.Characters(projectID)
	if err != nil {
		return nil, err
	}
	// with MIN(id), SQLite takes source_text from that same (first) row
	rows, err := d.read.Query(`SELECT speaker, COUNT(*), MIN(id), source_text FROM strings
		WHERE project_id = ? AND kind = 'dialog' AND speaker != '' AND obsolete = 0 GROUP BY speaker ORDER BY MIN(id)`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Speaker
	byCode := map[string]*Speaker{}
	for rows.Next() {
		var speaker, sample string
		var n int
		var first int64
		if err := rows.Scan(&speaker, &n, &first, &sample); err != nil {
			return nil, err
		}
		code := SpeakerCode(speaker)
		if code == "" {
			continue
		}
		sp, ok := byCode[code]
		if !ok {
			sp = &Speaker{Character: Character{Code: code}, Sample: sample}
			if c, known := chars[code]; known {
				sp.Character = c
			}
			byCode[code] = sp
			out = append(out, sp)
		}
		sp.Lines += n
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Lines > out[j].Lines })
	var gone []string
	for code := range chars {
		if byCode[code] == nil {
			gone = append(gone, code)
		}
	}
	sort.Strings(gone)
	res := make([]Speaker, 0, len(out)+len(gone))
	for _, sp := range out {
		res = append(res, *sp)
	}
	for _, code := range gone {
		res = append(res, Speaker{Character: chars[code]})
	}
	return res, nil
}

func (d *DB) ListProjects(userID int64, isAdmin bool) ([]Project, error) {
	if isAdmin {
		return d.projects(`SELECT p.id, p.name, p.slug, p.created_at,
			m.user_id IS NOT NULL, COALESCE(m.role,'')
			FROM projects p LEFT JOIN project_members m ON m.project_id = p.id AND m.user_id = ?
			ORDER BY p.id`, userID)
	}
	return d.projects(`SELECT p.id, p.name, p.slug, p.created_at, 1, m.role
		FROM projects p JOIN project_members m ON m.project_id = p.id
		WHERE m.user_id = ? ORDER BY p.id`, userID)
}

func (d *DB) projects(query string, args ...any) ([]Project, error) {
	rows, err := d.read.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Project
	for rows.Next() {
		var p Project
		if err := rows.Scan(&p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Member, &p.MemberRole); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- languages ----------

func (d *DB) EnsureLanguage(projectID int64, code, name string) error {
	_, err := d.Exec(`INSERT OR IGNORE INTO languages(project_id, code, name) VALUES(?,?,?)`, projectID, code, name)
	return err
}

func (d *DB) ListLanguages(projectID int64) ([]string, error) {
	rows, err := d.read.Query(`SELECT code FROM languages WHERE project_id = ? ORDER BY code`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- progress ----------

// Progress counts strings by translation state. Translated excludes approved.
type Progress struct {
	Total      int
	Translated int
	Approved   int
}

func (p Progress) Done() int      { return p.Translated + p.Approved }
func (p Progress) Remaining() int { return p.Total - p.Done() }

// DoneShare and ApprovedShare are the two measures of a language, in whole
// percents of all its strings: how many have a translation — approved ones
// among them — and how many are approved. One does not take from the other:
// a language can be 100% translated and 10% approved.
func (p Progress) DoneShare() int     { return pct(p.Done(), p.Total) }
func (p Progress) ApprovedShare() int { return pct(p.Approved, p.Total) }

// Ready is how far the work is as one figure: the mean of the two shares, so
// translating everything is half of the way and approving it the other half.
// Like the shares it is rounded down, and reaches 100 only when every string
// is approved.
func (p Progress) Ready() int { return pct(p.Done()+p.Approved, 2*p.Total) }

// RemainingShare is the percent of strings without a translation: what
// DoneShare lacks to 100. A page writes a share of a few strings out of
// hundreds as "<1%" instead of 0, and then what is left is 99, not everything.
func (p Progress) RemainingShare() int {
	if p.Total <= 0 {
		return 0
	}
	if p.Done() > 0 && p.DoneShare() == 0 {
		return 99
	}
	return 100 - p.DoneShare()
}

// ApprovedPct and TranslatedPct are the widths of the two parts of a bar:
// what is approved, and after it what is translated and not approved yet.
// Together they are as long as what DoneShare counts.
func (p Progress) ApprovedPct() float64   { return width(p.Approved, p.Total) }
func (p Progress) TranslatedPct() float64 { return width(p.Translated, p.Total) }

func pct(n, total int) int {
	if total <= 0 {
		return 0
	}
	return n * 100 / total
}

func width(n, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(n) * 100 / float64(total)
}

// FileProgress is the progress of one source file.
type FileProgress struct {
	File   string
	Engine bool // a Ren'Py built-in file (renpy/common), not part of the game script
	Progress
}

// Short returns the file name without its directory.
func (f FileProgress) Short() string {
	if i := strings.LastIndex(f.File, "/"); i >= 0 {
		return f.File[i+1:]
	}
	return f.File
}

// FileStats returns per-file progress for a language plus the project total.
func (d *DB) FileStats(projectID int64, lang string) ([]FileProgress, Progress, error) {
	var total Progress
	rows, err := d.read.Query(`SELECT s.ref_file, s.ref_rank, COUNT(*),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0 GROUP BY s.ref_rank, s.ref_file ORDER BY s.ref_rank, s.ref_file`, lang, projectID)
	if err != nil {
		return nil, total, err
	}
	defer rows.Close()
	var out []FileProgress
	for rows.Next() {
		var f FileProgress
		if err := rows.Scan(&f.File, &f.Engine, &f.Total, &f.Translated, &f.Approved); err != nil {
			return nil, total, err
		}
		total.Total += f.Total
		total.Translated += f.Translated
		total.Approved += f.Approved
		out = append(out, f)
	}
	return out, total, rows.Err()
}

// LangProgress is the progress of one language of a project.
type LangProgress struct {
	Lang string
	Progress
}

// ScopeProgress returns the progress of one language of a project, optionally
// narrowed to a single source file.
func (d *DB) ScopeProgress(projectID int64, lang, file string) (Progress, error) {
	q := `SELECT COUNT(*),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN COALESCE(t.text,'') != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM strings s LEFT JOIN translations t ON t.string_id = s.id AND t.language = ?
		WHERE s.project_id = ? AND s.obsolete = 0`
	args := []any{lang, projectID}
	if file != "" {
		q += ` AND s.ref_file = ?`
		args = append(args, file)
	}
	var p Progress
	err := d.read.QueryRow(q, args...).Scan(&p.Total, &p.Translated, &p.Approved)
	return p, err
}

// AllLanguageProgress returns language progress and living string counts for
// the given projects in batched read queries, avoiding per-project N+1 loops.
func (d *DB) AllLanguageProgress(projectIDs []int64) (map[int64][]LangProgress, map[int64]int, error) {
	progress := make(map[int64][]LangProgress, len(projectIDs))
	totals := make(map[int64]int, len(projectIDs))
	if len(projectIDs) == 0 {
		return progress, totals, nil
	}
	// chunk to stay comfortably below SQLite's host parameter limit
	const chunk = 500
	for start := 0; start < len(projectIDs); start += chunk {
		batch := projectIDs[start:min(start+chunk, len(projectIDs))]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, len(batch))
		for i, id := range batch {
			args[i] = id
		}

		rows, err := d.read.Query(`SELECT project_id, COUNT(*) FROM strings
			WHERE obsolete = 0 AND project_id IN (`+placeholders+`) GROUP BY project_id`, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var pid int64
			var n int
			if err := rows.Scan(&pid, &n); err != nil {
				rows.Close()
				return nil, nil, err
			}
			totals[pid] = n
		}
		if err := rows.Close(); err != nil {
			return nil, nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, nil, err
		}

		langArgs := append(append([]any(nil), args...), args...)
		lrows, err := d.read.Query(`SELECT l.project_id, l.code, COALESCE(c.tr, 0), COALESCE(c.appr, 0)
			FROM languages l
			LEFT JOIN (
				SELECT s.project_id, t.language,
					SUM(CASE WHEN t.status != 'approved' THEN 1 ELSE 0 END) AS tr,
					SUM(CASE WHEN t.status = 'approved' THEN 1 ELSE 0 END) AS appr
				FROM translations t JOIN strings s ON s.id = t.string_id
				WHERE s.obsolete = 0 AND t.text != '' AND s.project_id IN (`+placeholders+`)
				GROUP BY s.project_id, t.language
			) c ON c.project_id = l.project_id AND c.language = l.code
			WHERE l.project_id IN (`+placeholders+`)
			ORDER BY l.project_id, l.code`, langArgs...)
		if err != nil {
			return nil, nil, err
		}
		for lrows.Next() {
			var pid int64
			var lp LangProgress
			if err := lrows.Scan(&pid, &lp.Lang, &lp.Translated, &lp.Approved); err != nil {
				lrows.Close()
				return nil, nil, err
			}
			lp.Total = totals[pid]
			progress[pid] = append(progress[pid], lp)
		}
		if err := lrows.Close(); err != nil {
			return nil, nil, err
		}
		if err := lrows.Err(); err != nil {
			return nil, nil, err
		}
	}
	return progress, totals, nil
}

// LanguageProgress returns progress for every language of a project.
func (d *DB) LanguageProgress(projectID int64) ([]LangProgress, int, error) {
	var total int
	if err := d.read.QueryRow(`SELECT COUNT(*) FROM strings WHERE project_id = ? AND obsolete = 0`, projectID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := d.read.Query(`SELECT l.code,
		COALESCE(SUM(CASE WHEN t.text != '' AND t.status != 'approved' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN t.text != '' AND t.status = 'approved' THEN 1 ELSE 0 END),0)
		FROM languages l
		LEFT JOIN strings s ON s.project_id = l.project_id AND s.obsolete = 0
		LEFT JOIN translations t ON t.string_id = s.id AND t.language = l.code
		WHERE l.project_id = ? GROUP BY l.code ORDER BY l.code`, projectID)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []LangProgress
	for rows.Next() {
		lp := LangProgress{Progress: Progress{Total: total}}
		if err := rows.Scan(&lp.Lang, &lp.Translated, &lp.Approved); err != nil {
			return nil, 0, err
		}
		out = append(out, lp)
	}
	return out, total, rows.Err()
}
