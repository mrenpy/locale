package web

import (
	"cmp"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// ---------- knocking ----------

// throttle counts failed attempts per key — an address, an account — and
// makes a key that fails too often wait: free attempts first, then a wait
// that doubles with every further one, up to limit. A key with no failure
// and no wait for forget starts over. It lives in memory: a restart
// forgets it.
//
// An attempt is counted when it begins, not when it has failed: a password
// check takes a while, and a burst of attempts sent at once would all get
// past a count that went up only as each of them failed. Each attempt then
// ends one of two ways: kept, as a failure, or given back, leaving no trace.
type throttle struct {
	free   int
	base   time.Duration
	limit  time.Duration
	forget time.Duration

	mu   sync.Mutex
	keys map[string]*strikes
	tidy int // how many keys there may be before the forgotten ones are cleared out
}

type strikes struct {
	n        int       // failures, and attempts under way
	running  int       // attempts under way
	failedAt time.Time // the latest failure
	until    time.Time // the wait
	refused  int       // attempts turned away since the wait began
}

// Keys that come and go — addresses, made-up names — must not fill memory:
// past throttleTidy keys the forgotten ones are cleared out, and a throttle
// never keeps more than throttleKeys.
var throttleTidy, throttleKeys = 10000, 100000

// newThrottle makes a throttle; free is at least 1: the first attempt is
// always let through.
func newThrottle(free int, base, limit, forget time.Duration) *throttle {
	return &throttle{free: max(free, 1), base: base, limit: limit, forget: forget,
		keys: map[string]*strikes{}, tidy: min(throttleTidy, throttleKeys)}
}

// A try is an attempt a throttle has let through and counted. It is kept or
// given back once; until then its key is not forgotten.
type try struct {
	t        *throttle
	key      string
	s        *strikes  // the count it is in: a key forgotten and begun anew is another
	at       time.Time // when it was made
	before   time.Time // the key's wait before it
	set      time.Time // the wait it set, if it set one
	usedFree bool      // it was the last free attempt, or past them
}

// take begins an attempt of key. If key must wait, nothing is counted, and
// take says how long, and whether this is the first attempt turned away
// since the wait began (worth a line in the log; the others are not).
func (t *throttle) take(key string, now time.Time) (*try, time.Duration, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.keys[key]
	if s != nil && t.forgotten(s, now) {
		delete(t.keys, key)
		s = nil
	}
	if s != nil && s.until.After(now) {
		s.refused++
		return nil, s.until.Sub(now), s.refused == 1
	}
	if s == nil {
		t.makeRoom(now)
		s = &strikes{}
		t.keys[key] = s
	}
	tr := &try{t: t, key: key, s: s, at: now, before: s.until}
	s.n++
	s.running++
	if s.n >= t.free {
		s.until = now.Add(t.pause(s.n))
		s.refused = 0
		tr.set, tr.usedFree = s.until, true
	}
	return tr, 0, false
}

// keep ends an attempt as a failure: it stays counted.
func (tr *try) keep() {
	t := tr.t
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.keys[tr.key]
	if s != tr.s {
		return
	}
	s.running--
	if tr.at.After(s.failedAt) {
		s.failedAt = tr.at
	}
}

// giveBack ends an attempt that turned out well, or that never came to
// what was counted: it is uncounted.
func (tr *try) giveBack() {
	t := tr.t
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.keys[tr.key]
	if s != tr.s {
		return
	}
	s.running--
	s.n--
	switch {
	case s.n <= 0:
		delete(t.keys, tr.key)
	case s.n < t.free:
		s.until = time.Time{}
	case s.until.Equal(tr.set):
		// its wait is the latest one: back to the wait from before it (a
		// wait some later failure set stays)
		s.until = tr.before
	}
}

// pause is how long a key waits after its nth attempt, n >= free.
func (t *throttle) pause(n int) time.Duration {
	if over := n - t.free; over < 30 {
		if d := t.base << over; d > 0 && d < t.limit {
			return d
		}
	}
	return t.limit
}

// since is when a key last did anything: failed, or stopped waiting.
func (s *strikes) since() time.Time {
	if s.until.After(s.failedAt) {
		return s.until
	}
	return s.failedAt
}

func (t *throttle) forgotten(s *strikes, now time.Time) bool {
	return s.running == 0 && now.Sub(s.since()) > t.forget
}

// makeRoom keeps the keys within bounds: past t.tidy the forgotten ones go,
// and past throttleKeys a tenth more — those with the fewest failures, the
// quietest of them first, and none with an attempt under way. Flushing out
// a key that failed often takes as many keys that failed as often.
func (t *throttle) makeRoom(now time.Time) {
	if len(t.keys) < t.tidy {
		return
	}
	for k, s := range t.keys {
		if t.forgotten(s, now) {
			delete(t.keys, k)
		}
	}
	if len(t.keys) >= throttleKeys {
		type entry struct {
			key   string
			n     int
			since time.Time
		}
		all := make([]entry, 0, len(t.keys))
		for k, s := range t.keys {
			if s.running == 0 {
				all = append(all, entry{k, s.n, s.since()})
			}
		}
		slices.SortFunc(all, func(a, b entry) int {
			return cmp.Or(cmp.Compare(a.n, b.n), a.since.Compare(b.since))
		})
		for _, e := range all[:min(max(len(t.keys)/10, 1), len(all))] {
			delete(t.keys, e.key)
		}
	}
	// the next clear-out once a quarter more have come
	t.tidy = min(max(throttleTidy, len(t.keys)+len(t.keys)/4), throttleKeys)
}

// addressKey is what a client address is counted by: an IPv6 network gets
// a whole /64 for a home or an office, so one counts as one.
func addressKey(a netip.Addr) string {
	if a.Is6() && !a.Is4In6() {
		if p, err := a.Prefix(64); err == nil {
			return p.String()
		}
	}
	return a.String()
}

// networkKey is the larger IPv6 network an address is also counted by: one
// /48 is 65,536 /64s, and anyone can have one. "" for IPv4.
func networkKey(a netip.Addr) string {
	if a.Is6() && !a.Is4In6() {
		if p, err := a.Prefix(48); err == nil {
			return p.String()
		}
	}
	return ""
}

// minutes words a wait for a message.
func minutes(d time.Duration) string {
	m := int((d + time.Minute - 1) / time.Minute)
	return plural(m, "минуту", "минуты", "минут")
}

// tooMany answers a request that has to wait.
func (s *Server) tooMany(w http.ResponseWriter, r *http.Request, wait time.Duration, msg string) {
	w.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds())+1))
	s.fail(w, r, http.StatusTooManyRequests, msg+" Попробуйте через "+minutes(wait)+".")
}

