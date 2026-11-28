package db

import "testing"

// A language has two measures of the same strings — translated, approved
// ones among them, and approved — and "ready" is their mean.
func TestProgressShares(t *testing.T) {
	for _, c := range []struct {
		p                     Progress
		ready, done, approved int
	}{
		{Progress{}, 0, 0, 0}, // a project without strings
		// everything translated and a tenth of it approved: half of the way and a bit
		{Progress{Total: 100, Translated: 90, Approved: 10}, 55, 100, 10},
		{Progress{Total: 467, Translated: 291, Approved: 47}, 41, 72, 10},
		{Progress{Total: 3, Translated: 1, Approved: 1}, 50, 66, 33},
		{Progress{Total: 3, Translated: 3}, 50, 100, 0},
		{Progress{Total: 3, Approved: 3}, 100, 100, 100},
		// one string out of a thousand waits for approval: not "100% ready"
		{Progress{Total: 1000, Translated: 1, Approved: 999}, 99, 100, 99},
		// less than a percent is 0 here; a page writes it as "<1%"
		{Progress{Total: 150, Translated: 1}, 0, 0, 0},
	} {
		if got := [3]int{c.p.Ready(), c.p.DoneShare(), c.p.ApprovedShare()}; got != [3]int{c.ready, c.done, c.approved} {
			t.Errorf("%+v: ready, translated, approved = %v, want %v", c.p, got, [3]int{c.ready, c.done, c.approved})
		}
	}

	totals := []int{150, 400}
	for total := 1; total <= 60; total++ {
		totals = append(totals, total)
	}
	for _, total := range totals {
		for approved := 0; approved <= total; approved++ {
			for translated := 0; approved+translated <= total; translated++ {
				p := Progress{Total: total, Translated: translated, Approved: approved}
				ready, done, appr := p.Ready(), p.DoneShare(), p.ApprovedShare()
				// approving a translation takes nothing from "translated"
				if appr > done || ready < appr || ready > done {
					t.Fatalf("%+v: ready %d, translated %d, approved %d", p, ready, done, appr)
				}
				// the figure is the mean of the two a page shows next to it, give or take the rounding
				if d := 2*ready - (done + appr); d < -1 || d > 1 {
					t.Fatalf("%+v: ready %d is not the mean of %d and %d", p, ready, done, appr)
				}
				if (ready == 100) != (approved == total) || (done == 100) != (p.Remaining() == 0) {
					t.Fatalf("%+v: ready %d, translated %d", p, ready, done)
				}
				// what is left is what "translated" lacks to the whole, and is none only when nothing is left
				left, whole := p.RemainingShare(), 100
				if p.Done() > 0 && done == 0 {
					whole = 99 // the rest is the "<1%" a page writes for what is translated
				}
				if done+left != whole || (left == 0) != (p.Remaining() == 0) {
					t.Fatalf("%+v: translated %d, left %d", p, done, left)
				}
				// the two parts of the bar are together as long as what is translated
				if w := p.ApprovedPct() + p.TranslatedPct(); w > 100.0001 || int(w+0.0001) != done {
					t.Fatalf("%+v: a bar of %v for %d%%", p, w, done)
				}
			}
		}
	}
}
