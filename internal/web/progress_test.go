package web

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// progressCard cuts the card with a language's numbers out of a project page.
func progressCard(t *testing.T, page string) string {
	t.Helper()
	_, rest, ok := strings.Cut(page, `<section class="card progress-card">`)
	if !ok {
		t.Fatal("the page has no progress card")
	}
	card, _, _ := strings.Cut(rest, `</section>`)
	return card
}

func lacks(t *testing.T, where, text string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(text, want) {
			t.Errorf("%s lacks %s", where, want)
		}
	}
}

// How far a language is: how much of it is translated, how much approved —
// an approved string stays a translated one — and one figure, their mean.
func TestProgressTranslatedApprovedAndReady(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})

	// five strings, two of them translated by the import, nothing approved yet
	page := a.get("/Game/russian")
	card := progressCard(t, page)
	lacks(t, "the card", card,
		`<span class="ready-num">20%</span>`, `<b>готово</b> · russian<br>5 строк</span>`,
		`<i class="dot st-translated"></i>Переведено</dt>`, `<b>40%</b> <span>2 строки</span>`,
		`<i class="dot st-approved"></i>Одобрено</dt>`, `<b>0%</b> <span>0 строк</span>`,
		`<i class="dot st-rest"></i>Не переведено</dt>`, `<b>60%</b> <span>3 строки</span>`,
		`aria-label="Переведено 40%, одобрено 0%"`,
		`<i class="tr" style="width:40%" title="Переведено, ждёт одобрения: 2"></i>`,
	)
	// the bar has no part for what there is none of
	if strings.Contains(card, `class="appr"`) {
		t.Errorf("the bar draws approved strings when there are none")
	}
	// nothing under the figure explains how it is counted: that is for the one who points at it
	if strings.Contains(card, "<br>среднее") || !strings.Contains(card, `title="Среднее двух долей: переведённого и одобренного"`) {
		t.Errorf("how the figure is counted is not a hint only")
	}
	lacks(t, "the language's tab", page, `russian <span class="pct">20%</span>`)

	// one of the two is approved: as much is translated as before
	a.post("/Game/russian/1/save", url.Values{"text": {"Привет! Как прошли занятия?"}, "action": {"approve"}})
	page = a.get("/Game/russian")
	lacks(t, "the card after an approval", progressCard(t, page),
		`<span class="ready-num">30%</span>`,
		`<b>40%</b> <span>2 строки</span>`, `<b>20%</b> <span>1 строка</span>`, `<b>60%</b> <span>3 строки</span>`,
		`aria-label="Переведено 40%, одобрено 20%"`,
		`<i class="appr" style="width:20%" title="Одобрено: 1"></i>`,
		`<i class="tr" style="width:20%" title="Переведено, ждёт одобрения: 1"></i>`,
	)
	lacks(t, "the language's tab", page, `russian <span class="pct">30%</span>`)

	// the list of projects says the same in a line
	lacks(t, "the list of projects", a.get("/"),
		`<b>30%</b> готово`, `</i>переведено 40%<i`, `</i>одобрено 20%</span>`,
		`<i class="appr" style="width:20%"></i><i class="tr" style="width:20%"></i>`,
		`title="Переведено: 2 из 5, из них одобрено: 1"`,
	)

	// everything is translated, a fifth of it approved: half of the way, and a tenth more
	a.post("/Game/russian/2/save", url.Values{"text": {"Эй… {i}Эмм{/i}…"}, "action": {"save"}})
	a.post("/Game/russian/3/save", url.Values{"text": {"Тишина."}, "action": {"save"}})
	a.post("/Game/russian/5/save", url.Values{"text": {"Конец."}, "action": {"save"}})
	lacks(t, "the card of a translated game", progressCard(t, a.get("/Game/russian")),
		`<span class="ready-num">60%</span>`,
		`<b>100%</b> <span>5 строк</span>`, `<b>20%</b> <span>1 строка</span>`, `<b>0%</b> <span>0 строк</span>`,
		`<i class="appr" style="width:20%"`, `<i class="tr" style="width:80%"`,
	)

	// and only what is approved to the last string is ready
	for num, text := range map[int]string{2: "Эй… {i}Эмм{/i}…", 3: "Тишина.", 4: "Пока.", 5: "Конец."} {
		a.post(fmt.Sprintf("/Game/russian/%d/save", num), url.Values{"text": {text}, "action": {"approve"}})
	}
	card = progressCard(t, a.get("/Game/russian"))
	lacks(t, "the card of a finished game", card, `<span class="ready-num">100%</span>`, `<i class="appr" style="width:100%"`)
	if n := strings.Count(card, `<b>100%</b> <span>5 строк</span>`); n != 2 || strings.Contains(card, `class="tr"`) {
		t.Errorf("a finished game: %d measures at 100%%, want both, and a bar of approved strings only", n)
	}
}

// A few strings out of hundreds are less than a percent, which is not nothing.
func TestProgressOfAFewStringsOutOfMany(t *testing.T) {
	a := newApp(t, nil)
	var tl strings.Builder
	for i := 1; i <= 150; i++ {
		fmt.Fprintf(&tl, "# game/big.rpy:%d\ntranslate russian big_%d:\n\n    # \"Line %d of the story.\"\n    \"\"\n\n", i, i, i)
	}
	a.post("/new", url.Values{"name": {"Big"}})
	a.upload(a.client, "/Big/import", map[string]string{"big.rpy": tl.String()})

	card := progressCard(t, a.get("/Big/russian"))
	lacks(t, "the card of an untouched project", card,
		`<span class="ready-num">0%</span>`, `<br>150 строк</span>`, `<b>100%</b> <span>150 строк</span>`,
	)
	if n := strings.Count(card, `<b>0%</b> <span>0 строк</span>`); n != 2 {
		t.Errorf("an untouched project: %d measures at zero, want both", n)
	}
	if strings.Contains(card, `class="appr"`) || strings.Contains(card, `class="tr"`) {
		t.Errorf("the bar of an untouched project is not empty")
	}

	a.post("/Big/russian/1/save", url.Values{"text": {"Первая строка истории."}, "action": {"approve"}})
	card = progressCard(t, a.get("/Big/russian"))
	lacks(t, "the card after the first string", card,
		`<span class="ready-num">&lt;1%</span>`,
		`<b>99%</b> <span>149 строк</span>`,
		`aria-label="Переведено &lt;1%, одобрено &lt;1%"`,
		`<i class="appr" style="width:0.6`,
	)
	if n := strings.Count(card, `<b>&lt;1%</b> <span>1 строка</span>`); n != 2 {
		t.Errorf("one string of 150: %d measures say so, want both", n)
	}
	lacks(t, "the list of projects", a.get("/"), `<b>&lt;1%</b> готово`, `</i>переведено &lt;1%<i`, `</i>одобрено &lt;1%</span>`)
}
