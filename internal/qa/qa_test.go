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
		{"index inside a variable", "You have [items[0]].", "У вас [items[0]].", ""},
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
	for _, c := range cases {
		var codes []string
		for _, issue := range Check(c.source, c.target) {
			codes = append(codes, issue.Code)
			if issue.Text == "" {
				t.Errorf("%s: issue %s has no text", c.name, issue.Code)
			}
		}
		if got := strings.Join(codes, " "); got != c.want {
			t.Errorf("%s: Check(%q, %q) = %q, want %q", c.name, c.source, c.target, got, c.want)
		}
	}
}

func TestSeverity(t *testing.T) {
	if got := Verdict("Hello.", "Привет."); got != None {
		t.Errorf("clean: %v", got)
	}
	if got := Verdict("Hi, [name]!", "Привет!"); got != Warning {
		t.Errorf("dropped variable: %v", got)
	}
	if got := Verdict("Hi, [name]!", "Привет, [имя]!"); got != Error {
		t.Errorf("unknown variable: %v", got)
	}
	// errors come first in the list
	issues := Check("It's {b}fine{/b}.", "Всё {b}хорошо.\n")
	if len(issues) < 2 || issues[0].Severity != Error || issues[len(issues)-1].Severity != Warning {
		t.Errorf("order: %+v", issues)
	}
	// the message names the markup concerned
	if issues := Check("Hi, [name]!", "Привет!"); !strings.Contains(issues[0].Text, "[name]") {
		t.Errorf("text: %q", issues[0].Text)
	}
}
