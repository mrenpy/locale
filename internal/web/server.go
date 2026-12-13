// Package web contains the HTTP handlers and UI for the localization tool.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"embed"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/qa"
)

//go:embed all:static
var staticFS embed.FS

//go:embed all:templates
var templatesFS embed.FS

const (
	sessionTTL   = 30 * 24 * time.Hour
	perPage      = 50
	contextLines = 3

	// what a language model is shown around the line it translates
	llmLinesBefore    = 6
	llmLinesAfter     = 3
	llmTimeout        = 2 * time.Minute
	llmConcurrent     = 4               // requests to the model running at once
	fileLLMConcurrent = 2               // at most half of llmConcurrent for background file runs
	suggestSlotWait   = 3 * time.Second // how long an editor suggestion waits for a busy slot

	historyShown = 30 // versions of a translation listed in the editor

	// how alike, in percent, an obsolete string must be to count as an
	// earlier wording of the line being translated
	similarMinScore = 60

	glossaryBlankRows = 5   // empty rows for new terms on the context page
	replaceShown      = 200 // translations listed in a search-and-replace preview

	backupEvery      = 23 * time.Hour  // a copy is due once the newest is older than this
	backupCheck      = time.Hour       // how often that is looked at
	backupBeforeBulk = 5 * time.Minute // an overwriting import first makes a copy, unless one is this fresh
)

type Server struct {
	db      *db.DB
	tmpls   map[string]*template.Template
	dataDir string
	version string // the release the program was built as, "dev" from source

	llm          llm.Suggester // nil: machine suggestions are off
	llmSlots     chan struct{} // limits concurrent requests to the model
	fileLLMSlots chan struct{} // caps background file runs so editor suggestions keep room
	suggestWait  time.Duration // brief wait for a slot in stringSuggest

	backupDir  string
	backupKeep int // days of copies to keep (db.Backup); 0: automatic copies are off
	backupMu   sync.Mutex
	blobMu     sync.Mutex // serializes files/<sha256> placement/removal with DB attachment refs

	// passwords being checked or hashed, at most one per processor (limits.go)
	hashSlots chan struct{}
	hashWait  time.Duration

	healthWait time.Duration // how long /healthz waits for the database (watch.go)

	// what runs on its own, stopped and waited for by Close
	stop       chan struct{}
	stopCtx    context.Context
	stopCancel context.CancelFunc
	closeOnce  sync.Once
	bg         sync.WaitGroup

	// every request in the log, with who made it (watch.go)
	accessLog bool

	// how the server is reached (network.go)
	secure         bool // over HTTPS
	publicOrigin   string
	trustedProxies []netip.Prefix
	crossOrigin    *http.CrossOriginProtection

	// knocking at the door (accounts.go)
	ipLogins, netLogins, accountLogins, deviceLogins *throttle
	ipRegistrations, netRegistrations                *throttle
	guesses                                          *guesses
	deviceKey                                        []byte

	// the second step of logging in (twofactor.go)
	halfLogins *halfLogins
	codeLogins *throttle
	setup      *setupSecrets

	// runs of the model: fileJobs for single-file translation (translate.go),
	// runJobs for persistent project/review runs (runs.go)
	jobsMu            sync.Mutex
	fileJobs          map[jobKey]*fileJob
	runJobs           map[jobKey]*runJob
	batchLines        int
	contextTokens     int
	reviewABatchLines int
	reviewBBatchLines int
	jobPause          time.Duration
	jobWaits          []time.Duration
}

