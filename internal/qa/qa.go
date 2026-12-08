// Package qa checks a translation against its source for the mistakes that
// show up in the game: markup Ren'Py cannot read, variables it does not know,
// tags left open, a percent sign Python takes for a format — and for lesser
// slips such as a lost line break.
//
// The same rules run in the browser while the translator types (app.js,
// function check). When they change here, change them there, and bump Version.
package qa

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Version names the rule set. The verdict for each translation is stored in
// the database; when Version differs from the one stored there, the server
// checks everything again on start.
const Version = "3"

// Severity says how much an issue matters.
type Severity int

const (
	None    Severity = iota
	Warning          // worth a look; the game will run
	Error            // the game is likely to fail or show garbage on this line
)

// Issue is one thing wrong with a translation.
type Issue struct {
	Code     string
	Severity Severity
	Text     string // what is wrong, for the translator
}

// IsError reports whether the issue is one the game would trip over.
func (i Issue) IsError() bool { return i.Severity == Error }

// placeholder matches a placeholder of Python's % formatting: %(name)s with
// the flags, width and precision Python takes after the name, and the bare
// %s %d %i %f. The space flag is left out: "100%(max) score" is prose.
const placeholder = `%\(\w+\)[#0\-+]*\d*(?:\.\d+)?[diouxXeEfFgGcrsa]|%[sdif]`

// TokenPattern matches the pieces of Ren'Py markup inside a text: doubled
// {{ [[ %% (literal characters), text tags {b}, interpolations [name] — one
// level of brackets inside is allowed, as in [items[0]] — and the
// placeholders of Python's % formatting. app.js has the same expression.
const TokenPattern = `\{\{|\[\[|%%|\{[^{}\n]*\}|\[(?:[^\[\]\n]|\[[^\[\]\n]*\])+\]|` + placeholder

// Token is TokenPattern, compiled.
var Token = regexp.MustCompile(TokenPattern)

// PercentPattern matches what Python's % formatting can read in a text: %%
// and the placeholders. Python formats a line before Ren'Py looks for tags in
// it, so this is matched against the whole text, inside tags as well. app.js
// has the same expression.
const PercentPattern = `%%|` + placeholder

var percent = regexp.MustCompile(PercentPattern)

// Tags that stand alone, with nothing to close.
var selfClosing = map[string]bool{
	"w": true, "p": true, "nw": true, "fast": true, "done": true, "clear": true,
	"space": true, "vspace": true, "image": true,
}

type markup struct {
	tags    map[string]int // "{b}" as written -> times seen
	vars    map[string]int // variable of an interpolation ("name" for [name!t]) -> times seen
	printf  map[string]int // "%(name)s" as written -> times seen
	balance map[string]int // tag name -> opened minus closed
	stray   map[string]int // "{" or "[" that begin nothing

	// what Python's % formatting meets in the text, inside tags as well
	formats []string        // placeholders as written
	names   map[string]bool // what they stand for (see formatName)
	lone    int             // % that begin nothing Python can read
}

func parse(s string) markup {
	m := markup{tags: map[string]int{}, vars: map[string]int{}, printf: map[string]int{},
		balance: map[string]int{}, stray: map[string]int{}, names: map[string]bool{}}
	for _, tok := range percent.FindAllString(s, -1) {
		if tok != "%%" {
			m.formats = append(m.formats, tok)
			m.names[formatName(tok)] = true
		}
	}
	m.lone = strings.Count(percent.ReplaceAllString(s, ""), "%")
	for _, tok := range Token.FindAllString(s, -1) {
		switch {
		case tok == "{{" || tok == "[[" || tok == "%%":
		case tok[0] == '{':
			m.tags[tok]++
			name, closing := tagName(tok)
			if strings.HasPrefix(name, "#") || selfClosing[name] {
				continue
			}
			if closing {
				m.balance[name]--
			} else {
				m.balance[name]++
			}
		case tok[0] == '[':
			m.vars[varName(tok)]++
		default:
			m.printf[tok]++
		}
	}
	rest := Token.ReplaceAllString(s, "")
	for _, c := range []string{"{", "["} {
		if n := strings.Count(rest, c); n > 0 {
			m.stray[c] = n
		}
	}
	return m
}

