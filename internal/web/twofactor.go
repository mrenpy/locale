package web

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"

	"locale/internal/db"
	"locale/internal/totp"
)

// A second step of logging in, and the password asked again.
//
// An account may log in with a code from an authenticator app as well as
// its password; an admin of a server on the internet — over HTTPS — must,
// and is sent to turn codes on before anything else (requireAuth). The
// password comes first, as ever (see login): once it is right, the browser
// is half logged in — a mark kept in memory for loginCodeTTL — and is asked
// for the code. A recovery code, made when codes were turned on, does in
// place of one when the phone is lost; "locale totp-off" on the server takes
// codes away from an account altogether.
//
// Some actions ask for the password again unless it was given in this
// session within confirmFor: downloading a copy of the database (every
// account's password hash is in it), changing attachments (they run in the
// game), changing roles, deleting accounts and projects. Someone at a
// computer left logged in, or with a stolen session, gets no further.

const (
	loginCodeTTL   = 5 * time.Minute  // how long a half login waits for its code
	loginCodeTries = 5                // wrong codes before the password is asked again
	confirmFor     = 10 * time.Minute // how long the password given again lasts
	halfLoginsMax  = 10000            // half logins kept at once; each took a right password
)

// codeClock is the time codes are checked at. Tests move it on: a code
// works once, and the next one comes half a minute later.
var codeClock = time.Now

func (s *Server) loginCookie() string {
	if s.secure {
		return "__Host-login"
	}
	return "login"
}

// mustUseCodes says whether u has to log in with codes: an admin, over HTTPS.
func (s *Server) mustUseCodes(u *db.User) bool { return s.secure && u.Role == "admin" }

// ---------- half logins ----------

// A halfLogin is a browser that gave an account's password and is to give
// a code next.
type halfLogin struct {
	userID   int64
	name     string
	passHash string // the password checked: a new one meanwhile ends it (see startSession)
	nonce    string // the browser's name, if it is known to the account
	known    bool
	at       time.Time
	wrong    int
}

type halfLogins struct {
	mu sync.Mutex
	m  map[string]*halfLogin
}

func newHalfLogins() *halfLogins { return &halfLogins{m: map[string]*halfLogin{}} }

// add keeps a half login and returns the token its browser holds.
func (h *halfLogins) add(hl *halfLogin) (string, error) {
	token, err := newToken()
	if err != nil {
		return "", err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.m) >= halfLoginsMax {
		h.tidyLocked(hl.at)
		for k := range h.m { // still full: the oldest few go, whichever they are
			if len(h.m) < halfLoginsMax {
				break
			}
			delete(h.m, k)
		}
	}
	h.m[token] = hl
	return token, nil
}

// get returns the half login a token names, if it has not run out.
func (h *halfLogins) get(token string, now time.Time) *halfLogin {
	h.mu.Lock()
	defer h.mu.Unlock()
	hl := h.m[token]
	if hl == nil {
		return nil
	}
	if now.Sub(hl.at) > loginCodeTTL {
		delete(h.m, token)
		return nil
	}
	c := *hl
	return &c
}

// fail counts a wrong code; at loginCodeTries the half login is over, and
// fail says so.
func (h *halfLogins) fail(token string) (over bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	hl := h.m[token]
	if hl == nil {
		return true
	}
	hl.wrong++
	if hl.wrong >= loginCodeTries {
		delete(h.m, token)
		return true
	}
	return false
}

func (h *halfLogins) drop(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.m, token)
}

func (h *halfLogins) tidy(now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tidyLocked(now)
}

func (h *halfLogins) tidyLocked(now time.Time) {
	for k, hl := range h.m {
		if now.Sub(hl.at) > loginCodeTTL {
			delete(h.m, k)
		}
	}
}

// halfLogIn makes this browser half logged in to u, whose password it just
// gave right, and sends it for the code.
func (s *Server) halfLogIn(w http.ResponseWriter, r *http.Request, u *db.User, nonce string, known bool) {
	token, err := s.halfLogins.add(&halfLogin{userID: u.ID, name: u.Username, passHash: u.PassHash, nonce: nonce, known: known, at: time.Now()})
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, "ошибка сессии: "+err.Error())
		return
	}
	http.SetCookie(w, s.cookie(s.loginCookie(), token, int(loginCodeTTL.Seconds())))
	http.Redirect(w, r, "/login/code", http.StatusSeeOther)
}

// halfLoginOf returns the half login of this browser and its token, or nil.
func (s *Server) halfLoginOf(r *http.Request) (string, *halfLogin) {
	c, err := r.Cookie(s.loginCookie())
	if err != nil || c.Value == "" {
		return "", nil
	}
	return c.Value, s.halfLogins.get(c.Value, time.Now())
}