// New builds the server. suggester may be nil: the editor then has no
// machine suggestions.
func New(database *db.DB, dataDir string, suggester llm.Suggester) (*Server, error) {
	ver, err := assetVersion()
	if err != nil {
		return nil, err
	}
	funcs := template.FuncMap{
		"trunc": func(s string, n int) string {
			r := []rune(s)
			if len(r) <= n {
				return s
			}
			return string(r[:n]) + "…"
		},
		"add":    func(a, b int) int { return a + b },
		"hl":     highlight,
		"asset":  func(name string) string { return "/static/" + name + "?v=" + ver },
		"status": statusLabel,
		"role":   roleLabel,
		"plural": plural,
		// a share of the whole in percent; a few strings out of thousands are
		// "<1%", not the "0%" that would say there are none
		"share": func(percent, count int) string {
			if percent == 0 && count > 0 {
				return "<1%"
			}
			return strconv.Itoa(percent) + "%"
		},
		// stored timestamps are UTC "YYYY-MM-DD HH:MM:SS"; app.js shows them in local time
		"isotime": func(s string) string { return strings.Replace(s, " ", "T", 1) + "Z" },
		"initial": func(s string) string {
			for _, r := range s {
				return strings.ToUpper(string(r))
			}
			return "?"
		},
	}

	pages, err := fs.ReadDir(templatesFS, "templates")
	if err != nil {
		return nil, err
	}
	tmpls := map[string]*template.Template{}
	for _, p := range pages {
		if p.IsDir() || p.Name() == "base.html" {
			continue
		}
		name := strings.TrimSuffix(p.Name(), ".html")
		t := template.New("base").Funcs(funcs)
		if _, err := t.ParseFS(templatesFS, "templates/base.html", "templates/"+p.Name()); err != nil {
			return nil, fmt.Errorf("parse %s: %w", p.Name(), err)
		}
		tmpls[name] = t
	}
	stopCtx, stopCancel := context.WithCancel(context.Background())
	s := &Server{
		db: database, tmpls: tmpls, dataDir: dataDir,
		llm: suggester, llmSlots: make(chan struct{}, llmConcurrent),
		fileLLMSlots: make(chan struct{}, fileLLMConcurrent),
		suggestWait:  suggestSlotWait,
		backupDir:    filepath.Join(dataDir, "backups"),
		hashSlots:    make(chan struct{}, hashSlotCount()), hashWait: hashWait,
		healthWait:        healthWait,
		stop:              make(chan struct{}),
		stopCtx:           stopCtx,
		stopCancel:        stopCancel,
		crossOrigin:       http.NewCrossOriginProtection(),
		fileJobs:          map[jobKey]*fileJob{},
		runJobs:           map[jobKey]*runJob{},
		batchLines:        fileBatchLines,
		contextTokens:     fileContextTokens,
		reviewABatchLines: reviewABatchLinesDef,
		reviewBBatchLines: reviewBBatchLinesDef,
		jobPause:          filePause,
		jobWaits:          fileWaits,
	}
	s.crossOrigin.SetDenyHandler(http.HandlerFunc(s.crossSiteDenied))
	// failed logins: an address may fail 20 times, an IPv6 /48 200, an
	// account 5, and each browser known to an account 5; then they wait,
	// longer each time, and are forgotten after a day without failing. A
	// session ends at the 5th wrong current password in a row (guesses).
	// Attempts to register: 10 from an address.
	s.ipLogins = newThrottle(20, time.Minute, time.Hour, 24*time.Hour)
	s.netLogins = newThrottle(200, time.Minute, time.Hour, 24*time.Hour)
	s.accountLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	s.deviceLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	s.guesses = newGuesses()
	s.ipRegistrations = newThrottle(10, 10*time.Minute, 6*time.Hour, 24*time.Hour)
	s.netRegistrations = newThrottle(50, 10*time.Minute, 6*time.Hour, 24*time.Hour)
	// wrong codes from an app: 5 for an account, or for a browser known to
	// it, then waits as for passwords
	s.halfLogins = newHalfLogins()
	s.setup = newSetupSecrets()
	s.codeLogins = newThrottle(5, 30*time.Second, 15*time.Minute, 24*time.Hour)
	if s.deviceKey, err = loadDeviceKey(database); err != nil {
		return nil, fmt.Errorf("device key: %w", err)
	}
	if n, err := database.MarkOrphanedRuns(); err != nil {
		return nil, fmt.Errorf("orphaned runs: %w", err)
	} else if n > 0 {
		log.Printf("llm runs: paused %d interrupted run(s) from previous start", n)
	}
	return s, nil
}