// formatName returns what a placeholder stands for: the variable "name" for
// %(name)s, whatever its format, and the placeholder itself for a bare %s.
func formatName(tok string) string {
	if strings.HasPrefix(tok, "%(") {
		return tok[2:strings.Index(tok, ")")]
	}
	return tok
}

// tagName returns the name of a text tag: "color" for {color=#f00}, "b" for
// {/b} (closing), "=big" for the style tag {=big}.
func tagName(tok string) (name string, closing bool) {
	name = strings.TrimSpace(tok[1 : len(tok)-1])
	if strings.HasPrefix(name, "/") {
		name, closing = name[1:], true
	}
	if i := strings.IndexAny(name, "= \t"); i > 0 {
		name = name[:i]
	}
	return name, closing
}

// isLinkTag reports whether tok is an opening {a} or {a=...} text tag.
// Ren'Py runs the target on click — a URL, jump, call or screen action —
// so a translation must not introduce one the source does not carry.
func isLinkTag(tok string) bool {
	name, closing := tagName(tok)
	return !closing && name == "a"
}

// varName returns what an interpolation refers to: "name" for [name!t] and
// "score" for [score:04d]. Colons inside nested brackets such as [items[1:3]]
// belong to the expression, not a format specifier.
func varName(tok string) string {
	name := tok[1 : len(tok)-1]
	depth := 0
	for i := 0; i < len(name); i++ {
		switch name[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
		case '!', ':':
			if depth == 0 {
				return strings.TrimSpace(name[:i])
			}
		}
	}
	return strings.TrimSpace(name)
}

