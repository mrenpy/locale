package web

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
)

func TestReviewBOnlyOpenAndRespectsConcurrentResolveAndQA(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	var gotReq llm.ReviewBRequest
	mock := &reviewMock{
		onB: func(_ context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
			gotReq = req
			close(entered)
			<-release
			// Return fixes for candidates 1 (concurrently resolved!), 2 (broken markup!), 3 (valid fix), 4 (false_positive).
			return &llm.ReviewBResult{
				Results: []llm.ReviewBResultItem{
					{N: 1, Verdict: "fix", Suggestion: "Should NOT overwrite accepted", Rationale: "Late."},
					{N: 2, Verdict: "fix", Suggestion: "Сломанный [ghost_var]", Rationale: "Bad markup."},
					{N: 3, Verdict: "fix", Suggestion: "Отличный перевод", Rationale: "Good fix.", Category: "register_mismatch"},
					{N: 4, Verdict: "false_positive", Rationale: "Actually fine."},
				},
			}, nil
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0

	seedTranslatedProject(t, a, map[string]string{
		"script.rpy": strings.Join([]string{
			`# game/script.rpy:10`,
			`translate russian s1:`,
			`    # e "Guild Master hello"`,
			`    e "Перевод 1"`,
			``,
			`# game/script.rpy:20`,
			`translate russian s2:`,
			`    # e "Hello [player]"`,
			`    e "Привет [player]"`,
			``,
			`# game/script.rpy:30`,
			`translate russian s3:`,
			`    # e "Third line"`,
			`    e "Перевод 3"`,
			``,
			`# game/script.rpy:40`,
			`translate russian s4:`,
			`    # e "Fourth line"`,
			`    e "Перевод 4"`,
			``,
			`# game/script.rpy:50`,
			`translate russian s5:`,
			`    # e "Fifth line"`,
			`    e "Перевод 5"`,
			``,
			`# game/script.rpy:60`,
			`translate russian s6:`,
			`    # e "Sixth line"`,
			`    e "Перевод 6"`,
		}, "\n") + "\n",
	})
	// Add two glossary terms: one matching s1 ("Guild Master"), one unused ("Dragon").
	if err := a.db.SaveGlossary(1, "russian", []db.Term{
		{Term: "Guild Master", Translation: "Глава гильдии"},
		{Term: "Dragon", Translation: "Дракон"},
	}); err != nil {
		t.Fatal(err)
	}

	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	runAID, _ := a.db.CreateRun(db.LLMRun{ProjectID: 1, Language: "russian", Kind: db.RunKindReviewA, Status: db.RunStatusDone})

	mkFinding := func(row db.StringRow, state, mark string) int64 {
		id, err := a.db.CreateFinding(db.Finding{
			ProjectID: 1, StringID: row.ID, Language: "russian", RunAID: runAID,
			Scope: db.RunScopeProject, Category: "non_idiomatic", Reason: "Check",
			State: state, TranslationMark: mark,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f1 := mkFinding(rows[0], db.FindingOpen, db.TextMark(rows[0].Text))      // will be accepted mid-flight
	f2 := mkFinding(rows[1], db.FindingOpen, db.TextMark(rows[1].Text))      // model breaks Ren'Py markup
	f3 := mkFinding(rows[2], db.FindingOpen, db.TextMark(rows[2].Text))      // valid fix
	f4 := mkFinding(rows[3], db.FindingOpen, db.TextMark(rows[3].Text))      // false_positive
	f5 := mkFinding(rows[4], db.FindingOpen, db.TextMark("older text"))      // stale TextMark -> outdated
	f6 := mkFinding(rows[5], db.FindingSuggested, db.TextMark(rows[5].Text)) // already suggested -> ignored by Phase B

	a.post("/Game/russian/review/b", nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase B did not call model")
	}

	// Resolve f1 concurrently while Phase B is waiting for the model answer.
	if err := a.db.ResolveFinding(f1, db.FindingAccepted, 1); err != nil {
		t.Fatal(err)
	}
	unblock()
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	// Verify only 4 open non-outdated candidates were sent (f5 outdated before call, f6 already suggested).
	if len(gotReq.Batch) != 4 {
		t.Fatalf("Phase B received %d candidates, want 4", len(gotReq.Batch))
	}
	// Verify glossary was filtered by MatchTerms (only "Guild Master", not "Dragon").
	if len(gotReq.Glossary) != 1 || gotReq.Glossary[0].Term != "Guild Master" {
		t.Errorf("Phase B glossary = %+v, want only Guild Master", gotReq.Glossary)
	}

	// Verify every finding's final state.
	if got, _ := a.db.Finding(f1); got.State != db.FindingAccepted || got.Suggestion != "" {
		t.Errorf("f1 (resolved mid-flight) was overwritten: %+v", got)
	}
	if got, _ := a.db.Finding(f2); got.State != db.FindingOpen || got.Suggestion != "" {
		t.Errorf("f2 (broken markup suggestion) should stay open: %+v", got)
	}
	if got, _ := a.db.Finding(f3); got.State != db.FindingSuggested || got.Suggestion != "Отличный перевод" || got.Category != "register_mismatch" {
		t.Errorf("f3 (valid fix): %+v", got)
	}
	if got, _ := a.db.Finding(f4); got.State != db.FindingFalsePositive || got.Suggestion != "" {
		t.Errorf("f4 (false_positive): %+v", got)
	}
	if got, _ := a.db.Finding(f5); got.State != db.FindingOutdated {
		t.Errorf("f5 (stale TextMark): %+v, want outdated", got)
	}
	if got, _ := a.db.Finding(f6); got.State != db.FindingSuggested {
		t.Errorf("f6 (pre-existing suggested): %+v", got)
	}
}

func TestReviewBAPIErrorPreservesEarlierBatch(t *testing.T) {
	calls := 0
	mock := &reviewMock{
		onB: func(_ context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
			calls++
			if calls == 1 {
				return &llm.ReviewBResult{
					Results: []llm.ReviewBResultItem{{N: 1, Verdict: "fix", Suggestion: "Исправлено 1", Rationale: "OK."}},
				}, nil
			}
			return nil, &llm.Error{Kind: llm.KindAuth, Detail: "bad key"}
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0
	a.srv.reviewBBatchLines = 1

	seedTranslatedProject(t, a, map[string]string{
		"script.rpy": "# game/script.rpy:10\ntranslate russian s1:\n    # e \"One\"\n    e \"Один\"\n" +
			"# game/script.rpy:20\ntranslate russian s2:\n    # e \"Two\"\n    e \"Два\"\n",
	})
	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	runAID, _ := a.db.CreateRun(db.LLMRun{ProjectID: 1, Language: "russian", Kind: db.RunKindReviewA, Status: db.RunStatusDone})
	f1, _ := a.db.CreateFinding(db.Finding{ProjectID: 1, StringID: rows[0].ID, Language: "russian", RunAID: runAID, Category: "grammar", State: db.FindingOpen, TranslationMark: db.TextMark(rows[0].Text)})
	f2, _ := a.db.CreateFinding(db.Finding{ProjectID: 1, StringID: rows[1].ID, Language: "russian", RunAID: runAID, Category: "grammar", State: db.FindingOpen, TranslationMark: db.TextMark(rows[1].Text)})

	a.post("/Game/russian/review/b", url.Values{})
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	runB, _ := a.db.LatestRun(1, "russian", db.RunKindReviewB)
	if runB == nil || runB.Status != db.RunStatusFailed {
		t.Fatalf("runB = %+v, want failed", runB)
	}
	if got1, _ := a.db.Finding(f1); got1.State != db.FindingSuggested || got1.Suggestion != "Исправлено 1" {
		t.Errorf("batch 1 finding should stay saved after batch 2 error: %+v", got1)
	}
	if got2, _ := a.db.Finding(f2); got2.State != db.FindingOpen {
		t.Errorf("batch 2 finding should remain open: %+v", got2)
	}
}

func TestReviewBStopAndResume(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	calls := 0
	mock := &reviewMock{
		onB: func(ctx context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
			calls++
			if calls == 2 {
				close(entered)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
				}
			}
			return &llm.ReviewBResult{
				Results: []llm.ReviewBResultItem{{N: 1, Verdict: "fix", Suggestion: fmt.Sprintf("Правка %d", calls), Rationale: "OK."}},
			}, nil
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0
	a.srv.reviewBBatchLines = 1

	seedTranslatedProject(t, a, map[string]string{
		"script.rpy": "# game/script.rpy:10\ntranslate russian s1:\n    # e \"One\"\n    e \"Один\"\n" +
			"# game/script.rpy:20\ntranslate russian s2:\n    # e \"Two\"\n    e \"Два\"\n",
	})
	rows, _, _ := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	runAID, _ := a.db.CreateRun(db.LLMRun{ProjectID: 1, Language: "russian", Kind: db.RunKindReviewA, Status: db.RunStatusDone})
	f1, _ := a.db.CreateFinding(db.Finding{ProjectID: 1, StringID: rows[0].ID, Language: "russian", RunAID: runAID, Category: "grammar", State: db.FindingOpen, TranslationMark: db.TextMark(rows[0].Text)})
	f2, _ := a.db.CreateFinding(db.Finding{ProjectID: 1, StringID: rows[1].ID, Language: "russian", RunAID: runAID, Category: "grammar", State: db.FindingOpen, TranslationMark: db.TextMark(rows[1].Text)})

	a.post("/Game/russian/review/b", nil)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase B did not reach batch 2")
	}

	a.post("/Game/russian/review/b/stop", nil)
	unblock()

	paused, _ := a.db.LatestRun(1, "russian", db.RunKindReviewB)
	if paused == nil || paused.Status != db.RunStatusPaused || int64(paused.CursorSeq) != f1 {
		t.Fatalf("after Phase B stop: %+v, want paused at cursor_seq=%d", paused, f1)
	}

	// Resume on the same llm_runs row processes only f2.
	a.post("/Game/russian/review/b?resume=1", nil)
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	done, _ := a.db.LatestRun(1, "russian", db.RunKindReviewB)
	if done == nil || done.ID != paused.ID || done.Status != db.RunStatusDone {
		t.Fatalf("after Phase B resume: %+v, want same id=%d done", done, paused.ID)
	}
	if got1, _ := a.db.Finding(f1); got1.State != db.FindingSuggested {
		t.Errorf("f1 = %+v, want suggested", got1)
	}
	if got2, _ := a.db.Finding(f2); got2.State != db.FindingSuggested {
		t.Errorf("f2 = %+v, want suggested", got2)
	}
}