// SetVersion says which release the program is, for the Server page.
func (s *Server) SetVersion(v string) { s.version = v }

// StartBackups makes the server keep copies of the database next to it, in
// backups/: one right away if the newest is older than a day, then about one
// a day. Kept are the newest few and one for each of the last keep days
// (db.Backup). With keep <= 0 no copies are made on their own; an admin can
// still make one from the Server page, and then none is removed.
func (s *Server) StartBackups(keep int) {
	if keep <= 0 {
		return
	}
	s.backupKeep = keep
	s.background("backup", func() {
		tick := time.NewTicker(backupCheck)
		defer tick.Stop()
		for {
			s.backupIfOlderCtx(s.stopCtx, backupEvery)
			select {
			case <-s.stop:
				return
			case <-tick.C:
			}
		}
	})
}

// backupIfOlder makes a copy unless the newest one is younger than age. A
// failure is logged here and returned for those who must not go on without
// a copy; the rest carry on.
func (s *Server) backupIfOlder(age time.Duration) error {
	return s.backupIfOlderCtx(s.stopCtx, age)
}

func (s *Server) backupIfOlderCtx(ctx context.Context, age time.Duration) error {
	s.backupMu.Lock()
	defer s.backupMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	list, err := db.ListBackups(s.backupDir)
	if err != nil {
		log.Printf("backup: %v", err)
		return err
	}
	if len(list) > 0 && time.Since(list[0].Time) < age {
		return nil
	}
	b, err := s.db.BackupContext(ctx, s.backupDir, s.backupKeep)
	if err != nil {
		log.Printf("backup: %v", err)
		return err
	}
	log.Printf("backup: %s", filepath.Join(s.backupDir, b.Name))
	return nil
}

// assetVersion hashes the embedded static files so their URLs change whenever
// the binary ships new ones and browsers can cache them forever.
func assetVersion() (string, error) {
	h := sha1.New()
	err := fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := staticFS.ReadFile(path)
		if err != nil {
			return err
		}
		h.Write([]byte(path))
		h.Write(data)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10], err
}

// ---------- helpers ----------

type ctxKey string

const ctxUser ctxKey = "user"

func (s *Server) currentUser(r *http.Request) *db.User {
	u, _ := r.Context().Value(ctxUser).(*db.User)
	return u
}

func (s *Server) isAdmin(u *db.User) bool { return u != nil && u.Role == "admin" }

// isReadOnly reports whether r is a safe read-only request that never writes
// to the database, so its lookups may use the read pool (db.DB.read).
func isReadOnly(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead
}

// sessionUser returns the logged-in user, or nil.
func (s *Server) sessionUser(r *http.Request) *db.User {
	cookie, err := r.Cookie(s.sessionCookie())
	if err != nil || cookie.Value == "" {
		return nil
	}
	var u *db.User
	if isReadOnly(r) {
		u, err = s.db.UserBySessionRead(cookie.Value)
	} else {
		u, err = s.db.UserBySession(cookie.Value)
	}
	if err != nil {
		return nil
	}
	return u
}

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := s.sessionUser(r)
		if u == nil {
			http.Redirect(w, r, "/login", http.StatusSeeOther)
			return
		}
		noteUser(r, u.Username)
		// an admin over HTTPS turns codes on before anything else
		if s.mustUseCodes(u) && !u.TOTP && r.URL.Path != "/account/totp" {
			http.Redirect(w, r, "/account/totp", http.StatusSeeOther)
			return
		}
		if (u.Role == "pending") != (r.URL.Path == "/pending") {
			if u.Role == "pending" {
				http.Redirect(w, r, "/pending", http.StatusSeeOther)
			} else {
				http.Redirect(w, r, "/", http.StatusSeeOther)
			}
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxUser, u)))
	})
}

