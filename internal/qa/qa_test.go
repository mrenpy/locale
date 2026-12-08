package qa

import (
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	cases := []struct {
		name           string
		source, target string
		want           string // codes, most serious first; "" = clean
	}{
		{"plain", "Hello.", "Привет.", ""},
		{"not translated yet", "Hello, [name]!", "", ""},
		{"markup kept", "Hi, [name]! {w}It's {b}fine{/b}.", "Привет, [name]! {w}Всё {b}хорошо{/b}.", ""},
		{"markup moved around", "{i}[a]{/i} and [b]", "[b] и {i}[a]{/i}", ""},
		{"escaped braces are text", "Use {{b}} and [[x]", "Пишите {{b}} и [[x]", ""},
		{"conversion flag may change", "Hi, [name]!", "Привет, [name!t]!", ""},
		{"format specifier kept", "Score: [score:04d]", "Счёт: [score:04d]", ""},
		{"format specifier dropped", "Score: [score:04d]", "Счёт: [score]", ""},
		{"format specifier added", "Money: [money]", "Деньги: [money:.2f]", ""},
		{"conversion and format", "Score: [score!s:>5]", "Счёт: [score]", ""},
		{"index inside a variable", "You have [items[0]].", "У вас [items[0]].", ""},
		{"index with format", "Item: [items[0]:>10]", "Предмет: [items[0]]", ""},
		{"slice inside variable", "Slice: [items[1:3]]", "Срез: [items[1:3]]", ""},
		{"different slice is unknown", "Slice: [items[1:3]]", "Срез: [items[1:4]]", "unknown_var missing"},
		{"python format braces", "Page {}", "Страница {}", ""},
		{"comment tag", "{#weekday}Monday", "{#weekday}Понедельник", ""},

		// errors
		{"stray brace", "Hello.", "Привет {друг.", "stray"},
		{"stray bracket", "Hello.", "Привет [друг.", "stray"},
		{"stage direction in brackets", "She laughs.", "[смеётся] Она смеётся.", "unknown_var"},
		{"variable misspelt", "Hi, [name]!", "Привет, [nmae]!", "unknown_var missing"},
		{"tag left open", "It's {b}fine{/b}.", "Всё {b}хорошо.", "unclosed missing"},
		{"closing without opening", "It's {b}fine{/b}.", "Всё хорошо{/b}.", "unopened missing"},
		{"added tag left open", "Fine.", "{i}Хорошо.", "unclosed extra"},
		{"source has the same stray brace", "Value: {", "Значение: {", ""},

		// warnings
		{"variable dropped", "Hi, [name]!", "Привет!", "missing"},
		{"pause dropped", "Wait.{w} Now.", "Жди. Сейчас.", "missing"},
		{"pair dropped", "It's {b}fine{/b}.", "Всё хорошо.", "missing"},
		{"balanced tag added", "Fine.", "{i}Хорошо{/i}.", "extra"},
		{"self-closing tag added", "Fine.", "Хорошо.{w}", "extra"},
		{"line break lost", "One\nTwo", "Раз два", "linebreaks"},
		{"trailing newline added", "One", "Раз\n", "linebreaks edges"},
		{"leading space lost", " and more", "и ещё", "edges"},
		{"double space", "One two", "Раз  два", "double_space"},
		{"much longer", "OK then.", "Ну хорошо, раз уж ты так настаиваешь, пусть будет по-твоему, договорились.", "long"},
		{"printf dropped", "%s items", "Предметов", "missing"},
	}
	// brackets, tags and spacing are the same in dialogue and in the interface
	for _, c := range cases {
		for _, say := range []bool{false, true} {
			if got := codes(t, c.name, c.source, c.target, say); got != c.want {
				t.Errorf("%s: Check(%q, %q, %v) = %q, want %q", c.name, c.source, c.target, say, got, c.want)
			}
		}
	}
}

// codes returns the codes of what Check finds, in its order.
func codes(t *testing.T, name, source, target string, say bool) string {
	t.Helper()
	var codes []string
	for _, issue := range Check(source, target, say) {
		codes = append(codes, issue.Code)
		if issue.Text == "" {
			t.Errorf("%s: issue %s has no text", name, issue.Code)
		}
	}
	return strings.Join(codes, " ")
}

