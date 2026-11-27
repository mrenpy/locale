package db

import (
	"strings"
	"testing"
)

func TestSlugify(t *testing.T) {
	for title, want := range map[string]string{
		"The Question":            "The_Question",
		"  Doki  Doki!  ":         "Doki_Doki",
		"Вопрос: глава 2":         "Vopros_glava_2",
		"Ёжик в тумане":           "Yozhik_v_tumane",
		"Объём":                   "Obyom",
		"Pokémon — Été":           "Pokemon_Ete",
		"a/b?c#d%e":               "a_b_c_d_e",
		"日本語":                     "project",
		"":                        "project",
		"___":                     "project",
		strings.Repeat("ab ", 40): strings.TrimSuffix(strings.Repeat("ab_", 20), "_"),
	} {
		if got := Slugify(title); got != want {
			t.Errorf("Slugify(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestProjectSlugs(t *testing.T) {
	d := open(t)
	slug := func(name string) string {
		t.Helper()
		id, err := d.CreateProject(name)
		if err != nil {
			t.Fatal(err)
		}
		p, err := d.ProjectByID(id)
		if err != nil {
			t.Fatal(err)
		}
		return p.Slug
	}

	if got := slug("The Question"); got != "The_Question" {
		t.Errorf("first: %q", got)
	}
	// the same title again, in another case: addresses do not tell case apart
	if got := slug("the question"); got != "the_question_2" {
		t.Errorf("second: %q", got)
	}
	if got := slug("The  Question!"); got != "The_Question_3" {
		t.Errorf("third: %q", got)
	}
	// a title that is a page of the site
	if got := slug("Admin"); got != "Admin_2" {
		t.Errorf("reserved: %q", got)
	}
	if got := slug("New"); got != "New_2" {
		t.Errorf("reserved: %q", got)
	}

	p, err := d.ProjectBySlug("the_QUESTION")
	if err != nil || p.Name != "The Question" {
		t.Errorf("by slug: %+v err=%v", p, err)
	}
	if _, err := d.ProjectBySlug("nope"); err == nil {
		t.Error("unknown slug found a project")
	}

	// renaming is not a thing yet, but a slug must survive anything that
	// rewrites the title
	if _, err := d.Exec(`UPDATE projects SET name = 'Renamed' WHERE id = ?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if p, _ := d.ProjectByID(p.ID); p.Slug != "The_Question" {
		t.Errorf("slug changed with the title: %q", p.Slug)
	}
}

func TestStringNumbers(t *testing.T) {
	d := open(t)
	one, _ := d.CreateProject("One")
	two, _ := d.CreateProject("Two")
	importTL(t, d, one, tl, false)
	importTL(t, d, two, tl, false)

	nums := func(pid int64) string {
		t.Helper()
		rows, err := d.Query(`SELECT num FROM strings WHERE project_id = ? ORDER BY id`, pid)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			out = append(out, n)
		}
		return strings.Join(out, ",")
	}
	// every project counts from one
	if got := nums(one); got != "1,2,3,4,5" {
		t.Errorf("project one: %s", got)
	}
	if got := nums(two); got != "1,2,3,4,5" {
		t.Errorf("project two: %s", got)
	}

	s, err := d.StringByNum(two, 3)
	if err != nil || s.ProjectID != two || s.Num != 3 {
		t.Fatalf("by num: %+v err=%v", s, err)
	}
	if _, err := d.StringByNum(two, 99); err == nil {
		t.Error("unknown number found a string")
	}

	// importing again numbers only what is new, after what is there
	more := tl + `
# game/script.rpy:99
translate russian start_z:

    # e "Brand new."
    e ""
`
	importTL(t, d, one, more, false)
	if got := nums(one); got != "1,2,3,4,5,6" {
		t.Errorf("after reimport: %s", got)
	}
	if s2, _ := d.StringByID(s.ID); s2.Num != 3 {
		t.Errorf("number changed: %d", s2.Num)
	}
}

// A database from before slugs and numbers gets both on the next start.
func TestSlugAndNumberBackfill(t *testing.T) {
	d := open(t)
	one, _ := d.CreateProject("My Game")
	two, _ := d.CreateProject("My Game")
	importTL(t, d, one, tl, false)
	importTL(t, d, two, tl, false)

	if _, err := d.Exec(`
DROP INDEX idx_projects_slug;
DROP INDEX idx_strings_num;
UPDATE projects SET slug = '';
UPDATE strings SET num = 0;`); err != nil {
		t.Fatal(err)
	}
	if err := d.migrate(); err != nil {
		t.Fatal(err)
	}

	p1, _ := d.ProjectByID(one)
	p2, _ := d.ProjectByID(two)
	if p1.Slug != "My_Game" || p2.Slug != "My_Game_2" {
		t.Errorf("slugs: %q %q", p1.Slug, p2.Slug)
	}
	for _, pid := range []int64{one, two} {
		var n, lo, hi int
		if err := d.QueryRow(`SELECT COUNT(DISTINCT num), MIN(num), MAX(num) FROM strings WHERE project_id = ?`, pid).Scan(&n, &lo, &hi); err != nil {
			t.Fatal(err)
		}
		if n != 5 || lo != 1 || hi != 5 {
			t.Errorf("project %d: %d numbers from %d to %d", pid, n, lo, hi)
		}
	}
	// and running it again changes nothing
	if err := d.migrate(); err != nil {
		t.Fatal(err)
	}
	if p, _ := d.ProjectByID(two); p.Slug != "My_Game_2" {
		t.Errorf("slug after a second run: %q", p.Slug)
	}
	// the indexes are back: a second string cannot take a number in use
	if _, err := d.Exec(`UPDATE strings SET num = 1 WHERE project_id = ? AND num = 2`, one); err == nil {
		t.Error("two strings share a number")
	}
}