// loggedName is a name someone typed, fit for a log line.
func loggedName(name string) string {
	if r := []rune(name); len(r) > 40 {
		name = string(r[:40]) + "…"
	}
	return strconv.Quote(name)
}

// compareHash checks a password against a stored hash. Tests watch it.
var compareHash = bcrypt.CompareHashAndPassword

// dummyHash is checked against when a login names no account, so that the
// answer takes as long as for a real one: how long it took must not tell
// which names exist.
var dummyHash = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("no such account"), bcrypt.DefaultCost)
	return h
})

// guesses counts the wrong current passwords given in each session, in a
// row: at checkTries the session ends, so a session left open on someone
// else's computer cannot be used to find the password out, nor to lock its
// owner out of anything. A check is counted as it begins: a burst sent at
// once gets no more tries than one by one.
type guesses struct {
	mu   sync.Mutex
	keys map[string]*guessCount
}

type guessCount struct {
	wrong, running int
	at             time.Time // the latest check
}

func newGuesses() *guesses { return &guesses{keys: map[string]*guessCount{}} }

// begin starts a check in a session: ok if it may run now, over if the
// session has had all its tries. Neither: other checks still run, and
// could use up the tries.
func (g *guesses) begin(token string, now time.Time) (ok, over bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.keys[token]
	if c == nil {
		c = &guessCount{}
		g.keys[token] = c
	}
	c.at = now
	switch {
	case c.wrong >= checkTries:
		return false, true
	case c.wrong+c.running >= checkTries:
		return false, false
	}
	c.running++
	return true, false
}

// finish ends a check: a right password starts the count over, a wrong one
// adds to it. It says whether the session has had all its tries now.
// cancel ends a check that never came to the password.
func (g *guesses) finish(token string, right bool) (over bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.keys[token]
	if c == nil {
		return false
	}
	c.running--
	if right {
		c.wrong = 0
	} else {
		c.wrong++
	}
	over = c.wrong >= checkTries
	g.drop(token, c)
	return over
}

func (g *guesses) cancel(token string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if c := g.keys[token]; c != nil {
		c.running--
		g.drop(token, c)
	}
}

// drop forgets a session's count when there is nothing to remember. One
// that has had all its tries is kept till tidy, in case ending the session
// failed: it stays ended for checks.
func (g *guesses) drop(token string, c *guessCount) {
	if c.running == 0 && c.wrong == 0 {
		delete(g.keys, token)
	}
}

// tidy forgets the counts of sessions quiet longer than a session lives.
func (g *guesses) tidy(now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for token, c := range g.keys {
		if c.running == 0 && now.Sub(c.at) > sessionTTL {
			delete(g.keys, token)
		}
	}
}