// Check returns what is wrong with target as a translation of source, most
// serious first. An empty translation has no issues: it is simply not done.
//
// say tells a line of dialogue from an interface string. Ren'Py puts every
// line of dialogue through Python's % formatting before it shows it
// (renpy.say, while config.old_substitutions is on, as it is unless a game
// turns it off): there %(name)s is a variable, %% is a percent sign, and any
// other % stops the game or prints garbage. The translation of an interface
// string — a menu choice, the text of a screen — Ren'Py shows as written: a
// menu choice is formatted before its translation is looked up. A game's own
// code may format such a string, which cannot be told from here: there a
// placeholder lost or added is a remark, as for any markup.
func Check(source, target string, say bool) []Issue {
	if target == "" {
		return nil
	}
	src, dst := parse(source), parse(target)
	var out []Issue
	add := func(sev Severity, code, format string, args ...any) {
		out = append(out, Issue{code, sev, fmt.Sprintf(format, args...)})
	}

	// --- errors: Ren'Py will not be able to show the line ---

	for _, c := range []string{"{", "["} {
		if dst.stray[c] > src.stray[c] {
			what := "тега"
			if c == "[" {
				what = "переменной"
			}
			add(Error, "stray", "Скобка %s без пары: Ren'Py примет её за начало %s. Чтобы показать саму скобку, удвойте её: %s%s", c, what, c, c)
		}
	}
	// a source with a % of its own that begins nothing comes from a game
	// that has turned the formatting off, or the line would not show there
	// either: its translation is shown as written too
	foreign := map[string]bool{}
	if say && src.lone == 0 {
		if dst.lone > 0 {
			add(Error, "stray", "Одиночный знак %%: в реплике Ren'Py примет его за начало подстановки, и игра остановится с ошибкой или покажет мусор. Чтобы показать сам знак, удвойте его: %%%%")
		}
		// a variable the game does not have is shown as <name unbound>, or
		// raises an exception if a number is asked for; a bare %s shows the
		// repr of an object; the same variable in another format mostly works
		for _, tok := range dst.formats {
			if !src.names[formatName(tok)] {
				foreign[tok] = true
			}
		}
		if len(foreign) > 0 {
			var list []string
			for tok := range foreign {
				list = append(list, tok)
			}
			sort.Strings(list)
			add(Error, "unknown_printf", "Подстановки нет в оригинале: %s. Вместо неё игра покажет мусор или остановится с ошибкой; если это просто знак процента, удвойте его: %%%%", strings.Join(list, " "))
		}
	}
	var unknown []string
	for name := range dst.vars {
		if src.vars[name] == 0 {
			unknown = append(unknown, "["+name+"]")
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		add(Error, "unknown_var", "Переменной нет в оригинале: %s. Игра остановится с ошибкой; если это просто текст в скобках, удвойте открывающую: [[", strings.Join(unknown, " "))
	}
	foreignLinks := map[string]bool{}
	for tok := range dst.tags {
		if isLinkTag(tok) && src.tags[tok] == 0 {
			foreignLinks[tok] = true
		}
	}
	if len(foreignLinks) > 0 {
		var list []string
		for tok := range foreignLinks {
			list = append(list, tok)
		}
		sort.Strings(list)
		add(Error, "unknown_link", "Ссылки нет в оригинале: %s. Тег {a=…} открывает адрес или запускает действие в игре — добавлять его в перевод нельзя", strings.Join(list, " "))
	}
	var open, closed []string
	for name, bal := range dst.balance {
		switch {
		case bal == 0 || bal == src.balance[name]:
		case bal > 0:
			open = append(open, "{"+name+"}")
		default:
			closed = append(closed, "{/"+name+"}")
		}
	}
	if len(open) > 0 {
		sort.Strings(open)
		add(Error, "unclosed", "Тег открыт, но не закрыт: %s", strings.Join(open, " "))
	}
	if len(closed) > 0 {
		sort.Strings(closed)
		add(Error, "unopened", "Закрывающий тег без открывающего: %s", strings.Join(closed, " "))
	}

	// --- warnings: the line will show, but perhaps not as meant ---

	var missing []string
	missing = append(missing, lacking(src.tags, dst.tags)...)
	for name, n := range src.vars {
		if dst.vars[name] < n {
			missing = append(missing, "["+name+"]")
		}
	}
	missing = append(missing, lacking(src.printf, dst.printf)...)
	if len(missing) > 0 {
		sort.Strings(missing)
		add(Warning, "missing", "В переводе не хватает: %s", strings.Join(missing, " "))
	}
	var extra []string
	for _, tok := range lacking(dst.tags, src.tags) {
		if !foreignLinks[tok] { // or it is an error, above
			extra = append(extra, tok)
		}
	}
	for _, tok := range lacking(dst.printf, src.printf) {
		if !foreign[tok] { // or it is an error, above
			extra = append(extra, tok)
		}
	}
	if len(extra) > 0 {
		sort.Strings(extra)
		add(Warning, "extra", "Нет в оригинале: %s", strings.Join(extra, " "))
	}
	if have, want := strings.Count(target, "\n"), strings.Count(source, "\n"); have != want {
		add(Warning, "linebreaks", "Переносов строки: %d, в оригинале — %d", have, want)
	}
	if edgeSpace(target) != edgeSpace(source) {
		add(Warning, "edges", "Пробелы в начале или в конце не такие, как в оригинале")
	}
	if strings.Contains(target, "  ") && !strings.Contains(source, "  ") {
		add(Warning, "double_space", "Есть двойной пробел")
	}
	if s, t := len([]rune(source)), len([]rune(target)); t > 2*s && t-s >= 40 {
		add(Warning, "long", "Перевод больше чем вдвое длиннее оригинала (%d и %d знаков) — может не поместиться на экране", t, s)
	}
	return out
}

// lacking lists the keys that a has more of than b.
func lacking(a, b map[string]int) []string {
	var out []string
	for k, n := range a {
		if b[k] < n {
			out = append(out, k)
		}
	}
	return out
}

// edgeSpace says whether a text begins and whether it ends with white space.
func edgeSpace(s string) [2]bool {
	return [2]bool{s != strings.TrimLeft(s, " \t\n"), s != strings.TrimRight(s, " \t\n")}
}

// Worst returns the highest severity among issues.
func Worst(issues []Issue) Severity {
	worst := None
	for _, i := range issues {
		if i.Severity > worst {
			worst = i.Severity
		}
	}
	return worst
}

// Verdict is Worst(Check(source, target, say)).
func Verdict(source, target string, say bool) Severity { return Worst(Check(source, target, say)) }