// The game puts a line of dialogue through Python's % formatting, tags and
// all: a percent sign there must be doubled or begin a placeholder for a
// variable the source has, or the game stops or prints garbage. The
// translation of an interface string is shown as written, and so is that of
// a line whose source has a percent sign that begins nothing — a game that
// formats its lines could not show it: there the same things are remarks at
// most.
func TestPercentInDialogueMustBeDoubledOrBeginAPlaceholder(t *testing.T) {
	cases := []struct {
		name           string
		source, target string
		say, ui        string // codes for a line of dialogue and for an interface string
	}{
		{"placeholder kept", "A stranger %(sex_pref)s, you'll never see again.", "Незнакомый %(sex_pref)s, которого ты больше не увидишь.", "", ""},
		{"width and precision kept", "You have %(money).2f.", "У вас %(money).2f.", "", ""},
		{"placeholder inside a tag kept", "Open {a=%(url)s}the site{/a}.", "Откройте {a=%(url)s}сайт{/a}.", "", ""},
		{"percent doubled", "I am sure.", "Я уверена на 100%%.", "", ""},

		// the game stops: Python cannot read the format
		{"percent at the end", "I am sure.", "Я уверена на 100%", "stray", ""},
		{"percent before a word", "Half of them.", "50% из них.", "stray", ""},
		{"doubled in the source only", "I am 100%% sure.", "Я уверена на 100%.", "stray", ""},
		{"conversion lost", "Hi, %(name)s!", "Привет, %(name)!", "stray missing", "missing"},
		{"conversion lost before a Latin word", "Hi, %(name)s!", "Hola, %(name) senor!", "stray missing", "missing"},
		{"name left open", "Hi, %(name)s!", "Привет, %(name!", "stray missing", "missing"},
		{"percent inside a tag", "See {a=https://example.com/a}the site{/a}.", "См. {a=https://example.com/%D0%B0}сайт{/a}.", "stray unknown_link missing", "unknown_link missing"},
		{"percent inside a color tag", "See {color=#a00}the text{/color}.", "См. {color=%a00}текст{/color}.", "stray missing extra", "missing extra"},

		// the game prints <name unbound> or the like, or stops
		{"name misspelt", "A stranger %(sex_pref)s.", "Незнакомый %(sex_perf)s.", "unknown_printf missing", "missing extra"},
		{"name misspelt inside a tag", "Open {a=%(url)s}the site{/a}.", "Откройте {a=%(ulr)s}сайт{/a}.", "unknown_printf unknown_link missing", "unknown_link missing"},
		{"name misspelt inside a color tag", "See {color=%(col)s}the text{/color}.", "См. {color=%(clo)s}текст{/color}.", "unknown_printf missing extra", "missing extra"},
		{"placeholder added", "Hello!", "Привет, %(name)s!", "unknown_printf", "extra"},
		{"bare placeholder added", "Hello!", "Привет, %s!", "unknown_printf", "extra"},

		// the game runs, or may: the variable is one it has
		{"placeholder dropped", "A stranger %(sex_pref)s.", "Незнакомый.", "missing", "missing"},
		{"width and precision dropped", "You have %(money).2f.", "У вас деньги.", "missing", "missing"},
		{"placeholder repeated", "%(name)s!", "%(name)s, %(name)s!", "extra", "extra"},
		{"format changed", "You have %(money).2f.", "У вас %(money)d.", "missing extra", "missing extra"},

		// the game does not format its lines: the source could not be shown
		{"source has the same single percent", "I am 100% sure.", "Я уверена на 100%.", "", ""},
		{"source has a single percent, the translation two", "I am 100% sure.", "Я на 100% уверена, на все 100%.", "", ""},
		{"source has a single percent, the translation a placeholder", "I am 100% sure.", "Ich bin 100%ig sicher.", "extra", "extra"},
	}
	for _, c := range cases {
		if got := codes(t, c.name, c.source, c.target, true); got != c.say {
			t.Errorf("%s, dialogue: Check(%q, %q) = %q, want %q", c.name, c.source, c.target, got, c.say)
		}
		if got := codes(t, c.name, c.source, c.target, false); got != c.ui {
			t.Errorf("%s, interface: Check(%q, %q) = %q, want %q", c.name, c.source, c.target, got, c.ui)
		}
	}

	// the messages say what to type instead and name the placeholder
	if issues := Check("I am sure.", "Я уверена на 100%.", true); len(issues) != 1 || !strings.Contains(issues[0].Text, "удвойте его: %%") {
		t.Errorf("single percent: %+v", issues)
	}
	if issues := Check("Hi, %(name)s!", "Привет, %(nmae)s!", true); len(issues) != 2 || !strings.Contains(issues[0].Text, "%(nmae)s") {
		t.Errorf("unknown placeholder: %+v", issues)
	}
}

