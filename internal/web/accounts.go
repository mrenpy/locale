package web

import (
	"cmp"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
)

// Accounts on a server open to the internet.
//
// Logging in is the door anyone can knock on, so knocking is bounded: from
// one address, and on one account. Coming in is by invitation: an admin
// hands out a one-time link. The first admin is made on the server itself,
// with "locale adduser -admin", never through the website — on a fresh
// install whoever came first would have been admin.

const (
	minPassword = 8                   // characters
	inviteTTL   = 7 * 24 * time.Hour  // how long an invite link works
	pendingCap  = 20                  // accounts that may wait for approval at once
	pendingKept = 14 * 24 * time.Hour // and for how long
	deviceTTL   = 365 * 24 * time.Hour
	checkTries  = 5              // wrong current passwords in a row that end a session (see guesses)
	resetTTL    = 24 * time.Hour // how long a link to set a new password works
)

// Registration modes, a server setting.
const (
	RegistrationInvite = "invite" // by a link from an admin; the default over HTTPS
	RegistrationOpen   = "open"   // anyone, then an admin lets them in; the default over plain HTTP
	RegistrationClosed = "closed" // accounts are made by admins only
)

// SettingRegistration is where the mode is kept.
const SettingRegistration = "registration"

// ValidUsername says whether a name may be an account's: 3–32 Latin
// letters, digits and _ . -
func ValidUsername(name string) bool { return reUsername.MatchString(name) }

// PasswordProblem says what is wrong with a new password, in the user's
// words, or "" when it will do.
func PasswordProblem(password, username string) string {
	switch {
	case utf8.RuneCountInString(password) < minPassword:
		return fmt.Sprintf("Пароль должен быть не короче %d символов.", minPassword)
	case len(password) > 72:
		return "Пароль слишком длинный: не больше 72 байт — это около 36 русских или 72 латинских букв."
	case strings.EqualFold(password, username):
		return "Пароль не должен совпадать с именем пользователя."
	}
	return ""
}

// Program is how the program is started from its folder in this system's
// shell, for the commands people are told about.
func Program() string {
	if runtime.GOOS == "windows" {
		return `.\locale.exe`
	}
	return "./locale" // a bare "locale" on Linux is the system's own command
}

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

// ---------- known browsers ----------

// A browser an account's password was given in is known to the account: it
// keeps a signed cookie saying so, one for each account it knows. The
// cookie carries the browser's own random name, and its signature covers
// the password's hash and, with codes from an app on, their secret (see
// deviceProof): a new password — on the Account page, or with "locale
// passwd" — and codes turned on, off or moved to a new phone make every
// browser a stranger again.
//
// A known browser goes past the address's and the account's locks — whoever
// holds its mark knew the password — and has a lock of its own, which no
// other browser can run down. So failing on purpose, from anywhere, cannot
// keep people out of their accounts, the admin included.

func (s *Server) deviceCookie(userID int64) string {
	name := "dev-" + strconv.FormatInt(userID, 10)
	if s.secure {
		return "__Host-" + name
	}
	return name
}

// deviceProof is what a browser's mark is signed with besides its name: the
// account's password hash and, once codes were ever turned on, how many
// times they changed and their secret. An account that never had codes
// signs with the hash alone, as before codes existed: the marks made then
// stay good; turning codes on, off or moving them to a new phone makes
// every mark a stranger's.
func deviceProof(passHash string, c db.Codes) string {
	if c.Epoch == 0 && c.Secret == "" {
		return passHash
	}
	return fmt.Sprintf("%s|codes:%d:%s", passHash, c.Epoch, c.Secret)
}

