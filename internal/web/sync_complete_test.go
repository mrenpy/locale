package web

import (
	"bytes"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

// syncSet posts files to the sync form, with or without "this is the whole
// game" ticked, and returns the message the project page then shows.
func (a *app) syncSet(c *http.Client, complete bool, files map[string]string) (int, string) {
	a.t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if complete {
		mw.WriteField("complete", "1")
	}
	for name, content := range files {
		part, _ := mw.CreateFormFile("files", name)
		io.WriteString(part, content)
	}
	mw.Close()
	resp, err := c.Post(a.url+"/Game/sync", mw.FormDataContentType(), &body)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	page, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, flashOf(string(page))
}

func TestSyncWithTheWholeGame(t *testing.T) {
	a := newApp(t, nil)
	a.upload(a.client, "/Game/import", map[string]string{"ending.rpy": endingTL})
	if page := a.get("/Game/settings"); !strings.Contains(page, `name="complete"`) || !strings.Contains(page, "Это вся игра") {
		t.Fatalf("the sync form has no box for a complete set")
	}
	obsolete := func() int {
		n, err := a.db.ObsoleteCount(1, "")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// the new version of the game has script.rpy only; said without the box,
	// ending.rpy is left alone and named
	_, msg := a.syncSet(a.client, false, map[string]string{"script.rpy": freshSet})
	if !strings.Contains(msg, "устарело: 2") || !strings.Contains(msg, "Не затронуты файлы, которых нет в наборе: ending.rpy") || obsolete() != 2 {
		t.Errorf("partial sync: %q, %d obsolete", msg, obsolete())
	}
	// with it, the file that is gone from the game is retired whole
	_, msg = a.syncSet(a.client, true, map[string]string{"script.rpy": freshSet})
	if !strings.Contains(msg, "устарело: 2") || !strings.Contains(msg, "Файлов в игре больше нет, их строки стали устаревшими: ending.rpy") ||
		strings.Contains(msg, "Не затронуты") || obsolete() != 4 {
		t.Errorf("complete sync: %q, %d obsolete", msg, obsolete())
	}
	page := a.get("/Game/russian")
	if strings.Contains(page, "Goodbye") || strings.Contains(page, `href="/Game/russian?file=ending.rpy"`) {
		t.Errorf("the retired file is still in the list")
	}
	// its translation is kept with the obsolete line
	if gone := a.get("/Game/russian?status=obsolete"); !strings.Contains(gone, "Goodbye.") || !strings.Contains(gone, "Пока.") {
		t.Errorf("the retired file's lines are not among the obsolete ones")
	}

	// a set with a fraction of a large project is not believed to be the whole game
	more := map[string]string{}
	for i := 0; i < 9; i++ {
		more[fmt.Sprintf("part%d.rpy", i)] = fmt.Sprintf("# game/part%d.rpy:1\ntranslate russian part%d_a:\n\n    # \"Part %d.\"\n    \"\"\n", i, i, i)
	}
	a.upload(a.client, "/Game/import", more)
	before := obsolete()
	_, msg = a.syncSet(a.client, true, map[string]string{"script.rpy": freshSet})
	if !strings.Contains(msg, "Сверка не выполнена, ничего не изменено") || !strings.Contains(msg, "9 файлов") || obsolete() != before {
		t.Errorf("a partial set called complete: %q, %d obsolete (was %d)", msg, obsolete(), before)
	}

	// translators cannot sync, box or no box
	bob := a.translator()
	if code, _ := a.syncSet(bob, true, map[string]string{"script.rpy": freshSet}); code != http.StatusForbidden || obsolete() != before {
		t.Errorf("a translator's sync: HTTP %d", code)
	}
}