func (s *Server) loginCodeForm(w http.ResponseWriter, r *http.Request) {
	if u := s.sessionUser(r); u != nil {
		noteUser(r, u.Username)
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	token, hl := s.halfLoginOf(r)
	if hl == nil {
		s.setFlash(w, "err", "Время на ввод кода вышло. Войдите снова.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	// codes turned off meanwhile: there is no code to ask for
	if codes, err := s.db.Codes(hl.userID); err == nil && codes.Secret == "" {
		s.codesChanged(w, r, token)
		return
	}
	s.page(w, r, "login_code", map[string]any{"Title": "Код для входа", "Name": hl.name})
}

// codesChanged answers a code step whose account's codes changed since the
// password was given: it is over, and nothing is held against anyone — the
// code may well have been right.
func (s *Server) codesChanged(w http.ResponseWriter, r *http.Request, token string) {
	s.halfLogins.drop(token)
	http.SetCookie(w, s.cookie(s.loginCookie(), "", -1))
	s.setFlash(w, "err", "Вход с кодом этого аккаунта только что изменили. Войдите снова.")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Server) loginCode(w http.ResponseWriter, r *http.Request) {
	token, hl := s.halfLoginOf(r)
	if hl == nil {
		http.SetCookie(w, s.cookie(s.loginCookie(), "", -1))
		s.setFlash(w, "err", "Время на ввод кода вышло. Войдите снова.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	ip := s.clientIP(r)
	// wrong codes are counted for the account — or, from a browser known to
	// it, for that browser alone: someone who has the password and fails on
	// purpose cannot keep the owner out (see knownDevice)
	key := codeKey(hl.userID)
	if hl.known {
		key = deviceKey(hl.userID, hl.nonce)
	}
	tr, wait, first := s.codeLogins.take(key, time.Now())
	if tr == nil {
		if first {
			log.Printf("login refused: ip=%s user=%s: the account waits after wrong codes", ip, loggedName(hl.name))
		}
		s.tooMany(w, r, wait, "Слишком много неверных кодов подряд.")
		return
	}
	how, codes, ok, err := s.secondStep(hl.userID, r.FormValue("code"))
	if err != nil {
		tr.giveBack()
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if codes.Secret == "" { // turned off since the password: no wrong code
		tr.giveBack()
		s.codesChanged(w, r, token)
		return
	}
	if !ok {
		tr.keep()
		// read by fail2ban (README) as any failed login: whoever got here has
		// the password
		if hl.known {
			log.Printf("login failed (known browser): ip=%s user=%s: wrong code", ip, loggedName(hl.name))
		} else {
			log.Printf("login failed: ip=%s user=%s: wrong code", ip, loggedName(hl.name))
		}
		if s.halfLogins.fail(token) {
			http.SetCookie(w, s.cookie(s.loginCookie(), "", -1))
			s.setFlash(w, "err", "Слишком много неверных кодов. Войдите снова.")
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		s.setFlash(w, "err", "Код не подошёл. Введите новый код из приложения или код восстановления.")
		http.Redirect(w, r, "/login/code", http.StatusSeeOther)
		return
	}
	tr.giveBack()
	s.halfLogins.drop(token)
	http.SetCookie(w, s.cookie(s.loginCookie(), "", -1))
	// the session opens only while the code's secret is the account's: a
	// new phone meanwhile ends it, as it ends every other session
	switch err := s.startSession(w, hl.userID, hl.passHash, codes.Secret); {
	case errors.Is(err, db.ErrNeedsCode):
		s.codesChanged(w, r, token)
		return
	case errors.Is(err, db.ErrPasswordChanged):
		s.setFlash(w, "err", "Пароль этого аккаунта только что сменили. Войдите с новым паролем.")
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case err != nil:
		s.fail(w, r, http.StatusInternalServerError, "ошибка сессии: "+err.Error())
		return
	}
	// known from now on, by the codes it gave too (see deviceProof)
	s.markDevice(w, r, hl.userID, deviceProof(hl.passHash, codes))
	browser := "new"
	if hl.known {
		browser = "known"
	}
	s.auditAs(r, hl.name, "logged in", "browser="+browser+" code="+how)
	noteUser(r, hl.name)
	if how == "recovery" {
		left, _ := s.db.RecoveryCodesLeft(hl.userID)
		msg := fmt.Sprintf("Вы вошли по коду восстановления, он больше не действует. Кодов восстановления осталось: %d. "+
			"Если телефон потерян, подключите новый на странице «Аккаунт → Вход с кодом» — с одним из оставшихся кодов.", left)
		if left == 0 {
			msg = "Вы вошли по последнему коду восстановления. Если телефон с приложением у вас, сделайте новые коды на странице «Аккаунт → Вход с кодом». " +
				"Если телефон потерян, подключить новый уже нечем: попросите того, у кого есть доступ к серверу, выключить вам вход с кодом командой totp-off."
		}
		s.setFlash(w, "err", msg)
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// secondStep checks what someone typed as their second step: a code from
// the app — taken once, see db.TakeTOTPStep — or a recovery code, which then
// works no more. how is "app" or "recovery"; codes are the account's codes
// it was checked against.
func (s *Server) secondStep(userID int64, given string) (how string, codes db.Codes, ok bool, err error) {
	codes, err = s.db.Codes(userID)
	if err != nil || codes.Secret == "" {
		return "app", codes, false, err
	}
	if totp.LooksLikeCode(given) {
		step, ok := totp.Check(codes.Secret, strings.ReplaceAll(strings.TrimSpace(given), " ", ""), codeClock(), codes.Step)
		if !ok {
			return "app", codes, false, nil
		}
		took, err := s.db.TakeTOTPStep(userID, codes.Secret, step)
		return "app", codes, took, err
	}
	if strings.TrimSpace(given) == "" {
		return "recovery", codes, false, nil
	}
	used, err := s.db.UseRecoveryCode(userID, totp.HashRecovery(given))
	return "recovery", codes, used, err
}

// checkCode checks the code from the app, or a recovery code, of someone
// logged in, before a change it confirms. Wrong ones are counted for the
// session, as wrong codes at the login are for a browser: someone failing
// on purpose elsewhere cannot keep the owner from a new phone, and a stolen
// session gets a few tries, then waits. It returns what to tell them; done
// says the request has been answered already.
func (s *Server) checkCode(w http.ResponseWriter, r *http.Request, u *db.User, given string) (problem string, done bool) {
	tr, wait, _ := s.codeLogins.take("session:"+s.sessionToken(r), time.Now())
	if tr == nil {
		s.tooMany(w, r, wait, "Слишком много неверных кодов подряд.")
		return "", true
	}
	_, _, ok, err := s.secondStep(u.ID, given)
	if err != nil {
		tr.giveBack()
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return "", true
	}
	if !ok {
		tr.keep()
		log.Printf("code check failed: ip=%s user=%s", s.clientIP(r), loggedName(u.Username))
		return "Код не подошёл: нужен новый код из приложения или неиспользованный код восстановления.", false
	}
	tr.giveBack()
	return "", false
}

// codeKey is what an account's wrong codes are counted by.
func codeKey(userID int64) string { return "account:" + strconv.FormatInt(userID, 10) }

// ---------- codes on the account page ----------

// qrRun is a run of dark squares in a row of a QR code, drawn as one
// rectangle.
type qrRun struct{ X, Y, W int }

// qrCode draws text as a QR code: its size in squares and the dark runs.
func qrCode(text string) (int, []qrRun, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return 0, nil, err
	}
	var runs []qrRun
	for y := 0; y < c.Size; y++ {
		for x := 0; x < c.Size; x++ {
			if !c.Black(x, y) {
				continue
			}
			start := x
			for x+1 < c.Size && c.Black(x+1, y) {
				x++
			}
			runs = append(runs, qrRun{start, y, x - start + 1})
		}
	}
	return c.Size, runs, nil
}

// issuer is how an authenticator app names this site: by its host, so that
// codes of two servers are told apart.
func (s *Server) issuer(r *http.Request) string {
	host := r.Host
	if s.publicOrigin != "" {
		if u, err := url.Parse(s.publicOrigin); err == nil {
			host = u.Host
		}
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// the app's label is "issuer:account": no colon may be in the issuer
	host = strings.NewReplacer(":", "", "[", "", "]", "").Replace(host)
	if host == "" {
		return "locale"
	}
	return "locale (" + host + ")"
}

// setupSecrets keeps the secret a session's «Вход с кодом» page shows until
// codes are turned on with it, for setupFor after the page was last shown:
// the page shown again — after a mistyped code, a click elsewhere, a
// phone's browser reloading the tab — shows the same QR code, the one the
// app has taken. The secret never comes from the browser.
type setupSecrets struct {
	mu sync.Mutex
	m  map[string]setupSecret
}

type setupSecret struct {
	secret string
	at     time.Time
}

const setupFor = time.Hour // how long a secret waits, since the page was last shown

func newSetupSecrets() *setupSecrets { return &setupSecrets{m: map[string]setupSecret{}} }

// show returns the secret the session's page shows, a new one if it has
// none yet.
func (st *setupSecrets) show(token string, now time.Time) (string, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s, ok := st.m[token]; ok && now.Sub(s.at) < setupFor {
		st.m[token] = setupSecret{s.secret, now}
		return s.secret, nil
	}
	secret, err := totp.NewSecret()
	if err != nil {
		return "", err
	}
	st.m[token] = setupSecret{secret, now}
	return secret, nil
}

// shown is the secret the session's page showed, "" if none or too long ago.
func (st *setupSecrets) shown(token string, now time.Time) string {
	st.mu.Lock()
	defer st.mu.Unlock()
	if s, ok := st.m[token]; ok && now.Sub(s.at) < setupFor {
		return s.secret
	}
	return ""
}

func (st *setupSecrets) drop(token string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.m, token)
}

func (st *setupSecrets) tidy(now time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	for k, s := range st.m {
		if now.Sub(s.at) >= setupFor {
			delete(st.m, k)
		}
	}
}

// sessionToken is the token of the session a request came with, or "".
func (s *Server) sessionToken(r *http.Request) string {
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		return c.Value
	}
	return ""
}

func (s *Server) totpPage(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	// the secret for turning codes on or for a new phone: kept with the
	// account only once a code from it shows the app has it
	secret, err := s.setup.show(s.sessionToken(r), time.Now())
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	uri := totp.URI(s.issuer(r), u.Username, secret)
	size, runs, err := qrCode(uri)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	var spaced []string
	for i := 0; i < len(secret); i += 4 {
		spaced = append(spaced, secret[i:min(i+4, len(secret))])
	}
	left := 0
	if u.TOTP {
		left, _ = s.db.RecoveryCodesLeft(u.ID)
	}
	s.page(w, r, "account_totp", map[string]any{
		"Title":   "Вход с кодом",
		"Section": "account",
		"On":      u.TOTP,
		"Must":    s.mustUseCodes(u),
		"Left":    left,
		"Spaced":  strings.Join(spaced, " "),
		"QRSize":  size,
		"QRRuns":  runs,
	})
}

func (s *Server) totpSave(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	back := func(kind, msg string) {
		s.setFlash(w, kind, msg)
		http.Redirect(w, r, "/account/totp", http.StatusSeeOther)
	}
	do := r.FormValue("do")
	switch {
	case do != "on" && do != "replace" && do != "off" && do != "codes":
		back("err", "Неизвестное действие.")
		return
	case do == "on" && u.TOTP:
		back("err", "Вход с кодом уже включён.")
		return
	case do != "on" && !u.TOTP:
		back("err", "Вход с кодом выключен.")
		return
	case do == "off" && s.mustUseCodes(u):
		back("err", "Админам на этом сервере вход с кодом обязателен, выключить его нельзя. Новый телефон можно подключить здесь же.")
		return
	}
	token := s.sessionToken(r)
	// on, or a new phone: first the code from the new secret — it costs
	// nothing, and a mistyped one must not use up the password check or the
	// old phone's code
	var secret string
	var step int64
	if do == "on" || do == "replace" {
		if secret = s.setup.shown(token, time.Now()); secret == "" {
			back("err", "Страница устарела: QR-код на ней теперь другой. Удалите в приложении запись, добавленную только что, и отсканируйте новый код.")
			return
		}
		var ok bool
		if step, ok = totp.Check(secret, strings.ReplaceAll(r.FormValue("new_code"), " ", ""), codeClock(), 0); !ok {
			back("err", "Код из приложения не подошёл. Введите код, который приложение показывает сейчас, и проверьте, что время на телефоне точное. "+
				"Если QR-код сканировали давно или до перезапуска сервера, удалите ту запись в приложении и отсканируйте код с этой страницы.")
			return
		}
	}
	// the password, counted as on the Account page (see checkPassword)
	checked, problem, done := s.checkPassword(w, r, u, r.FormValue("password"))
	if done {
		return
	} else if problem != "" {
		back("err", problem)
		return
	}
	// a code that is on: from the app, or a recovery code
	if do != "on" {
		if problem, done := s.checkCode(w, r, u, r.FormValue("code")); done {
			return
		} else if problem != "" {
			back("err", problem)
			return
		}
	}
	_ = s.db.ConfirmSession(token, time.Now()) // the password was given
	switch do {
	case "off":
		if _, err := s.db.ClearTOTP(u.ID); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		// every browser is a stranger now (see deviceProof); this one stays known
		codes, _ := s.db.Codes(u.ID)
		s.markDevice(w, r, u.ID, deviceProof(checked, codes))
		s.audit(r, "totp off", "")
		back("ok", "Вход с кодом выключен, коды восстановления больше не действуют.")
		return
	case "codes":
		codes, hashes, err := recoveryCodes()
		if err == nil {
			err = s.db.SetRecoveryCodes(u.ID, hashes)
		}
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.audit(r, "recovery codes renewed", "")
		s.setFlashLink(w, "ok", "Новые коды восстановления — прежние больше не действуют. Сохраните их: каждый действует один раз, и больше их не покажут.", strings.Join(codes, "  "))
		http.Redirect(w, r, "/account/totp", http.StatusSeeOther)
		return
	}
	codes, hashes, err := recoveryCodes()
	if err == nil {
		err = s.db.SetTOTP(u.ID, secret, step, hashes)
	}
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.setup.drop(token)
	// a session opened before, with the password alone, must not outlive
	// it, and every browser is a stranger now (see deviceProof) but this one
	if err := s.db.EndOtherSessions(u.ID, token); err != nil {
		log.Printf("account %s: ending other sessions: %v", u.Username, err)
	}
	now, _ := s.db.Codes(u.ID)
	s.markDevice(w, r, u.ID, deviceProof(checked, now))
	event, msg := "totp on", "Вход с кодом включён, вход на других устройствах завершён."
	if do == "replace" {
		event, msg = "totp replaced", "Новый телефон подключён, прежний больше не подходит. Вход на других устройствах завершён."
	}
	s.audit(r, event, "")
	s.setFlashLink(w, "ok", msg+" Сохраните коды восстановления — они нужны, если телефон потеряется. Каждый действует один раз, и больше их не покажут.", strings.Join(codes, "  "))
	http.Redirect(w, r, "/account/totp", http.StatusSeeOther)
}

// recoveryCodes makes new recovery codes, and their hashes to keep.
func recoveryCodes() (codes, hashes []string, err error) {
	codes, err = totp.NewRecoveryCodes()
	for _, c := range codes {
		hashes = append(hashes, totp.HashRecovery(c))
	}
	return codes, hashes, err
}

// ---------- the password again ----------

// isConfirmed says whether the password was given in this session within
// confirmFor: at login, or again.
func (s *Server) isConfirmed(r *http.Request) bool {
	c, err := r.Cookie(s.sessionCookie())
	if err != nil {
		return false
	}
	at, err := s.db.ConfirmedAt(c.Value)
	return err == nil && time.Since(at) < confirmFor
}

// confirmed says whether an action that asks for the password again may go
// on. If not, it sends the browser to give it and then back to back, the
// page the action is on, to make it again — a download too: sent straight
// to it, the browser would stay on the password page. Then the request has
// been answered.
func (s *Server) confirmed(w http.ResponseWriter, r *http.Request, back string) bool {
	if s.isConfirmed(r) {
		return true
	}
	http.Redirect(w, r, confirmURL(back, true), http.StatusSeeOther)
	return false
}

// confirmURL is the page that asks for the password again, then goes to
// next; again says the action is to be made again after it.
func confirmURL(next string, again bool) string {
	v := url.Values{"next": {next}}
	if again {
		v.Set("again", "1")
	}
	return "/account/confirm?" + v.Encode()
}

// localPath is next if it is a path of this site, "/" otherwise: a link
// someone sent must not lead elsewhere once the password is given.
func localPath(next string) string {
	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil || !strings.HasPrefix(next, "/") ||
		strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	return next
}

func (s *Server) confirmPage(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "account_confirm", map[string]any{
		"Title":   "Подтвердите пароль",
		"Section": "account",
		"Next":    localPath(r.URL.Query().Get("next")),
		"Again":   r.URL.Query().Get("again") != "",
		"Minutes": int(confirmFor / time.Minute),
	})
}

func (s *Server) confirmSave(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	next := localPath(r.FormValue("next"))
	again := r.FormValue("again") != ""
	if _, problem, done := s.checkPassword(w, r, u, r.FormValue("password")); done {
		return
	} else if problem != "" {
		s.setFlash(w, "err", problem)
		http.Redirect(w, r, confirmURL(next, again), http.StatusSeeOther)
		return
	}
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		if err := s.db.ConfirmSession(c.Value, time.Now()); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}
	if again {
		s.setFlash(w, "ok", "Пароль подтверждён на "+plural(int(confirmFor/time.Minute), "минуту", "минуты", "минут")+". Повторите действие.")
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}