func (s *Server) deviceSig(userID int64, nonce, proof string) string {
	m := hmac.New(sha256.New, s.deviceKey)
	fmt.Fprintf(m, "device:%d:%s:%s", userID, nonce, proof)
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// knownDevice says whether this browser is known to u, and by what name.
// proof is the account's deviceProof.
func (s *Server) knownDevice(r *http.Request, userID int64, proof string) (string, bool) {
	c, err := r.Cookie(s.deviceCookie(userID))
	if err != nil {
		return "", false
	}
	nonce, sig, ok := strings.Cut(c.Value, ".")
	if !ok || len(nonce) != 32 {
		return "", false
	}
	return nonce, hmac.Equal([]byte(sig), []byte(s.deviceSig(userID, nonce, proof)))
}

// markDevice makes this browser known to an account whose deviceProof is
// proof; a browser known already keeps its name.
func (s *Server) markDevice(w http.ResponseWriter, r *http.Request, userID int64, proof string) {
	nonce, known := s.knownDevice(r, userID, proof)
	if !known {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return
		}
		nonce = hex.EncodeToString(b)
	}
	http.SetCookie(w, s.cookie(s.deviceCookie(userID), nonce+"."+s.deviceSig(userID, nonce, proof), int(deviceTTL.Seconds())))
}

// deviceKey is what a known browser's attempts are counted by.
func deviceKey(userID int64, nonce string) string {
	return strconv.FormatInt(userID, 10) + ":" + nonce
}

