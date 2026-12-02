package db

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"locale/internal/rpy"
)

// A file may name any number of languages the project lacks: a few are
// named in the message, and the rest cost no more than a line each.
func TestImportTranslationsManyLanguages(t *testing.T) {
	d := open(t)
	pid, _ := d.CreateProject("Game")
	importTL(t, d, pid, tl, false)

	var b strings.Builder
	const n = 50000
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "translate l%d b_%d:\n    \"\"\n\n", i, i)
	}
	entries, err := rpy.Parse("many.rpy", []byte(b.String()))
	if err != nil || len(entries) != n {
		t.Fatalf("parsed %d, %v", len(entries), err)
	}
	start := time.Now()
	res, err := d.ImportTranslations(pid, entries, false, 0)
	if err != nil {
		t.Fatal(err)
	}
	var total ImportResult
	for i := 0; i < 100; i++ {
		total.Add(res) // as many files would
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("%d languages took %s", n, took)
	}
	if len(total.NoLanguage) != noLanguageShown || !total.MoreLanguage || total.NoLanguage[0] != "l0" {
		t.Errorf("languages named: %d %v, more %v", len(total.NoLanguage), total.NoLanguage[:3], total.MoreLanguage)
	}
	if langs, _ := d.ListLanguages(pid); len(langs) != 1 {
		t.Errorf("languages made: %v", langs)
	}
}
