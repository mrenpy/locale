package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"locale/internal/llm"
)

// standIn answers suggestions without any API: with variants, or with the
// error fail holds.
type standIn struct {
	calls int
	fail  error
}

func (m *standIn) Suggest(ctx context.Context, req llm.Request) (*llm.Result, error) {
	m.calls++
	if m.fail != nil {
		return nil, m.fail
	}
	return &llm.Result{Variants: []llm.Variant{{Text: "Эй…"}}, Model: "stand-in"}, nil
}

func (m *standIn) TranslateLines(ctx context.Context, req llm.FileRequest) (*llm.FileResult, error) {
	return nil, fmt.Errorf("not here")
}

func (m *standIn) ReviewA(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
	return nil, fmt.Errorf("not here")
}

func (m *standIn) ReviewB(ctx context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
	return nil, fmt.Errorf("not here")
}

func (m *standIn) Describe() string { return "stand-in" }

// A translator gets as many suggestions a day as the admin set on the Server
// page, and no more; a request the API turned away does not count, one that
// timed out does. Admins have no limit, and only an admin sets it.
func TestSuggestionsHaveADailyLimit(t *testing.T) {
	model := &standIn{}
	a := newApp(t, model)
	bob := a.translator()
	suggest := func(c *http.Client) string {
		t.Helper()
		_, _, block := a.fetch(c, "POST", "/Game/russian/2/suggest", url.Values{})
		return block
	}

	if page := a.get("/admin/server"); !strings.Contains(page, `name="quota"`) || !strings.Contains(page, `value="200"`) {
		t.Errorf("the Server page has no limit, or not the default one")
	}
	a.post("/admin/model-quota", url.Values{"quota": {"2"}})
	if msg := flashOf(a.post("/admin/model-quota", url.Values{"quota": {"-1"}})); !strings.Contains(msg, "от 0 до") {
		t.Errorf("a limit below zero: %q", msg)
	}
	if code, _, _ := a.fetch(bob, "POST", "/admin/model-quota", url.Values{"quota": {"0"}}); code != http.StatusForbidden {
		t.Errorf("a translator set the limit: HTTP %d", code)
	}

	model.fail = &llm.Error{Kind: llm.KindAuth}
	suggest(bob) // turned away: does not count
	model.fail = &llm.Error{Kind: llm.KindUnavailable, Detail: "timed out"}
	suggest(bob) // may have cost: counts
	model.fail = nil
	if block := suggest(bob); !strings.Contains(block, "Эй…") {
		t.Errorf("the second suggestion of the day:\n%s", block)
	}
	if block := suggest(bob); !strings.Contains(block, "подсказки модели закончились") || !strings.Contains(block, "2 подсказки в сутки") {
		t.Errorf("past the limit:\n%s", block)
	}
	if model.calls != 3 {
		t.Errorf("the model was asked %d times, want 3", model.calls)
	}
	for range 3 {
		if block := suggest(a.client); !strings.Contains(block, "Эй…") {
			t.Fatalf("an admin was held back:\n%s", block)
		}
	}
	if page := a.get("/admin/server"); !strings.Contains(page, "Сегодня: ann — 3, bob — 2.") {
		t.Errorf("today's counts are not on the Server page")
	}

	a.post("/admin/model-quota", url.Values{"quota": {"0"}})
	if block := suggest(bob); !strings.Contains(block, "Эй…") {
		t.Errorf("no limit, and still held back:\n%s", block)
	}
}

// The message past the limit says when the day starts again, in hours, or
// in minutes in the last hour.
func TestQuotaSaysWhenThereWillBeMore(t *testing.T) {
	for _, c := range []struct {
		now  string
		want string
	}{
		{"2026-12-05 18:30:00", "через 6 часов"},
		{"2026-12-05 23:00:00", "через 1 час"},
		{"2026-12-05 23:59:10", "через 1 минуту"},
		{"2026-12-05 23:15:00", "через 45 минут"},
	} {
		now, _ := time.Parse(time.DateTime, c.now)
		if got := quotaProblem(5, now); !strings.Contains(got, c.want) || !strings.Contains(got, "5 подсказок") {
			t.Errorf("at %s: %q, want %q", c.now, got, c.want)
		}
	}
}