// loadDeviceKey reads the key device cookies are signed with, making one the
// first time.
func loadDeviceKey(d *db.DB) ([]byte, error) {
	v, err := d.Setting("device_key")
	if err != nil {
		return nil, err
	}
	if key, err := hex.DecodeString(v); err == nil && len(key) == 32 {
		return key, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	return key, d.SetSetting("device_key", hex.EncodeToString(key))
}

// ---------- logging in ----------

// noAdmin says whether the site has no admin yet: then the first one is to
// be made on the server.
func (s *Server) noAdmin() bool {
	n, err := s.db.CountAdmins()
	return err == nil && n == 0
}

func (s *Server) loginForm(w http.ResponseWriter, r *http.Request) {
	if u := s.sessionUser(r); u != nil {
		noteUser(r, u.Username)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.page(w, r, "login", map[string]any{
		"Title":   "Вход",
		"NoAdmin": s.noAdmin(),
		"Mode":    s.registrationMode(),
		"Program": Program(),
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	ip := s.clientIP(r)
	now := time.Now()

	// a name that cannot be an account's names none: nothing to look up,
	// check or count it by
	var u *db.User
	if ValidUsername(username) {
		if found, err := s.db.UserByName(username); err == nil {
			u = found
		}
	}
	nonce, known := "", false
	if u != nil {
		nonce, known = s.knownDevice(r, u.ID, deviceProof(u.PassHash, u.Codes()))
	}
	failed := func() {
		// a known browser's own typos are not someone knocking: fail2ban
		// (README) counts only the lines without it
		if known {
			log.Printf("login failed (known browser): ip=%s user=%s", ip, loggedName(username))
		} else {
			log.Printf("login failed: ip=%s user=%s", ip, loggedName(username))
		}
		s.setFlash(w, "err", "Неверное имя пользователя или пароль.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}

	// what this attempt counts against: a known browser, its own lock; any
	// other, its address's, its network's and the account's
	var tries []*try
	keep := func() {
		for _, tr := range tries {
			tr.keep()
		}
	}
	giveBack := func() {
		for _, tr := range tries {
			tr.giveBack()
		}
	}
	if known {
		tr, wait, _ := s.deviceLogins.take(deviceKey(u.ID, nonce), now)
		if tr == nil {
			s.tooMany(w, r, wait, "Слишком много неверных паролей подряд.")
			return
		}
		tries = append(tries, tr)
	} else {
		tr, wait, _ := s.ipLogins.take(addressKey(ip), now)
		if tr == nil {
			s.tooMany(w, r, wait, "С этого адреса было слишком много неудачных попыток входа.")
			return
		}
		tries = append(tries, tr)
		if key := networkKey(ip); key != "" {
			tr, wait, _ := s.netLogins.take(key, now)
			if tr == nil {
				giveBack() // the network waits already; its addresses are not counted for that
				s.tooMany(w, r, wait, "Из этой сети было слишком много неудачных попыток входа.")
				return
			}
			tries = append(tries, tr)
		}
		if !ValidUsername(username) {
			keep()
			failed()
			return
		}
		tr, wait, _ = s.accountLogins.take(strings.ToLower(username), now)
		if tr == nil {
			keep() // knocking on a locked account still counts against the address
			// logged on every refusal while ipLogins still lets the address
			// through (bounded by ipLogins), so fail2ban sees single-account
			// brute force past accountLogins' first 5 failures
			log.Printf("login refused: ip=%s user=%s: the account waits after failed logins", ip, loggedName(username))
			s.tooMany(w, r, wait, "Вход в этот аккаунт ненадолго закрыт: в него много раз подряд пытались войти с неверным паролем. Из браузера, в котором вы уже входили в этот аккаунт, войти можно и сейчас.")
			return
		}
		tries = append(tries, tr)
	}

	release, ok := s.passwordSlot(w, r)
	if !ok {
		giveBack() // no password was checked
		return
	}
	var err error
	if u != nil {
		err = compareHash([]byte(u.PassHash), []byte(password))
	} else {
		_ = compareHash(dummyHash(), []byte(password)) // as long as for an account that exists
		err = bcrypt.ErrMismatchedHashAndPassword
	}
	release()
	if err != nil {
		keep()
		failed()
		return
	}
	giveBack()
	// with codes from an app, the code comes next (twofactor.go)
	if u.TOTP {
		s.halfLogIn(w, r, u, nonce, known)
		return
	}
	// the session is opened only if the password checked is still the
	// account's: a new one may have been set meanwhile, and ended them all
	switch err := s.startSession(w, u.ID, u.PassHash, ""); {
	case errors.Is(err, db.ErrNeedsCode):
		// codes were turned on while the password was checked: the code
		// next, and the browser a stranger — its mark predates the codes
		s.halfLogIn(w, r, u, "", false)
		return
	case errors.Is(err, db.ErrPasswordChanged):
		s.setFlash(w, "err", "Пароль этого аккаунта только что сменили. Войдите с новым паролем.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		s.fail(w, r, http.StatusInternalServerError, "ошибка сессии: "+err.Error())
		return
	}
	s.markDevice(w, r, u.ID, deviceProof(u.PassHash, u.Codes()))
	browser := "new" // a login from a browser the account has not used with this password
	if known {
		browser = "known"
	}
	s.auditAs(r, u.Username, "logged in", "browser="+browser)
	noteUser(r, u.Username)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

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

// checkPassword checks the password of someone logged in, before a change
// it confirms. It returns the hash the password was checked against, or
// what to tell them; done says the request has been answered already: the
// session ended (see guesses), or the server was too busy to check.
func (s *Server) checkPassword(w http.ResponseWriter, r *http.Request, u *db.User, password string) (hash, problem string, done bool) {
	token := ""
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		token = c.Value
	}
	end := func() {
		_ = s.db.DeleteSession(token)
		http.SetCookie(w, s.cookie(s.sessionCookie(), "", -1))
		log.Printf("session ended: ip=%s user=%s: %d wrong passwords in a row", s.clientIP(r), loggedName(u.Username), checkTries)
		s.setFlash(w, "err", fmt.Sprintf("%d раз подряд неверный текущий пароль — на всякий случай вход завершён. Войдите снова.", checkTries))
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
	ok, over := s.guesses.begin(token, time.Now())
	switch {
	case over:
		end()
		return "", "", true
	case !ok:
		return "", "Предыдущая проверка пароля ещё не закончилась. Попробуйте ещё раз.", false
	}
	release, ok := s.passwordSlot(w, r)
	if !ok {
		s.guesses.cancel(token)
		return "", "", true
	}
	hash, err := s.db.PassHashForUser(u.ID)
	if err == nil {
		err = compareHash([]byte(hash), []byte(password))
	}
	release()
	if err != nil {
		log.Printf("password check failed: ip=%s user=%s", s.clientIP(r), loggedName(u.Username))
		if s.guesses.finish(token, false) {
			end()
			return "", "", true
		}
		return "", "Текущий пароль неверен.", false
	}
	s.guesses.finish(token, true)
	return hash, "", false
}

// ---------- registering ----------

// registrationMode is how people get accounts: the admins' choice, or by
// default by invitation over HTTPS, as on a server on the internet, and
// open over plain HTTP, as at home or in an office.
func (s *Server) registrationMode() string {
	switch v, _ := s.db.Setting(SettingRegistration); v {
	case RegistrationInvite, RegistrationOpen, RegistrationClosed:
		return v
	}
	if s.secure {
		return RegistrationInvite
	}
	return RegistrationOpen
}

// reInviteLink is the address an invite link leads to.
var reInviteLink = regexp.MustCompile(`^/register\?invite=[0-9a-f]{64}$`)

func (s *Server) registerForm(w http.ResponseWriter, r *http.Request) {
	invite := r.URL.Query().Get("invite")
	mode := s.registrationMode()
	usable := mode != RegistrationClosed && s.db.InviteValid(invite)
	if u := s.sessionUser(r); u != nil {
		noteUser(r, u.Username)
		if invite == "" {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		// an invite opened where someone is logged in: it is for a new
		// account, so they are offered to log out and open it again — if
		// there is anything to open
		data := map[string]any{"Title": "Регистрация", "SignedIn": u.Username, "Mode": mode}
		if next := "/register?invite=" + invite; usable && reInviteLink.MatchString(next) {
			data["Next"] = next
		}
		s.page(w, r, "register", data)
		return
	}
	s.page(w, r, "register", map[string]any{
		"Title":       "Регистрация",
		"NoAdmin":     s.noAdmin(),
		"Program":     Program(),
		"Mode":        mode,
		"Invite":      invite,
		"InviteValid": usable,
		"MinPassword": minPassword,
	})
}

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	username := strings.TrimSpace(r.FormValue("username"))
	password := r.FormValue("password")
	invite := r.FormValue("invite")
	back := func(msg string) {
		s.setFlash(w, "err", msg)
		to := "/register"
		if invite != "" {
			to += "?invite=" + url.QueryEscape(invite)
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
	ip := s.clientIP(r)
	mode := s.registrationMode()
	// someone with a working invite was asked by an admin, and is not
	// counted; everyone else, from one address, only so often
	invited := mode != RegistrationClosed && s.db.InviteValid(invite)
	if !invited {
		now := time.Now()
		tr, wait, _ := s.ipRegistrations.take(addressKey(ip), now)
		if tr == nil {
			s.tooMany(w, r, wait, "С этого адреса уже было много попыток регистрации.")
			return
		}
		if key := networkKey(ip); key != "" {
			ntr, nwait, _ := s.netRegistrations.take(key, now)
			if ntr == nil {
				tr.giveBack() // the network waits already; its addresses are not counted for that
				s.tooMany(w, r, nwait, "Из этой сети уже было много попыток регистрации.")
				return
			}
			ntr.keep()
		}
		tr.keep() // every attempt counts, the ones that make an account too
	}

	const deadInvite = "Это приглашение не действует: оно использовано, истекло или ссылка скопирована не целиком. Попросите у админа новое."
	switch {
	case s.noAdmin():
		back("Сначала нужен админ: его создают на сервере командой " + Program() + " adduser -admin ИМЯ.")
		return
	case mode == RegistrationClosed:
		back("Регистрация закрыта: аккаунты создаёт админ.")
		return
	case invite != "" && !invited:
		// someone who came by an invite is told it no longer works, not
		// quietly made to wait for approval instead
		if mode == RegistrationOpen {
			back(deadInvite + " Или подайте обычную заявку — её должен одобрить админ.")
		} else {
			back(deadInvite)
		}
		return
	case mode == RegistrationInvite && !invited:
		back("Регистрация — по приглашениям. Попросите у админа ссылку-приглашение и откройте её.")
		return
	case r.FormValue("website") != "":
		// a field people never see, which bots fill in: they are told nothing
		name := "(not a name)" // what an attacker typed goes in no log line
		if ValidUsername(username) {
			name = loggedName(username)
		}
		log.Printf("registration dropped: ip=%s user=%s: a bot's form", ip, name)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	if !ValidUsername(username) {
		back("Имя пользователя: 3–32 символа, только латинские буквы, цифры и _ . -")
		return
	}
	if problem := PasswordProblem(password, username); problem != "" {
		back(problem)
		return
	}
	const tooMany = "Сейчас слишком много заявок ждут одобрения. Попробуйте позже или попросите у админа приглашение."
	if !invited {
		if n, _ := s.db.CountApplicants(); n >= pendingCap {
			back(tooMany)
			return
		}
	}
	// a taken name is known before the costly hashing, not after
	if _, err := s.db.UserByName(username); err == nil {
		back("Это имя уже занято.")
		return
	}
	release, ok := s.passwordSlot(w, r)
	if !ok {
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	release()
	if err != nil {
		back("Пароль не подходит: " + err.Error())
		return
	}

	var id int64
	detail := "role=pending" // waits for an admin
	if invited {
		// an invite is the admin's word: the account is let in at once
		var used db.Invite
		id, used, err = s.db.CreateInvitedUser(invite, username, string(hash), "translator")
		detail = fmt.Sprintf("role=translator invite=%d from=%s", used.ID, loggedName(used.CreatedBy))
		if errors.Is(err, db.ErrInviteUsed) {
			back("Это приглашение только что использовано. Попросите у админа новое.")
			return
		}
	} else {
		// the cap is checked again as the account is made: requests sent at
		// once all passed the check above
		id, err = s.db.CreateApplicant(username, string(hash), pendingCap)
		if errors.Is(err, db.ErrTooManyApplicants) {
			back(tooMany)
			return
		}
	}
	if err != nil {
		back("Это имя уже занято.")
		return
	}
	s.auditAs(r, username, "registered", detail)
	noteUser(r, username)
	if err := s.startSession(w, id, string(hash), ""); err != nil {
		s.fail(w, r, http.StatusInternalServerError, "ошибка сессии: "+err.Error())
		return
	}
	s.markDevice(w, r, id, deviceProof(string(hash), db.Codes{}))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- the admins' side ----------

// registrationSave sets the registration mode.
func (s *Server) registrationSave(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	mode := r.FormValue("mode")
	switch mode {
	case RegistrationInvite, RegistrationOpen, RegistrationClosed:
	default:
		s.fail(w, r, http.StatusBadRequest, "Неизвестный режим регистрации.")
		return
	}
	was := s.registrationMode()
	if err := s.db.SetSetting(SettingRegistration, mode); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if mode != was {
		s.audit(r, "registration set", "mode=%s was=%s", mode, was)
	}
	s.setFlash(w, "ok", "Регистрация: "+registrationLabel(mode)+".")
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func registrationLabel(mode string) string {
	switch mode {
	case RegistrationInvite:
		return "по приглашениям"
	case RegistrationOpen:
		return "открыта, с одобрением админа"
	}
	return "закрыта"
}

// publicBase is the address links are given out at.
func (s *Server) publicBase(r *http.Request) string {
	if s.publicOrigin != "" {
		return s.publicOrigin
	}
	scheme := "http"
	if s.secure || r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// loopbackHost says whether a Host header names this machine only.
func loopbackHost(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback()
}

// inviteCreate makes an invite and shows its link — once: only its hash is
// kept.
func (s *Server) inviteCreate(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	token, err := newToken()
	var id int64
	if err == nil {
		id, err = s.db.CreateInvite(token, u.ID, inviteTTL)
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "invite made", "invite=%d", id)
	msg := "Приглашение на 7 дней, для одного человека — отправьте ему ссылку. Она показана один раз:"
	if s.publicOrigin == "" && loopbackHost(r.Host) {
		msg = "Приглашение создано, но ссылка ведёт на этот компьютер (" + r.Host + ") и у других не откроется. " +
			"Откройте locale по адресу, который знают коллеги, и создайте приглашение там — или задайте PUBLIC_URL. Ссылка показана один раз:"
	}
	s.setFlashLink(w, "ok", msg, s.publicBase(r)+"/register?invite="+token)
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

func (s *Server) inviteRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Такого приглашения нет.")
		return
	}
	if ok, err := s.db.RevokeInvite(id); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	} else if ok {
		s.audit(r, "invite revoked", "invite=%d", id)
		s.setFlash(w, "ok", "Приглашение отозвано: ссылка больше не действует.")
	} else {
		s.setFlash(w, "err", "Это приглашение уже использовано или истекло.")
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- links to set a new password ----------

// A forgotten password is an admin's to help with: they make a link for the
// account, give it to its owner, and the owner sets a new password through
// it. The link works once, for resetTTL, and a newer one replaces it. Codes
// from an app stay as they were: whoever got hold of the link still needs
// the phone (or a recovery code, or "locale totp-off" on the server).

func (s *Server) resetCreate(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := s.db.UserByID(id)
	if err != nil {
		s.setFlash(w, "err", "Такого пользователя нет.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	// one's own password is changed with the old one, on the account page: a
	// link would let a session someone took over shut its owner out
	if target.ID == u.ID {
		s.setFlash(w, "err", "Свой пароль меняют на странице «Аккаунт», с нынешним паролем.")
		http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
		return
	}
	token, err := newToken()
	if err == nil {
		_, err = s.db.CreateReset(token, target.ID, u.ID, resetTTL)
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "reset link made", "account=%s", loggedName(target.Username))
	msg := fmt.Sprintf("Ссылка, по которой %s задаст новый пароль: на сутки, один раз; прежняя ссылка для этого аккаунта больше не действует. Отправьте ссылку владельцу аккаунта — она показана один раз:", target.Username)
	if s.publicOrigin == "" && loopbackHost(r.Host) {
		msg = "Ссылка создана, но ведёт на этот компьютер (" + r.Host + ") и у других не откроется. " +
			"Откройте locale по адресу, который знают коллеги, и создайте ссылку там — или задайте PUBLIC_URL. Ссылка показана один раз:"
	}
	s.setFlashLink(w, "ok", msg, s.publicBase(r)+resetURL(token))
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// resetURL is the address of the link with this key. The key travels in
// the query: the access log leaves queries out, and Caddy's error log cuts
// "key" out (deploy/linux/Caddyfile).
func resetURL(key string) string { return "/reset?key=" + url.QueryEscape(key) }

func (s *Server) resetForm(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("key")
	u, err := s.db.ResetUser(key)
	if err != nil && !errors.Is(err, db.ErrResetUsed) {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	data := map[string]any{"Title": "Новый пароль", "MinPassword": minPassword}
	if u != nil {
		data["Name"], data["Key"] = u.Username, key
	}
	s.page(w, r, "reset", data)
}

func (s *Server) resetSave(w http.ResponseWriter, r *http.Request) {
	key := r.FormValue("key")
	password := r.FormValue("password")
	u, err := s.db.ResetUser(key)
	if errors.Is(err, db.ErrResetUsed) {
		s.setFlash(w, "err", "Ссылка уже не действует: её использовали, срок вышел или её заменили новой. Попросите админа сделать новую.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	} else if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if problem := PasswordProblem(password, u.Username); problem != "" {
		s.setFlash(w, "err", problem)
		http.Redirect(w, r, resetURL(key), http.StatusSeeOther)
		return
	}
	release, ok := s.passwordSlot(w, r)
	if !ok {
		return
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	release()
	if err != nil {
		s.setFlash(w, "err", "Новый пароль слишком длинный.")
		http.Redirect(w, r, resetURL(key), http.StatusSeeOther)
		return
	}
	// the password, the link used up and every session ended, at once: a
	// second request with the same link finds it used
	u, err = s.db.UseReset(key, string(hash))
	if errors.Is(err, db.ErrResetUsed) {
		s.setFlash(w, "err", "Ссылка уже не действует: по ней только что задали пароль.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	} else if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.auditAs(r, u.Username, "password reset", "")
	s.setFlash(w, "ok", "Пароль изменён, все прежние входы завершены. Войдите с новым паролем.")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// StartHousekeeping makes the server clear out, once an hour, the requests
// to be let in that nobody answered for two weeks, and the invites that ran
// out. Accounts an admin set to wait are theirs to keep.
func (s *Server) StartHousekeeping() {
	s.background("housekeeping", func() {
		tick := time.NewTicker(time.Hour)
		defer tick.Stop()
		for {
			if n, err := s.db.DeleteStaleApplicants(pendingKept); err != nil {
				log.Printf("housekeeping: %v", err)
			} else if n > 0 {
				log.Printf("housekeeping: %s asked to be let in over two weeks ago, nobody answered; removed",
					plural(n, "account", "accounts", "accounts"))
			}
			_, _ = s.db.OpenInvites() // forgets the ones that ran out
			_ = s.db.DeleteOldResets()
			_ = s.db.DeleteOldUsage()
			s.db.DeleteExpiredSessions()
			now := time.Now()
			s.tidyUploads(now)
			s.guesses.tidy(now)
			s.halfLogins.tidy(now)
			s.setup.tidy(now)
			select {
			case <-s.stop:
				return
			case <-tick.C:
			}
		}
	})
}
