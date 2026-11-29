package llm

import (
	"strings"
	"testing"
)

// What the team asks of a model in every project goes into both prompts, in
// its own block between the rules of the markup and the notes about the game.
func TestTeamRulesInPrompts(t *testing.T) {
	const rules = "Вместо длинного тире ставь дефис.\nКавычки только прямые."
	chars := []Character{{Code: "s", Name: "Сильви", Note: "Подруга детства.\n\nГоворит быстро,\r\n   со всеми на «ты»."}}

	line := Request{Lang: "russian", GameNotes: "Все на «ты».", Characters: chars}
	file := sampleFile
	file.Characters = chars
	if s := systemPrompt(line) + fileSystemPrompt(file); strings.Contains(s, "team_rules") {
		t.Errorf("a prompt speaks of the team's rules when there are none")
	}

	line.Rules, file.Rules = "  "+rules+"\n\n", rules
	for name, sys := range map[string]string{"a line": systemPrompt(line), "a file": fileSystemPrompt(file)} {
		block := "<team_rules>\n" + rules + "\n</team_rules>\n"
		at := strings.Index(sys, block)
		if at < 0 {
			t.Errorf("the prompt for %s lacks the team's rules:\n%s", name, sys)
			continue
		}
		// the markup comes first — the rules do not change it — and the game after: its notes win
		markup, notes, people := strings.Index(sys, "Ren'Py markup has to come through unchanged"), strings.Index(sys, "<game_notes>"), strings.Index(sys, "<characters>")
		if !(markup >= 0 && markup < at && at < notes && notes < people) {
			t.Errorf("the prompt for %s: markup at %d, rules at %d, notes at %d, characters at %d", name, markup, at, notes, people)
		}
		if !strings.Contains(sys, "the notes about the game win") {
			t.Errorf("the prompt for %s does not say which of the two wins", name)
		}
		// a description written in paragraphs is told in a line: a character a line
		if !strings.Contains(sys, "<characters>\ns — Сильви. Подруга детства. Говорит быстро, со всеми на «ты».\n</characters>") {
			t.Errorf("the prompt for %s: the character's description:\n%s", name, sys)
		}
	}
}
