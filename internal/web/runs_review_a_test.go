package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
)

// reviewMock implements llm.Suggester with programmable Phase A and Phase B
// callbacks and records every request received.
type reviewMock struct {
	mu      sync.Mutex
	reqsA   []llm.ReviewARequest
	reqsB   []llm.ReviewBRequest
	onA     func(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error)
	onB     func(ctx context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error)
	onTrans func(ctx context.Context, req llm.FileRequest) (*llm.FileResult, error)
}

func (m *reviewMock) Suggest(ctx context.Context, req llm.Request) (*llm.Result, error) {
	return &llm.Result{Variants: []llm.Variant{{Text: "Вариант"}}, Model: "mock"}, nil
}

func (m *reviewMock) TranslateLines(ctx context.Context, req llm.FileRequest) (*llm.FileResult, error) {
	if m.onTrans != nil {
		return m.onTrans(ctx, req)
	}
	var lines []llm.Translated
	for _, n := range req.Batch {
		lines = append(lines, llm.Translated{N: n, Text: fmt.Sprintf("Перевод %d", n)})
	}
	return &llm.FileResult{Lines: lines, Model: "mock"}, nil
}

func (m *reviewMock) ReviewA(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
	m.mu.Lock()
	m.reqsA = append(m.reqsA, req)
	fn := m.onA
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &llm.ReviewAResult{Model: "mock"}, nil
}

func (m *reviewMock) ReviewB(ctx context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
	m.mu.Lock()
	m.reqsB = append(m.reqsB, req)
	fn := m.onB
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return &llm.ReviewBResult{Model: "mock"}, nil
}

func (m *reviewMock) Describe() string { return "review-mock" }

func waitReviewRun(t *testing.T, job *runJob) {
	t.Helper()
	if job == nil {
		t.Fatal("expected runJob to be registered")
	}
	select {
	case <-job.stop:
	case <-time.After(10 * time.Second):
		t.Fatal("review run did not finish in time")
	}
}

func seedTranslatedProject(t *testing.T, a *app, files map[string]string) {
	t.Helper()
	a.post("/Game/files/delete", url.Values{"file": {"script.rpy"}})
	a.upload(a.client, "/Game/import", files)
}

