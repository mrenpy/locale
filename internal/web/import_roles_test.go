package web

import (
	"strings"
	"testing"
)

// A translator's file that tries to do more than translate: a line of code
// before a line, another speaker, a line the game does not have, a string of
// the interface it does not have, a line whose original was changed, and a
// language the project does not have.
const translatorTL = `# game/script.rpy:10
translate russian start_a:

    # s "Hi there! How was class?"
    $ renpy.quit()
    e "Здорово! Как занятия?"

# game/script.rpy:12
translate russian start_b:

    # m "Hey... {i}Umm{/i}..."
    m "Эй... {i}Ммм{/i}..."

# game/script.rpy:14
translate russian start_c:

    # "Noise."
    "Шум."

# game/script.rpy:99
translate russian start_z:

    # "A line of my own."
    $ renpy.quit()
    "Моя собственная строка."

translate russian strings:

    # game/screens.rpy:5
    old "Quit for good"
    new "Выйти навсегда"
`

const germanTL = `# game/script.rpy:12
translate german start_b:

    # m "Hey... {i}Umm{/i}..."
    m "Hallo..."

# game/script.rpy:20
translate german dots_1:

    # e "..."
    e ""
`

// A template Ren'Py made: lines with nothing translated in them, of strings
// the project lacks and of one whose original changed.
const renpyTemplateTL = `# game/script.rpy:30
translate russian new_1:

    # e "A new line."
    e "A new line."

# game/script.rpy:31
translate russian new_2:

    # e "Another."
    e ""

# game/script.rpy:14
translate russian start_c:

    # "Silence, edited."
    "Silence, edited."
`

const dotsTL = `# game/script.rpy:20
translate russian dots_1:

    # e "..."
    e ""
`

// Only an admin's import changes the strings themselves: what is said, by
// whom, with what around it. A translator's brings translations.
func TestTranslatorImportsTranslationsOnly(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()
	count := func(query string, args ...any) int {
		var n int
		if err := a.db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	a.upload(a.client, "/Game/import", map[string]string{"dots.rpy": dotsTL}) // a line without words, by the admin
	strs := count(`SELECT COUNT(*) FROM strings`)

	_, msg := a.uploadWith(bob, "/Game/import", map[string]string{"overwrite": "1", "autofill": "1"}, map[string]string{"bob.rpy": translatorTL, "de.rpy": germanTL})
	for _, want := range []string{
		"Импорт переводов: 2 файла, 2 строки проекта",
		"добавлено 1, заменено 1",
		"Строк, которых нет в проекте: 2",
		"оригинал в файле не такой, как в проекте: 1",
		"другой говорящий или другое рядом с репликой (voice, with …): 1",
		"Языков нет в проекте: german",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the message lacks %q: %q", want, msg)
		}
	}

	// the translations of strings the project has are in...
	tr := func(renpyID string) string {
		var text string
		a.db.QueryRow(`SELECT t.text FROM translations t JOIN strings s ON s.id = t.string_id
			WHERE s.renpy_id = ? AND t.language = 'russian'`, renpyID).Scan(&text)
		return text
	}
	if tr("start_a") != "Здорово! Как занятия?" || tr("start_b") != "Эй... {i}Ммм{/i}..." {
		t.Errorf("translations: %q, %q", tr("start_a"), tr("start_b"))
	}
	if tr("start_c") != "" {
		t.Errorf("a translation made for another original was taken: %q", tr("start_c"))
	}
	// ...and nothing else
	var speaker, pre, source string
	a.db.QueryRow(`SELECT speaker, say_pre FROM strings WHERE renpy_id = 'start_a'`).Scan(&speaker, &pre)
	if speaker != "s" || pre != "" {
		t.Errorf("a translator's import changed the line: speaker %q, before it %q", speaker, pre)
	}
	a.db.QueryRow(`SELECT source_text FROM strings WHERE renpy_id = 'start_c'`).Scan(&source)
	if source != "Silence." {
		t.Errorf("a translator's import changed an original: %q", source)
	}
	if n := count(`SELECT COUNT(*) FROM strings`); n != strs {
		t.Errorf("a translator's import made %d strings", n-strs)
	}
	if n := count(`SELECT COUNT(*) FROM languages WHERE code = 'german'`); n != 0 {
		t.Errorf("a translator's import made a language")
	}
	if n := count(`SELECT COUNT(*) FROM translations WHERE language = 'german'`); n != 0 {
		t.Errorf("a translator's import stored %d translations into a language the project lacks (autofill too)", n)
	}
	// a template's empty lines are not translations left out
	_, msg = a.uploadWith(bob, "/Game/import", nil, map[string]string{"template.rpy": renpyTemplateTL})
	if strings.Contains(msg, "нет в проекте") || strings.Contains(msg, "оригинал в файле") || !strings.Contains(msg, "пустых или совпадающих с оригиналом: 3") {
		t.Errorf("a template: %q", msg)
	}
	if n := count(`SELECT COUNT(*) FROM strings WHERE say_pre LIKE '%renpy.quit%'`); n != 0 {
		t.Errorf("code from a translator's file is in %d strings: the export would carry it", n)
	}

	// the page says so
	if _, _, page := a.fetch(bob, "GET", "/Game/settings", nil); !strings.Contains(page, "новые строки и языки добавляет админ") || strings.Contains(page, "файлы перевода идут в строки") {
		t.Errorf("the import form does not tell a translator what is taken")
	}

	// the same file from an admin brings it all
	a.uploadWith(a.client, "/Game/import", map[string]string{"overwrite": "1"}, map[string]string{"bob.rpy": translatorTL, "de.rpy": germanTL})
	a.db.QueryRow(`SELECT speaker, say_pre FROM strings WHERE renpy_id = 'start_a'`).Scan(&speaker, &pre)
	if speaker != "e" || pre != "$ renpy.quit()" || count(`SELECT COUNT(*) FROM strings`) != strs+2 || count(`SELECT COUNT(*) FROM languages WHERE code = 'german'`) != 1 {
		t.Errorf("an admin's import: speaker %q, before %q", speaker, pre)
	}
}