// Flash is a one-time message shown on the next page.
type Flash struct {
	Kind string // ok | err | toast
	Msg  string
	Link string // shown on a line of its own, easy to copy
}

func (s *Server) setFlash(w http.ResponseWriter, kind, msg string) {
	s.setFlashLink(w, kind, msg, "")
}

func (s *Server) setFlashLink(w http.ResponseWriter, kind, msg, link string) {
	// the message travels in a cookie, and Cyrillic takes six bytes a letter
	// there: past this length browsers would drop it whole
	if r := []rune(msg); len(r) > 600 {
		msg = string(r[:600]) + "…"
	}
	// escaped, the message has no "|" of its own
	http.SetCookie(w, s.cookie(s.flashCookie(), kind+"."+url.QueryEscape(msg)+"|"+url.QueryEscape(link), 60))
}

func (s *Server) popFlash(w http.ResponseWriter, r *http.Request) *Flash {
	c, err := r.Cookie(s.flashCookie())
	if err != nil {
		return nil
	}
	http.SetCookie(w, s.cookie(s.flashCookie(), "", -1))
	kind, rest, ok := strings.Cut(c.Value, ".")
	if !ok {
		return nil
	}
	msg, link, _ := strings.Cut(rest, "|")
	msg, _ = url.QueryUnescape(msg)
	link, _ = url.QueryUnescape(link)
	if msg == "" {
		return nil
	}
	return &Flash{Kind: kind, Msg: msg, Link: link}
}

// page renders a full page. It adds the common template data.
func (s *Server) page(w http.ResponseWriter, r *http.Request, name string, data map[string]any) {
	s.pageStatus(w, r, http.StatusOK, name, data)
}