func TestReviewAIncludeApprovedAndNeighbors(t *testing.T) {
	mock := &reviewMock{}
	a := newApp(t, mock)
	a.srv.jobPause = 0

	// 4 lines in script.rpy:
	//   line 1: approved ("Утверждённая 1")
	//   line 2: translated ("Переведённая 2")
	//   line 3: untranslated ("")
	//   line 4: approved ("Утверждённая 4")
	rpy := strings.Join([]string{
		`# game/script.rpy:10`,
		`translate russian l1:`,
		`    # e "CANARY_ONE"`,
		`    e "Утверждённая 1"`,
		``,
		`# game/script.rpy:20`,
		`translate russian l2:`,
		`    # e "CANARY_TWO"`,
		`    e "Переведённая 2"`,
		``,
		`# game/script.rpy:30`,
		`translate russian l3:`,
		`    # e "CANARY_THREE"`,
		`    e ""`,
		``,
		`# game/script.rpy:40`,
		`translate russian l4:`,
		`    # e "CANARY_FOUR"`,
		`    e "Утверждённая 4"`,
	}, "\n") + "\n"
	seedTranslatedProject(t, a, map[string]string{"script.rpy": rpy})

	rows, _, err := a.db.ListStrings(1, db.Filter{Lang: "russian"}, 1, 50)
	if err != nil || len(rows) != 4 {
		t.Fatalf("ListStrings: %d, %v", len(rows), err)
	}
	// Mark line 1 and line 4 as approved.
	if err := a.db.SetTranslation(rows[0].ID, "russian", rows[0].Text, "approved", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}
	if err := a.db.SetTranslation(rows[3].ID, "russian", rows[3].Text, "approved", 1, db.SourceEdit); err != nil {
		t.Fatal(err)
	}

	// Case 1: include_approved=false -> Batch has only line 2; Before has approved line 1; After has untranslated line 3 as placeholder.
	mock.onA = func(_ context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
		return &llm.ReviewAResult{
			Findings: []llm.ReviewAFinding{{N: 1, Category: "non_idiomatic", Reason: "Test flag."}},
		}, nil
	}
	code, to, _ := a.fetch(a.client, "POST", "/Game/russian/review?scope=project", url.Values{})
	if code != http.StatusSeeOther || to != "/Game/russian" {
		t.Fatalf("start review_a (include_approved=false): HTTP %d to %q", code, to)
	}
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	mock.mu.Lock()
	if len(mock.reqsA) != 1 {
		t.Fatalf("expected 1 ReviewA call, got %d", len(mock.reqsA))
	}
	req1 := mock.reqsA[0]
	mock.reqsA = nil
	mock.mu.Unlock()

	if len(req1.Batch) != 1 || req1.Batch[0].Text != "Переведённая 2" {
		t.Errorf("include_approved=false batch = %+v, want only line 2", req1.Batch)
	}
	if len(req1.Before) != 1 || req1.Before[0].Text != "Утверждённая 1" {
		t.Errorf("include_approved=false Before = %+v, want approved line 1", req1.Before)
	}
	if len(req1.After) != 1 || req1.After[0].Text != llm.ReviewUntranslated {
		t.Errorf("include_approved=false After = %+v, want %q", req1.After, llm.ReviewUntranslated)
	}

	// Case 2: include_approved=true with batch size 1 -> Batch covers lines 1, 2, 4;
	// batch for line 2 still sees approved line 1 in Before, and batch for line 4 sees untranslated line 3 in Before.
	a.srv.reviewABatchLines = 1
	code, to, _ = a.fetch(a.client, "POST", "/Game/russian/review?scope=project", url.Values{"include_approved": {"1"}})
	if code != http.StatusSeeOther || to != "/Game/russian" {
		t.Fatalf("start review_a (include_approved=true): HTTP %d to %q", code, to)
	}
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	mock.mu.Lock()
	reqs2 := append([]llm.ReviewARequest(nil), mock.reqsA...)
	mock.mu.Unlock()
	if len(reqs2) != 3 {
		t.Fatalf("include_approved=true expected 3 batches (lines 1,2,4), got %d", len(reqs2))
	}
	if reqs2[0].Batch[0].Text != "Утверждённая 1" || reqs2[1].Batch[0].Text != "Переведённая 2" || reqs2[2].Batch[0].Text != "Утверждённая 4" {
		t.Errorf("include_approved=true batch texts: %q, %q, %q", reqs2[0].Batch[0].Text, reqs2[1].Batch[0].Text, reqs2[2].Batch[0].Text)
	}
	if len(reqs2[1].Before) != 1 || reqs2[1].Before[0].Text != "Утверждённая 1" {
		t.Errorf("batch 2 Before should include approved neighbor: %+v", reqs2[1].Before)
	}
	if len(reqs2[2].Before) != 2 || reqs2[2].Before[1].Text != llm.ReviewUntranslated {
		t.Errorf("batch 3 Before should include [не переведено]: %+v", reqs2[2].Before)
	}

	// Findings created for approved rows carry WasApproved=true; earlier run's open finding was superseded.
	allF, err := a.db.ListFindings(1, "russian", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	superseded, openApproved := 0, 0
	for _, f := range allF {
		if f.State == db.FindingSuperseded {
			superseded++
		}
		if f.State == db.FindingOpen && f.WasApproved {
			openApproved++
		}
	}
	if superseded != 1 {
		t.Errorf("superseded findings = %d, want 1", superseded)
	}
	if openApproved != 2 {
		t.Errorf("open findings with WasApproved=true = %d, want 2", openApproved)
	}
	// LiveFindingsCount counts open + suggested + outdated (3 open here).
	if cnt, err := a.db.LiveFindingsCount(1, "russian"); err != nil || cnt != 3 {
		t.Errorf("LiveFindingsCount = %d, %v; want 3", cnt, err)
	}
}

func TestReviewAScopeFileAndMinTranslatedAndSupersede(t *testing.T) {
	mock := &reviewMock{
		onA: func(_ context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
			return &llm.ReviewAResult{
				Findings: []llm.ReviewAFinding{{N: 1, Category: "grammar", Reason: "Flagged."}},
			}, nil
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0

	// Empty (untranslated) project (0/3 translated < 30%) refused before creating any run.
	seedTranslatedProject(t, a, map[string]string{
		"untr.rpy": makeDialogRPY("untr.rpy", 3),
	})
	if flash := flashOf(a.post("/Game/russian/review?scope=project", url.Values{})); !strings.Contains(flash, "хотя бы треть") {
		t.Fatalf("empty project review flash = %q, want min-translated refusal", flash)
	}
	if latest, _ := a.db.LatestRun(1, "russian", db.RunKindReviewA); latest != nil {
		t.Fatalf("no run should be created when refused: %+v", latest)
	}
	a.post("/Game/files/delete", url.Values{"file": {"untr.rpy"}})

	// Two files: a.rpy (100% translated) and b.rpy (100% translated).
	a.upload(a.client, "/Game/import", map[string]string{
		"a.rpy": "# game/a.rpy:10\ntranslate russian a1:\n    # e \"One\"\n    e \"Один\"\n",
		"b.rpy": "# game/b.rpy:10\ntranslate russian b1:\n    # e \"Two\"\n    e \"Два\"\n",
	})

	// Scope=file on a.rpy reviews ONLY a.rpy.
	a.post("/Game/russian/review?scope=file&scope_ref=a.rpy", url.Values{})
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	mock.mu.Lock()
	if len(mock.reqsA) != 1 || len(mock.reqsA[0].Batch) != 1 || mock.reqsA[0].Batch[0].Text != "Один" {
		t.Fatalf("scope=file a.rpy batch: %+v", mock.reqsA)
	}
	mock.mu.Unlock()

	// Create an open finding on b.rpy, then re-run scope=file a.rpy:
	// a.rpy's old open finding becomes superseded while b.rpy's stays open.
	rowsB, _ := a.db.FileStrings(1, "russian", "b.rpy")
	fB, err := a.db.CreateFinding(db.Finding{
		ProjectID: 1, StringID: rowsB[0].ID, Language: "russian",
		Scope: db.RunScopeFile, ScopeRef: "b.rpy", Category: "grammar",
		State: db.FindingOpen, TranslationMark: db.TextMark(rowsB[0].Text),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Mark a.rpy's first finding as suggested, and also create an outdated one, to verify LiveFindingsCount counts all 3 live states.
	listA, _ := a.db.ListFindings(1, "russian", []string{db.FindingOpen}, 0)
	if len(listA) != 2 {
		t.Fatalf("expected 2 open findings (a + b), got %d", len(listA))
	}
	_, _ = a.db.UpdateFindingB(listA[0].ID, "Один!", "Fix", "", db.FindingSuggested, 0)
	_ = a.db.MarkOutdated(fB)
	if cnt, _ := a.db.LiveFindingsCount(1, "russian"); cnt != 2 {
		t.Fatalf("LiveFindingsCount (1 suggested + 1 outdated) = %d, want 2", cnt)
	}

	// Re-run scope=file a.rpy: supersedes a.rpy's suggested finding, leaves b.rpy's outdated finding untouched.
	a.post("/Game/russian/review?scope=file&scope_ref=a.rpy", url.Values{})
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))
	if fOldA, _ := a.db.Finding(listA[0].ID); fOldA.State != db.FindingSuperseded {
		t.Errorf("old a.rpy finding = %q, want superseded", fOldA.State)
	}
	if fStillB, _ := a.db.Finding(fB); fStillB.State != db.FindingOutdated {
		t.Errorf("b.rpy finding should not be superseded by a.rpy run: %q", fStillB.State)
	}
}

func TestReviewAAutoFixChainsIntoPhaseBAndMutualExclusion(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	mock := &reviewMock{
		onA: func(_ context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
			enterOnce.Do(func() { close(entered) })
			<-release
			return &llm.ReviewAResult{
				Findings: []llm.ReviewAFinding{{N: 1, Category: "non_idiomatic", Reason: "Awkward phrasing."}},
			}, nil
		},
		onB: func(_ context.Context, req llm.ReviewBRequest) (*llm.ReviewBResult, error) {
			return &llm.ReviewBResult{
				Results: []llm.ReviewBResultItem{{N: 1, Verdict: "fix", Suggestion: "Естественная фраза.", Rationale: "Idiomatic."}},
			}, nil
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0
	seedTranslatedProject(t, a, map[string]string{
		"script.rpy": "# game/script.rpy:10\ntranslate russian s1:\n    # e \"Hello there\"\n    e \"Привет туда\"\n" +
			"# game/script.rpy:20\ntranslate russian s2:\n    # e \"Untranslated\"\n    e \"\"\n",
	})

	// Launch Phase A with auto_fix=1.
	a.post("/Game/russian/review?scope=project", url.Values{"auto_fix": {"1"}})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase A did not start")
	}

	// While review is active, starting project-translate or file-translate must be refused.
	if flash := flashOf(a.post("/Game/russian/translate?scope=project", nil)); !strings.Contains(flash, "уже идёт") {
		t.Errorf("project-translate during review: %q", flash)
	}
	if flash := flashOf(a.post("/Game/russian/translate", url.Values{"file": {"script.rpy"}})); !strings.Contains(flash, "уже идёт") {
		t.Errorf("file-translate during review: %q", flash)
	}

	unblock()
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	runA, _ := a.db.LatestRun(1, "russian", db.RunKindReviewA)
	runB, _ := a.db.LatestRun(1, "russian", db.RunKindReviewB)
	if runA == nil || runA.Status != db.RunStatusDone {
		t.Fatalf("runA = %+v, want done", runA)
	}
	if runB == nil || runB.Status != db.RunStatusDone {
		t.Fatalf("auto_fix should have chained into runB: %+v", runB)
	}
	findings, _ := a.db.ListFindings(1, "russian", []string{db.FindingSuggested}, 0)
	if len(findings) != 1 || findings[0].Suggestion != "Естественная фраза." {
		t.Fatalf("expected 1 suggested finding from chained Phase B, got %+v", findings)
	}

	// "Проверка" tab appears on the project page and lists the flagged row with its category badge.
	tabPage := a.get("/Game/russian?status=review")
	for _, want := range []string{"Проверка", "non_idiomatic", "Awkward phrasing."} {
		if !strings.Contains(tabPage, want) {
			t.Errorf("status=review page missing %q", want)
		}
	}
}

func TestReviewAStopAndResumeAndDeleteProjectCancels(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	calls := 0
	mock := &reviewMock{
		onA: func(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
			calls++
			if calls == 2 {
				close(entered)
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-release:
				}
			}
			return &llm.ReviewAResult{
				Findings: []llm.ReviewAFinding{{N: 1, Category: "grammar", Reason: fmt.Sprintf("Call %d", calls)}},
			}, nil
		},
	}
	a := newApp(t, mock)
	a.srv.jobPause = 0

	seedTranslatedProject(t, a, map[string]string{
		"a.rpy": "# game/a.rpy:10\ntranslate russian a1:\n    # e \"One\"\n    e \"Один\"\n",
		"b.rpy": "# game/b.rpy:10\ntranslate russian b1:\n    # e \"Two\"\n    e \"Два\"\n",
	})

	a.post("/Game/russian/review?scope=project", url.Values{})
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Phase A did not reach second file")
	}

	// Stop mid-file b.rpy -> paused at b.rpy:0.
	a.post("/Game/russian/review/stop", nil)
	unblock()

	paused, _ := a.db.LatestRun(1, "russian", db.RunKindReviewA)
	if paused == nil || paused.Status != db.RunStatusPaused || paused.CursorFile != "b.rpy" {
		t.Fatalf("after stop: %+v, want paused at b.rpy", paused)
	}

	// Resume continues on the same llm_runs row without re-reviewing a.rpy.
	a.post("/Game/russian/review?resume=1", nil)
	waitReviewRun(t, a.srv.runJobFor(1, "russian"))

	done, _ := a.db.LatestRun(1, "russian", db.RunKindReviewA)
	if done == nil || done.ID != paused.ID || done.Status != db.RunStatusDone {
		t.Fatalf("after resume: %+v, want same id=%d done", done, paused.ID)
	}
	if calls != 3 {
		t.Errorf("expected 3 calls total (a.rpy + cancelled b.rpy + resumed b.rpy), got %d", calls)
	}

	// Start another review and delete the project while it is running: must cancel cleanly.
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	var once2 sync.Once
	unblock2 := func() { once2.Do(func() { close(release2) }) }
	t.Cleanup(unblock2)
	mock.mu.Lock()
	mock.onA = func(ctx context.Context, req llm.ReviewARequest) (*llm.ReviewAResult, error) {
		once2.Do(func() { close(entered2) })
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release2:
			return &llm.ReviewAResult{}, nil
		}
	}
	mock.mu.Unlock()

	a.post("/Game/russian/review?scope=project", url.Values{})
	select {
	case <-entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("second review did not start")
	}
	// Delete project while review is active (fresh login session is already confirmed).
	code, to, _ := a.fetch(a.client, "POST", "/Game/delete", url.Values{"name": {"Game"}})
	if code != http.StatusSeeOther || to != "/" {
		t.Fatalf("deleteProject during active review: HTTP %d to %q", code, to)
	}
	if a.srv.runJobActive(1, "russian") {
		t.Errorf("review job still active after deleteProject")
	}
}