// Individual .rpy files are capped before reading into memory, and a
// translator's import request has a tighter total body cap than an admin's.
func TestImportLimitsForTranslatorsAndRPYFiles(t *testing.T) {
	a := newApp(t, nil)
	bob := a.translator()

	// a single .rpy file above 16 MB is rejected before parsing — both on
	// plain upload and inside a tl folder
	oversizedRPY := sampleTL + strings.Repeat("\n", 16<<20)
	if _, msg := a.uploadWith(bob, "/Game/import", nil, map[string]string{"huge.rpy": oversizedRPY}); !strings.Contains(msg, "больше 16 МБ") {
		t.Errorf("oversized .rpy file: %q", msg)
	}
	if msg := a.importFolder(bob, map[string]string{"tl/russian/huge.rpy": oversizedRPY}); !strings.Contains(msg, "больше 16 МБ") {
		t.Errorf("oversized .rpy in folder: %q", msg)
	}

	// a translator's total import body is capped at 32 MB (not 256 MB)
	half := strings.Repeat("x", 17<<20)
	msg := a.importFolder(bob, map[string]string{"tl/russian/a.png": half, "tl/russian/b.png": half})
	if !strings.Contains(msg, "максимум 32 МБ за раз") {
		t.Errorf("translator 34 MB import: %q", msg)
	}
}

// Single-file .rpy uploads reject Ren'Py's None language and invalid language
// codes just like folder uploads do.
func TestSingleFileImportRejectsNoneAndBadLang(t *testing.T) {
	a := newApp(t, nil)

	noneTL := "translate None strings:\n\n    old \"Back\"\n    new \"Назад\"\n"
	_, msg := a.uploadWith(a.client, "/Game/import", nil, map[string]string{"none.rpy": noneTL})
	if !strings.Contains(msg, "None") {
		t.Errorf("None upload flash: %q", msg)
	}
	if langs, _ := a.db.ListLanguages(1); strings.Join(langs, ",") != "russian" {
		t.Errorf("None language was added: %v", langs)
	}

	badLangTL := "translate 123bad strings:\n\n    old \"Back\"\n    new \"Назад\"\n"
	_, msg = a.uploadWith(a.client, "/Game/import", nil, map[string]string{"bad.rpy": badLangTL})
	if !strings.Contains(msg, "123bad") {
		t.Errorf("invalid lang code flash: %q", msg)
	}
	if langs, _ := a.db.ListLanguages(1); strings.Join(langs, ",") != "russian" {
		t.Errorf("invalid language was added: %v", langs)
	}

	longLang := strings.Repeat("a", 33)
	longTL := "translate " + longLang + " strings:\n\n    old \"Back\"\n    new \"Назад\"\n"
	_, msg = a.uploadWith(a.client, "/Game/import", nil, map[string]string{"long.rpy": longTL})
	if !strings.Contains(msg, longLang) {
		t.Errorf("overlong lang code flash: %q", msg)
	}
	if langs, _ := a.db.ListLanguages(1); strings.Join(langs, ",") != "russian" {
		t.Errorf("overlong language was added: %v", langs)
	}
}
