package db

import (
	"database/sql"
	"fmt"
	"strings"
	"unicode"
)

// A project is addressed by its slug — /The_Question/russian/37 — a name
// made from the title once, when the project is created, and kept from then
// on: links must not break when a title is touched up.

// Words a slug may not be: the first segment of an address belongs to these
// pages. Compared without regard to case.
var reservedSlugs = map[string]bool{
	"login": true, "register": true, "logout": true, "pending": true, "account": true,
	"admin": true, "static": true, "projects": true, "new": true, "favicon.ico": true,
	"healthz": true, "reset": true,
}

// ReservedLanguages are names a language may not have: in an address they
// stand right after the project, where these pages of a project live.
var ReservedLanguages = map[string]bool{
	"context": true, "import": true, "sync": true, "languages": true, "members": true,
	"export": true, "replace": true, "files": true, "delete": true, "attachments": true,
	"settings": true,
}

var translit = map[rune]string{
	'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "yo", 'ж': "zh", 'з': "z", 'и': "i",
	'й': "y", 'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t",
	'у': "u", 'ф': "f", 'х': "h", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "sch", 'ъ': "", 'ы': "y", 'ь': "",
	'э': "e", 'ю': "yu", 'я': "ya",
	'є': "ye", 'і': "i", 'ї': "yi", 'ґ': "g", 'ў': "u",
	// Latin letters with marks lose them rather than split the word
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae", 'ç': "c",
	'è': "e", 'é': "e", 'ê': "e", 'ë': "e", 'ì': "i", 'í': "i", 'î': "i", 'ï': "i",
	'ñ': "n", 'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o", 'œ': "oe",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'ÿ': "y", 'ß': "ss",
}

// Slugify turns a project title into the name used in addresses: Latin
// letters and digits, words joined by underscores. Cyrillic is
// transliterated, so a copied link stays readable instead of becoming
// %D0%92%D0%BE…; anything else that is not a letter or digit separates words.
//
//	"The Question"      -> "The_Question"
//	"Вопрос: глава 2"   -> "Vopros_glava_2"
func Slugify(title string) string {
	var b strings.Builder
	gap := false // a separator is pending
	put := func(s string) {
		if s == "" {
			return
		}
		if gap && b.Len() > 0 {
			b.WriteByte('_')
		}
		gap = false
		b.WriteString(s)
	}
	for _, r := range title {
		switch {
		case r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)):
			put(string(r))
		case translit[unicode.ToLower(r)] != "" || unicode.ToLower(r) == 'ъ' || unicode.ToLower(r) == 'ь':
			s := translit[unicode.ToLower(r)]
			if unicode.IsUpper(r) && s != "" {
				s = strings.ToUpper(s[:1]) + s[1:]
			}
			put(s)
		default:
			gap = true
		}
	}
	slug := b.String()
	if len(slug) > 60 {
		slug = strings.TrimRight(slug[:60], "_")
	}
	if slug == "" {
		slug = "project"
	}
	return slug
}

// freeSlug returns base, or base_2, base_3, … — the first that no project
// has and that is not reserved. Case does not tell slugs apart.
func freeSlug(q interface {
	QueryRow(string, ...any) *sql.Row
}, base string) (string, error) {
	for n := 1; ; n++ {
		slug := base
		if n > 1 {
			slug = fmt.Sprintf("%s_%d", base, n)
		}
		if reservedSlugs[strings.ToLower(slug)] {
			continue
		}
		var taken int
		if err := q.QueryRow(`SELECT COUNT(*) FROM projects WHERE slug = ? COLLATE NOCASE`, slug).Scan(&taken); err != nil {
			return "", err
		}
		if taken == 0 {
			return slug, nil
		}
	}
}

// fillSlugs gives a slug to every project that has none: projects created
// before slugs existed.
func (d *DB) fillSlugs() error {
	rows, err := d.Query(`SELECT id, name FROM projects WHERE slug = '' ORDER BY id`)
	if err != nil {
		return err
	}
	type project struct {
		id   int64
		name string
	}
	var todo []project
	for rows.Next() {
		var p project
		if err := rows.Scan(&p.id, &p.name); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range todo {
		slug, err := freeSlug(d, Slugify(p.name))
		if err != nil {
			return err
		}
		if _, err := d.Exec(`UPDATE projects SET slug = ? WHERE id = ?`, slug, p.id); err != nil {
			return err
		}
	}
	return nil
}

// fillNumbers numbers the strings that have no number yet — those imported
// before numbers existed — within each project, in the order they came in.
// A number is given once and never changes: it is what an address points at.
func (d *DB) fillNumbers() error {
	rows, err := d.Query(`SELECT id, project_id FROM strings WHERE num = 0 ORDER BY project_id, id`)
	if err != nil {
		return err
	}
	type item struct{ id, project int64 }
	var todo []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.project); err != nil {
			rows.Close()
			return err
		}
		todo = append(todo, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(todo) == 0 {
		return err
	}

	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	next := map[int64]int{}
	for _, it := range todo {
		if _, seen := next[it.project]; !seen {
			var last int
			if err := tx.QueryRow(`SELECT COALESCE(MAX(num), 0) FROM strings WHERE project_id = ?`, it.project).Scan(&last); err != nil {
				return err
			}
			next[it.project] = last
		}
		next[it.project]++
		if _, err := tx.Exec(`UPDATE strings SET num = ? WHERE id = ?`, next[it.project], it.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func projectBySlug(q *sql.DB, slug string) (*Project, error) {
	var p Project
	err := q.QueryRow(`SELECT id, name, slug, created_at, notes FROM projects WHERE slug = ? COLLATE NOCASE`, slug).
		Scan(&p.ID, &p.Name, &p.Slug, &p.CreatedAt, &p.Notes)
	return &p, err
}

// ProjectBySlug finds a project by the name in its address, in any case.
func (d *DB) ProjectBySlug(slug string) (*Project, error) {
	return projectBySlug(d.DB, slug)
}

// ProjectBySlugRead finds a project through the read pool; use only on
// read-only requests.
func (d *DB) ProjectBySlugRead(slug string) (*Project, error) {
	return projectBySlug(d.read, slug)
}

func stringByNum(q *sql.DB, projectID int64, num int) (*String, error) {
	var s String
	err := q.QueryRow(`SELECT `+stringCols+` FROM strings s WHERE s.project_id = ? AND s.num = ?`, projectID, num).Scan(s.scanDest()...)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

// StringByNum finds a string by its number within a project.
func (d *DB) StringByNum(projectID int64, num int) (*String, error) {
	return stringByNum(d.DB, projectID, num)
}

// StringByNumRead finds a string through the read pool; use only on read-only
// requests.
func (d *DB) StringByNumRead(projectID int64, num int) (*String, error) {
	return stringByNum(d.read, projectID, num)
}