func TestSeverity(t *testing.T) {
	if got := Verdict("Hello.", "Привет.", true); got != None {
		t.Errorf("clean: %v", got)
	}
	if got := Verdict("Hi, [name]!", "Привет!", true); got != Warning {
		t.Errorf("dropped variable: %v", got)
	}
	if got := Verdict("Hi, [name]!", "Привет, [имя]!", true); got != Error {
		t.Errorf("unknown variable: %v", got)
	}
	// a percent sign breaks a line of dialogue and no other string
	if got := Verdict("I am sure.", "Я уверена на 100%.", true); got != Error {
		t.Errorf("single percent in dialogue: %v", got)
	}
	if got := Verdict("Volume: full", "Громкость: 100%", false); got != None {
		t.Errorf("single percent in the interface: %v", got)
	}
	if got := Verdict("Hi, %(name)s!", "Привет, %(nmae)s!", true); got != Error {
		t.Errorf("unknown placeholder in dialogue: %v", got)
	}
	if got := Verdict("Hi, %(name)s!", "Привет, %(nmae)s!", false); got != Warning {
		t.Errorf("unknown placeholder in the interface: %v", got)
	}
	// errors come first in the list
	issues := Check("It's {b}fine{/b}.", "Всё {b}хорошо.\n", true)
	if len(issues) < 2 || issues[0].Severity != Error || issues[len(issues)-1].Severity != Warning {
		t.Errorf("order: %+v", issues)
	}
	// the message names the markup concerned
	if issues := Check("Hi, [name]!", "Привет!", true); !strings.Contains(issues[0].Text, "[name]") {
		t.Errorf("text: %q", issues[0].Text)
	}
}

// Adding a {a=...} link or action tag whose target is not in the source is an
// error, so a translation cannot smuggle a URL or a jump/call action past
// export or hide it by approving the line.
func TestAddedLinkTagIsAnError(t *testing.T) {
	cases := []struct {
		name           string
		source, target string
		want           string
		verdict        Severity
	}{
		{"jump action added", "Hello.", "{a=jump:secret}Привет{/a}.", "unknown_link extra", Error},
		{"url added", "See the guide.", "См. {a=https://evil.example}руководство{/a}.", "unknown_link extra", Error},
		{"call action with spaces", "Hello.", "{ a=call:cheat }Привет{/a}.", "unknown_link extra", Error},
		{"target replaced", "See {a=https://example.com}site{/a}.", "См. {a=https://evil.example}сайт{/a}.", "unknown_link missing", Error},
		{"same target kept", "See {a=https://example.com}site{/a}.", "См. {a=https://example.com}сайт{/a}.", "", None},
		{"same target repeated", "See {a=https://example.com}site{/a}.", "См. {a=https://example.com}сайт{/a} и {a=https://example.com}тут{/a}.", "extra", Warning},
	}
	for _, c := range cases {
		for _, say := range []bool{false, true} {
			if got := codes(t, c.name, c.source, c.target, say); got != c.want {
				t.Errorf("%s (say=%v): Check(%q, %q) = %q, want %q", c.name, say, c.source, c.target, got, c.want)
			}
			if got := Verdict(c.source, c.target, say); got != c.verdict {
				t.Errorf("%s (say=%v): Verdict = %v, want %v", c.name, say, got, c.verdict)
			}
		}
	}
	if Version != "3" {
		t.Errorf("qa.Version = %q, want \"3\"", Version)
	}
}