func (s *Server) pageStatus(w http.ResponseWriter, r *http.Request, code int, name string, data map[string]any) {
	t, ok := s.tmpls[name]
	if !ok {
		http.Error(w, "template not found: "+name, http.StatusInternalServerError)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	u := s.currentUser(r)
	data["User"] = u
	data["IsAdmin"] = s.isAdmin(u)
	if _, has := data["Title"]; !has {
		data["Title"] = ""
	}
	if _, has := data["Section"]; !has {
		data["Section"] = ""
	}
	data["Flash"] = s.popFlash(w, r)

	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "base", data); err != nil {
		log.Printf("render %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

// fail renders an error page.
func (s *Server) fail(w http.ResponseWriter, r *http.Request, code int, msg string) {
	// a busy server says so to many at once: that is not a fault worth a line each
	if code >= 500 && code != http.StatusServiceUnavailable {
		log.Printf("%s %s from %s: %s", loggedMethod(r), loggedPath(r), s.clientIP(r), msg)
	}
	shown := msg
	if code >= 500 && code != http.StatusServiceUnavailable && !s.isAdmin(s.currentUser(r)) {
		shown = "Внутренняя ошибка сервера. Попробуйте позже или сообщите админу."
	}
	title := "Ошибка"
	switch code {
	case http.StatusForbidden:
		title = "Нет доступа"
	case http.StatusNotFound:
		title = "Не найдено"
	case http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		title = "Запрос не принят"
	case http.StatusInternalServerError:
		title = "Ошибка сервера"
	case http.StatusServiceUnavailable:
		title = "Сервер занят"
	}
	s.pageStatus(w, r, code, "error", map[string]any{"Title": title, "Code": code, "Message": shown})
}

// ---------- wording ----------
//
// The interface is in Russian. Statuses and roles keep their English names in
// the database, URLs and CSS classes; these helpers give the words to show.

func statusLabel(status string) string {
	switch status {
	case "untranslated":
		return "не переведено"
	case "translated":
		return "переведено"
	case "approved":
		return "одобрено"
	case db.StatusObsolete:
		return "устаревшие"
	case db.StatusErrors:
		return "с ошибками"
	case db.StatusWarnings:
		return "с замечаниями"
	case db.StatusMachine:
		return "от модели"
	case db.StatusReview:
		return "Проверка"
	case db.StatusDuplicates:
		return "Дубликаты"
	}
	return status
}

func roleLabel(role string) string {
	switch role {
	case "admin":
		return "админ"
	case "translator":
		return "переводчик"
	case "pending":
		return "ожидает"
	}
	return role
}

// plural picks the Russian form for n: plural(3, "файл", "файла", "файлов")
// gives "3 файла".
func plural(n int, one, few, many string) string {
	form := many
	switch m10, m100 := n%10, n%100; {
	case m10 == 1 && m100 != 11:
		form = one
	case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
		form = few
	}
	return fmt.Sprintf("%d %s", n, form)
}

// highlight escapes s and marks Ren'Py text tags, interpolations and line
// breaks, which must survive translation untouched. What counts as markup is
// decided by the checks (qa.Token); app.js has the same pattern.
func highlight(s string) template.HTML {
	var b strings.Builder
	last := 0
	for _, loc := range qa.Token.FindAllStringIndex(s, -1) {
		b.WriteString(template.HTMLEscapeString(s[last:loc[0]]))
		tok := s[loc[0]:loc[1]]
		if tok == "{{" || tok == "[[" || tok == "%%" {
			b.WriteString(template.HTMLEscapeString(tok))
		} else {
			b.WriteString(`<span class="tok">`)
			b.WriteString(template.HTMLEscapeString(tok))
			b.WriteString(`</span>`)
		}
		last = loc[1]
	}
	b.WriteString(template.HTMLEscapeString(s[last:]))
	return template.HTML(strings.ReplaceAll(b.String(), "\n", "<span class=\"nl\">↵</span>\n"))
}

var (
	reUsername = regexp.MustCompile(`^[A-Za-z0-9_.\-]{3,32}$`)
	reLangCode = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,31}$`)
)

func atoiDef(v string, def int) int {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return def
	}
	return n
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ---------- auth ----------

// startSession logs this browser in to an account whose password was just
// checked against passHash, and its code against the secret totp ("" for
// a login with the password alone) — if they are still the account's: a new
// password ends every session (db.ErrPasswordChanged), and so do codes
// turned on, off or moved meanwhile (db.ErrNeedsCode).
func (s *Server) startSession(w http.ResponseWriter, userID int64, passHash, totp string) error {
	token, err := newToken()
	if err != nil {
		return err
	}
	if err := s.db.OpenSession(token, userID, passHash, totp, sessionTTL, s.secure); err != nil {
		return err
	}
	http.SetCookie(w, s.cookie(s.sessionCookie(), token, int(sessionTTL.Seconds())))
	return nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if s.accessLog { // whose session it was, for the access log
		if u := s.sessionUser(r); u != nil {
			noteUser(r, u.Username)
		}
	}
	if c, err := r.Cookie(s.sessionCookie()); err == nil {
		_ = s.db.DeleteSession(c.Value)
	}
	http.SetCookie(w, s.cookie(s.sessionCookie(), "", -1))
	// logging out to take an invite opens it again
	to := "/login"
	if next := r.FormValue("next"); reInviteLink.MatchString(next) {
		to = next
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

func (s *Server) pending(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "pending", map[string]any{
		"Title": "Ожидание одобрения",
		// a request nobody answers is removed; an account an admin set to wait is not
		"Applicant": s.db.IsApplicant(s.currentUser(r).ID),
	})
}

func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// fileSize formats a size for people: "412 КБ", "3,4 МБ".
func fileSize(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d Б", n)
	case n < 1<<20:
		return fmt.Sprintf("%d КБ", (n+512)>>10)
	default:
		return strings.Replace(fmt.Sprintf("%.1f МБ", float64(n)/(1<<20)), ".", ",", 1)
	}
}
