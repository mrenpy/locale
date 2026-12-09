// Package web contains the HTTP handlers and UI for the localization tool.
package web

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math"
	"mime/multipart"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
	"locale/internal/llm"
	"locale/internal/qa"
	"locale/internal/rpy"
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

	// runs of the model over whole files, see translate.go
	jobsMu        sync.Mutex
	jobs          map[jobKey]*fileJob
	batchLines    int
	contextTokens int
	jobPause      time.Duration
	jobWaits      []time.Duration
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
		healthWait:  healthWait,
		stop:        make(chan struct{}),
		stopCtx:     stopCtx,
		stopCancel:  stopCancel,
		crossOrigin: http.NewCrossOriginProtection(),
		jobs:        map[jobKey]*fileJob{},
		batchLines:  fileBatchLines, contextTokens: fileContextTokens,
		jobPause: filePause, jobWaits: fileWaits,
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

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// static
	staticSub, _ := fs.Sub(staticFS, "static")
	files := http.StripPrefix("/static/", http.FileServer(http.FS(staticSub)))
	mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") != "" {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		files.ServeHTTP(w, r)
	})

	// for monitors: open to anyone, see watch.go
	mux.HandleFunc("GET /healthz", s.healthz)

	// auth
	mux.HandleFunc("GET /login", s.loginForm)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /login/code", s.loginCodeForm)
	mux.HandleFunc("POST /login/code", s.loginCode)
	mux.HandleFunc("GET /reset", s.resetForm)
	mux.HandleFunc("POST /reset", s.resetSave)
	mux.HandleFunc("GET /register", s.registerForm)
	mux.HandleFunc("POST /register", s.register)
	mux.HandleFunc("POST /logout", s.logout)
	mux.Handle("GET /pending", s.requireAuth(http.HandlerFunc(s.pending)))

	// authed
	mux.Handle("GET /{$}", s.requireAuth(http.HandlerFunc(s.home)))
	mux.Handle("GET /new", s.requireAuth(http.HandlerFunc(s.newProjectForm)))
	mux.Handle("POST /new", s.requireAuth(http.HandlerFunc(s.createProject)))
	// addresses from before projects had names in them
	mux.Handle("GET /projects/{rest...}", s.requireAuth(http.HandlerFunc(s.legacy)))
	// everything else is a project: /{project}/{lang}/{num}, see route
	mux.Handle("/", s.requireAuth(http.HandlerFunc(s.route)))
	mux.Handle("GET /admin/server", s.requireAuth(http.HandlerFunc(s.adminServer)))
	mux.Handle("POST /admin/backups", s.requireAuth(http.HandlerFunc(s.backupNow)))
	mux.Handle("POST /admin/model-rules", s.requireAuth(http.HandlerFunc(s.modelRulesSave)))
	mux.Handle("POST /admin/model-quota", s.requireAuth(http.HandlerFunc(s.modelQuotaSave)))
	mux.Handle("GET /admin/backups/{name}", s.requireAuth(http.HandlerFunc(s.backupDownload)))
	mux.Handle("GET /admin/users", s.requireAuth(http.HandlerFunc(s.adminUsers)))
	mux.Handle("POST /admin/registration", s.requireAuth(http.HandlerFunc(s.registrationSave)))
	mux.Handle("POST /admin/invites", s.requireAuth(http.HandlerFunc(s.inviteCreate)))
	mux.Handle("POST /admin/invites/{id}/revoke", s.requireAuth(http.HandlerFunc(s.inviteRevoke)))
	mux.Handle("POST /admin/users/{id}/role", s.requireAuth(http.HandlerFunc(s.setRole)))
	mux.Handle("POST /admin/users/{id}/delete", s.requireAuth(http.HandlerFunc(s.deleteUser)))
	mux.Handle("POST /admin/users/{id}/reset", s.requireAuth(http.HandlerFunc(s.resetCreate)))
	mux.Handle("GET /admin/users/{id}/edits", s.requireAuth(http.HandlerFunc(s.userEdits)))
	mux.Handle("POST /admin/users/{id}/revert", s.requireAuth(http.HandlerFunc(s.revertEdits)))
	mux.Handle("GET /account", s.requireAuth(http.HandlerFunc(s.accountForm)))
	mux.Handle("POST /account", s.requireAuth(http.HandlerFunc(s.accountSave)))
	mux.Handle("GET /account/totp", s.requireAuth(http.HandlerFunc(s.totpPage)))
	mux.Handle("POST /account/totp", s.requireAuth(http.HandlerFunc(s.totpSave)))
	mux.Handle("GET /account/confirm", s.requireAuth(http.HandlerFunc(s.confirmPage)))
	mux.Handle("POST /account/confirm", s.requireAuth(http.HandlerFunc(s.confirmSave)))

	return s.LogRequests(s.protect(s.limitBodies(mux)))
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

// ---------- URLs ----------
//
// A project is addressed by its slug, a language by its name, a string by its
// number within the project:
//
//	/The_Question                 the project
//	/The_Question/russian         its strings in Russian
//	/The_Question/russian/37      string 37 in the editor
//
// Filters of the list (status, search, file) travel in the query string.

// route serves the addresses of projects — whatever is not one of the site's
// own pages registered in Handler:
//
//	/{project}                           the project, in its first language
//	/{project}/{lang}                    its strings in a language
//	/{project}/{lang}/{num}              a string in the editor
//	/{project}/{lang}/{num}/save …       what the editor posts
//	/{project}/{lang}/export, /replace   tools of one language
//	/{project}/{lang}/translate, /stop   the model's run over a file
//	/{project}/{lang}/autofill           filling in what is known already
//	/{project}/{lang}/approve, /clear    acting on the ticked rows of the list
//	/{project}/context, /import …        tools of the project
//	/{project}/files/delete, /delete     removing a file, or the project
//	/{project}/attachments, /{id}        files that go into the game with a translation
//
// The mux cannot hold these as patterns: /{project}/{lang} and /static/ each
// match paths the other does not, which it refuses to register.
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	pick := func(get, post http.HandlerFunc) http.HandlerFunc {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			return get
		case http.MethodPost:
			return post
		}
		return nil
	}
	var h http.HandlerFunc
	lang, num := "", ""
	switch len(seg) {
	case 1:
		h = pick(s.projectPage, nil)
	case 2:
		switch seg[1] {
		case "context":
			h = pick(s.contextPage, s.contextSave)
		case "import":
			h = pick(nil, s.importFiles)
		case "sync":
			h = pick(nil, s.syncSources)
		case "languages":
			h = pick(nil, s.addLanguage)
		case "delete":
			h = pick(nil, s.deleteProject)
		case "attachments":
			h = pick(s.attachPage, s.attachUpload)
		default:
			lang, h = seg[1], pick(s.projectPage, nil)
		}
	case 3:
		switch {
		case seg[1] == "attachments" && seg[2] == "delete":
			h = pick(nil, s.attachDelete)
		case seg[1] == "attachments":
			num, h = seg[2], pick(s.attachDownload, nil)
		case seg[1] == "members" && seg[2] == "add":
			h = pick(nil, s.addMember)
		case seg[1] == "members" && seg[2] == "remove":
			h = pick(nil, s.removeMember)
		case seg[1] == "files" && seg[2] == "delete":
			h = pick(nil, s.deleteFile)
		case seg[2] == "export":
			lang, h = seg[1], pick(s.exportLang, nil)
		case seg[2] == "replace":
			lang, h = seg[1], pick(s.replacePage, s.replaceApply)
		case seg[2] == "translate":
			lang, h = seg[1], pick(s.fileTranslateStatus, s.fileTranslateStart)
		case seg[2] == "autofill":
			lang, h = seg[1], pick(nil, s.autoFill)
		case seg[2] == "approve":
			lang, h = seg[1], pick(nil, s.approveMany)
		case seg[2] == "clear":
			lang, h = seg[1], pick(nil, s.clearMany)
		default:
			lang, num, h = seg[1], seg[2], pick(s.stringEdit, nil)
		}
	case 4:
		lang, num = seg[1], seg[2]
		switch {
		case seg[2] == "translate":
			if num = ""; seg[3] == "stop" {
				h = pick(nil, s.fileTranslateStop)
			}
		case seg[3] == "save":
			h = pick(nil, s.stringSave)
		case seg[3] == "suggest":
			h = pick(nil, s.stringSuggest)
		case seg[3] == "restore":
			h = pick(nil, s.stringRestore)
		case seg[3] == "obsolete":
			h = pick(nil, s.stringObsolete)
		}
	}
	if h == nil || contains(seg, "") {
		s.fail(w, r, http.StatusNotFound, "Такой страницы нет.")
		return
	}
	r.SetPathValue("project", seg[0])
	r.SetPathValue("lang", lang)
	r.SetPathValue("num", num)
	h(w, r)
}

// legacy answers the addresses used before projects had names in them —
// /projects/1/strings/471?lang=russian — by sending the browser to the new
// one, so bookmarks and links in old chats keep working.
func (s *Server) legacy(w http.ResponseWriter, r *http.Request) {
	seg := strings.Split(strings.Trim(r.PathValue("rest"), "/"), "/")
	if len(seg) == 1 && seg[0] == "new" {
		http.Redirect(w, r, "/new", http.StatusFound)
		return
	}
	notFound := func() { s.fail(w, r, http.StatusNotFound, "Такой страницы нет.") }
	u := s.currentUser(r)
	id, err := strconv.ParseInt(seg[0], 10, 64)
	if err != nil {
		notFound()
		return
	}
	if ok, err := s.db.CanAccessProjectRead(u.ID, id, s.isAdmin(u)); err != nil || !ok {
		notFound()
		return
	}
	p, err := s.db.ProjectByID(id)
	if err != nil {
		notFound()
		return
	}
	langs, _ := s.db.ListLanguages(p.ID)
	q := r.URL.Query()
	f := filterFrom(q.Get("lang"), q, langs)
	if !contains(langs, f.Lang) {
		f.Lang = ""
		if len(langs) > 0 {
			f.Lang = langs[0]
		}
	}
	q.Del("lang")

	to := ""
	switch {
	case len(seg) == 1:
		to = projectURL(p.Slug, f, atoiDef(q.Get("page"), 1))
	case len(seg) == 3 && seg[1] == "strings" && f.Lang != "":
		sid, _ := strconv.ParseInt(seg[2], 10, 64)
		if row, err := s.db.StringByID(sid); err == nil && row.ProjectID == p.ID {
			to = stringURL(p.Slug, row.Num, f)
		}
	case len(seg) == 2 && seg[1] == "context":
		to = contextURL(p.Slug, f.Lang)
	case len(seg) == 2 && (seg[1] == "replace" || seg[1] == "export") && f.Lang != "":
		to = withQuery(toolURL(p.Slug, f.Lang, seg[1]), q)
	}
	if to == "" {
		notFound()
		return
	}
	http.Redirect(w, r, to, http.StatusFound)
}

// filterFrom reads the list filters: the language from the address and the
// rest from the query string. Without a language — the project's own address
// — it is the project's first one, and "" only if the project has none. A
// language the project does not have is kept as it is: see language.
func filterFrom(lang string, q url.Values, langs []string) db.Filter {
	f := db.Filter{
		Lang:   lang,
		Status: q.Get("status"),
		Q:      strings.TrimSpace(q.Get("q")),
		File:   q.Get("file"),
	}
	if f.Lang == "" && len(langs) > 0 {
		f.Lang = langs[0]
	}
	switch f.Status {
	case "untranslated", "translated", "approved", db.StatusObsolete, db.StatusErrors, db.StatusWarnings, db.StatusMachine:
	default:
		f.Status = ""
	}
	return f
}

// language loads the project's languages and checks the {lang} of the address
// against them: a typo there must not quietly become another language, where
// a save would then land. Without {lang} it is the first language. On failure
// the response has been written.
func (s *Server) language(w http.ResponseWriter, r *http.Request, p *db.Project) (lang string, langs []string, ok bool) {
	var err error
	langs, err = s.db.ListLanguages(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return "", nil, false
	}
	lang = r.PathValue("lang")
	switch {
	case lang == "" && len(langs) > 0:
		lang = langs[0]
	case lang != "" && !contains(langs, lang):
		s.fail(w, r, http.StatusNotFound, "В проекте «"+p.Name+"» нет языка «"+lang+"».")
		return "", nil, false
	}
	return lang, langs, true
}

// filterValues is the part of a filter that goes into the query string; the
// language is in the path.
func filterValues(f db.Filter) url.Values {
	v := url.Values{}
	if f.Status != "" {
		v.Set("status", f.Status)
	}
	if f.Q != "" {
		v.Set("q", f.Q)
	}
	if f.File != "" {
		v.Set("file", f.File)
	}
	return v
}

func withQuery(path string, v url.Values) string {
	if len(v) == 0 {
		return path
	}
	return path + "?" + v.Encode()
}

// projectURL is the list of a project's strings in the filter's language.
func projectURL(slug string, f db.Filter, page int) string {
	v := filterValues(f)
	if page > 1 {
		v.Set("page", strconv.Itoa(page))
	}
	path := "/" + slug
	if f.Lang != "" {
		path += "/" + f.Lang
	}
	return withQuery(path, v)
}

// stringURL is a string in the editor, opened from a list with filter f.
// Until the project has a language there is nothing to edit a string in, and
// the address is the project's, where a language is added.
func stringURL(slug string, num int, f db.Filter) string {
	if f.Lang == "" {
		return "/" + slug
	}
	return withQuery(stringPath(slug, f.Lang, num, ""), filterValues(f))
}

// stringPath is the address of a string, or of what the editor posts to
// (action: save, suggest, restore, obsolete).
func stringPath(slug, lang string, num int, action string) string {
	path := fmt.Sprintf("/%s/%s/%d", slug, lang, num)
	if action != "" {
		path += "/" + action
	}
	return path
}

// toolURL is a page of one language of a project: export, replace.
func toolURL(slug, lang, tool string) string {
	if lang == "" {
		return "/" + slug
	}
	return "/" + slug + "/" + lang + "/" + tool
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

// ---------- projects ----------

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	projects, err := s.db.ListProjects(u.ID, s.isAdmin(u))
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	ids := make([]int64, len(projects))
	for i, p := range projects {
		ids[i] = p.ID
	}
	langProgress, totals, _ := s.db.AllLanguageProgress(ids)
	type card struct {
		db.Project
		Strings int
		Langs   []db.LangProgress
	}
	cards := make([]card, 0, len(projects))
	for _, p := range projects {
		cards = append(cards, card{p, totals[p.ID], langProgress[p.ID]})
	}
	s.page(w, r, "projects", map[string]any{"Title": "Проекты", "Projects": cards, "Section": "projects"})
}

func (s *Server) newProjectForm(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Создавать проекты могут только админы.")
		return
	}
	s.page(w, r, "project_new", map[string]any{"Title": "Новый проект", "Section": "projects"})
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Создавать проекты могут только админы.")
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" || len(name) > 100 {
		s.setFlash(w, "err", "Укажите название проекта (до 100 символов).")
		http.Redirect(w, r, "/new", http.StatusSeeOther)
		return
	}
	id, err := s.db.CreateProject(name)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	p, err := s.db.ProjectByID(id)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project created", "project=%s name=%s", p.Slug, logged(p.Name))
	http.Redirect(w, r, "/"+p.Slug, http.StatusSeeOther)
}

// project loads the project named in the address and checks access. On
// failure it has already written the response.
func (s *Server) project(w http.ResponseWriter, r *http.Request, adminOnly bool) (*db.Project, bool) {
	u := s.currentUser(r)
	var p *db.Project
	var err error
	if isReadOnly(r) {
		p, err = s.db.ProjectBySlugRead(r.PathValue("project"))
	} else {
		p, err = s.db.ProjectBySlug(r.PathValue("project"))
	}
	if err == nil {
		var member bool
		if isReadOnly(r) {
			member, err = s.db.CanAccessProjectRead(u.ID, p.ID, s.isAdmin(u))
		} else {
			member, err = s.db.CanAccessProject(u.ID, p.ID, s.isAdmin(u))
		}
		if err == nil && !member {
			err = sql.ErrNoRows
		}
	}
	if err != nil {
		// one answer for a project that does not exist and for one this user
		// is not in: an address is a name now, and names can be guessed
		msg := "Такого проекта нет."
		if !s.isAdmin(u) {
			msg = "Такого проекта нет — или вы не его участник."
		}
		s.fail(w, r, http.StatusNotFound, msg)
		return nil, false
	}
	if adminOnly && !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Это может делать только админ.")
		return nil, false
	}
	return p, true
}

type link struct {
	Label string
	URL   string
	Cur   bool
	Count int
	Pct   int
	Value string
}

type pageLink struct {
	N   int
	URL string
	Cur bool
	Gap bool // an ellipsis instead of a link
}

// pageLinks builds "1 … 4 5 [6] 7 8 … 12".
func pageLinks(cur, pages int, mk func(int) string) []pageLink {
	var out []pageLink
	prev := 0
	for n := 1; n <= pages; n++ {
		if n != 1 && n != pages && (n < cur-2 || n > cur+2) {
			continue
		}
		if n-prev > 1 {
			out = append(out, pageLink{Gap: true})
		}
		out = append(out, pageLink{N: n, URL: mk(n), Cur: n == cur})
		prev = n
	}
	return out
}

func (s *Server) projectPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	u := s.currentUser(r)
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	f := filterFrom(lang, r.URL.Query(), langs)
	page := atoiDef(r.URL.Query().Get("page"), 1)

	rows, total, err := s.db.ListStrings(p.ID, f, page, perPage)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	pages := max((total+perPage-1)/perPage, 1)
	if page > pages { // e.g. a stale link after strings left the filter
		http.Redirect(w, r, projectURL(p.Slug, f, pages), http.StatusSeeOther)
		return
	}

	w.Header().Add("Vary", "HX-Target")
	listOnly := r.Header.Get("HX-Target") == "list"

	type fileItem struct {
		db.FileProgress
		URL string
		Cur bool
	}
	var (
		stats       db.Progress
		scope       db.Progress
		gameFiles   []fileItem
		engineFiles []fileItem
		engine      db.Progress // Ren'Py's built-in files, shown as one folded group
		engineOpen  bool
		langTabs    []link
		startURL    string
		chars       map[string]db.Character
		speakerCnt  int
		named       int
	)
	if listOnly {
		// live search only replaces #list: skip file list, all-language progress,
		// full-table speaker scan, members and sidebar queries
		scope, _ = s.db.ScopeProgress(p.ID, f.Lang, f.File)
		stats = scope
		if stats.Total == 0 && (f.File != "" || total > 0) {
			stats.Total = 1 // keep status tabs and "Ничего не найдено" visible
		}
		chars, _ = s.db.Characters(p.ID)
	} else {
		files, st, _ := s.db.FileStats(p.ID, f.Lang)
		stats = st
		langProgress, _, _ := s.db.LanguageProgress(p.ID)

		// counts on the status tabs follow the file filter
		scope = stats
		for _, fp := range files {
			if fp.File == "" {
				continue // strings without a location cannot be filtered by file
			}
			ff := f
			ff.File = fp.File
			it := fileItem{fp, projectURL(p.Slug, ff, 1), fp.File == f.File}
			if it.Cur {
				scope = fp.Progress
			}
			if fp.Engine {
				engineFiles = append(engineFiles, it)
				engine.Total += fp.Total
				engine.Translated += fp.Translated
				engine.Approved += fp.Approved
				engineOpen = engineOpen || it.Cur
			} else {
				gameFiles = append(gameFiles, it)
			}
		}

		langTabs = make([]link, 0, len(langProgress))
		for _, lp := range langProgress {
			lf := f
			lf.Lang = lp.Lang
			langTabs = append(langTabs, link{Label: lp.Lang, URL: projectURL(p.Slug, lf, 1), Cur: lp.Lang == f.Lang, Pct: lp.Ready()})
		}

		// "Start translating": the first untranslated string within the file filter
		uf := db.Filter{Lang: f.Lang, Status: "untranslated", File: f.File}
		if f.Lang != "" {
			if num, _ := s.db.FirstMatch(p.ID, uf); num != 0 {
				startURL = stringURL(p.Slug, num, uf)
			}
		}

		// the "Context" box and row speaker labels share one Speakers lookup
		speakers, _ := s.db.Speakers(p.ID)
		speakerCnt = len(speakers)
		chars = make(map[string]db.Character, len(speakers))
		for _, sp := range speakers {
			chars[sp.Code] = sp.Character
			if sp.Name != "" {
				named++
			}
		}
	}
	allFiles := f
	allFiles.File = ""

	statusTabs := []link{
		{Label: "Все", Value: "", Count: scope.Total},
		{Label: "Не переведено", Value: "untranslated", Count: scope.Remaining()},
		{Label: "Переведено", Value: "translated", Count: scope.Translated},
		{Label: "Одобрено", Value: "approved", Count: scope.Approved},
	}
	// what the checks found; these tabs, like the next, appear once there is something in them
	problems, remarks, _ := s.db.IssueCounts(p.ID, f.Lang, f.File)
	if problems > 0 || f.Status == db.StatusErrors {
		statusTabs = append(statusTabs, link{Label: "Ошибки", Value: db.StatusErrors, Count: problems})
	}
	if remarks > 0 || f.Status == db.StatusWarnings {
		statusTabs = append(statusTabs, link{Label: "Замечания", Value: db.StatusWarnings, Count: remarks})
	}
	// what a model translated and nobody has gone over yet
	if drafts, _ := s.db.MachineCount(p.ID, f.Lang, f.File); drafts > 0 || f.Status == db.StatusMachine {
		statusTabs = append(statusTabs, link{Label: "От модели", Value: db.StatusMachine, Count: drafts})
	}
	// strings the game no longer has
	if gone, _ := s.db.ObsoleteCount(p.ID, f.File); gone > 0 || f.Status == db.StatusObsolete {
		statusTabs = append(statusTabs, link{Label: "Устаревшие", Value: db.StatusObsolete, Count: gone})
	}
	for i := range statusTabs {
		sf := f
		sf.Status = statusTabs[i].Value
		statusTabs[i].URL = projectURL(p.Slug, sf, 1)
		statusTabs[i].Cur = f.Status == statusTabs[i].Value
	}
	// A list that has been narrowed down — a tab of translations, or a search —
	// can be acted on a page at a time: every row with a translation gets a
	// box, and the ticked ones are approved or, by an admin, lose their
	// translation. On the lists of what waits for approval the boxes start
	// ticked, unless the game could not show the translation: there one reads
	// the page and unticks. Elsewhere one ticks what is meant.
	admin := s.isAdmin(u)
	waiting := f.Status == "translated" || f.Status == db.StatusMachine
	narrowed := waiting || f.Q != "" || f.Status == "approved" || f.Status == db.StatusErrors || f.Status == db.StatusWarnings
	picking, canApprove := false, false
	type row struct {
		db.StringRow
		URL    string
		Who    who
		Issues []qa.Issue // what the checks say, for rows that have something
		Pick   string     // names the translation as shown here; see approveMany and clearMany
		PickOn bool
	}
	list := make([]row, len(rows))
	for i, sr := range rows {
		list[i] = row{StringRow: sr, URL: stringURL(p.Slug, sr.Num, f), Who: describe(chars, sr.Speaker)}
		if sr.QA != qa.None {
			for _, issue := range qa.Check(sr.SourceText, sr.Text, sr.Kind == rpy.KindDialog) {
				// on an approved translation only what breaks the game is
				// still said: the rest was seen and meant
				if issue.IsError() || sr.Status != "approved" {
					list[i].Issues = append(list[i].Issues, issue)
				}
			}
		}
		// a box where there is something to do: approve what is not approved
		// yet, or, for an admin, remove any translation
		if approvable := sr.Status != "approved"; narrowed && sr.Text != "" && !sr.Obsolete && (approvable || admin) {
			list[i].Pick = strconv.Itoa(sr.Num) + "." + db.TextMark(sr.Text)
			list[i].PickOn = waiting && sr.QA != qa.Error
			picking = true
			canApprove = canApprove || approvable
		}
	}
	bulkURL := func(action string) string {
		v := filterValues(f) // to come back to the same list
		if page > 1 {
			v.Set("page", strconv.Itoa(page))
		}
		return withQuery(toolURL(p.Slug, f.Lang, action), v)
	}

	data := map[string]any{
		"Title":       p.Name,
		"Section":     "projects",
		"IsAdmin":     admin,
		"Project":     p,
		"F":           f,
		"Filtered":    f.Status != "" || f.Q != "" || f.File != "",
		"ClearURL":    projectURL(p.Slug, db.Filter{Lang: f.Lang}, 1),
		"ListURL":     projectURL(p.Slug, db.Filter{Lang: f.Lang}, 1), // where the search form sends its filters
		"Rows":        list,
		"Total":       total,
		"First":       (page-1)*perPage + 1,
		"Last":        (page-1)*perPage + len(rows),
		"Page":        page,
		"Pages":       pages,
		"PageLinks":   pageLinks(page, pages, func(n int) string { return projectURL(p.Slug, f, n) }),
		"PrevPage":    projectURL(p.Slug, f, page-1),
		"NextPage":    projectURL(p.Slug, f, page+1),
		"Stats":       stats,
		"GameFiles":   gameFiles,
		"EngineFiles": engineFiles,
		"Engine":      engine,
		"EngineOpen":  engineOpen,
		"AllFiles":    projectURL(p.Slug, allFiles, 1),
		"StatusTabs":  statusTabs,
		"LangTabs":    langTabs,
		"StartURL":    startURL,
		"Export":      exportLinks(p.Slug, f.Lang, ""),
		"ForceExport": exportLinks(p.Slug, f.Lang, "1"), // past the stop that errors put up
		"Problems":    problems,
		"ContextURL":  contextURL(p.Slug, f.Lang),
		// search and replace starts from what the list is searching for
		"ReplaceURL": withQuery(toolURL(p.Slug, f.Lang, "replace"), func() url.Values {
			v := url.Values{}
			if f.Q != "" {
				v.Set("find", f.Q)
			}
			if f.File != "" {
				v.Set("file", f.File)
			}
			return v
		}()),
		"Picking":    picking,
		"PickAllOn":  waiting,
		"CanApprove": canApprove,
		"ApproveURL": bulkURL("approve"),
		// removing the translations of the ticked rows is for admins
		"RemoveURL": func() string {
			if admin && picking {
				return bulkURL("clear")
			}
			return ""
		}(),
	}
	if listOnly {
		if f.Status == db.StatusErrors && problems > 0 {
			if attached, err := s.db.Attachments(p.ID); err == nil {
				data["Attached"] = len(attachmentsFor(attached, f.Lang))
			}
		}
		var buf bytes.Buffer
		if err := s.tmpls["project"].ExecuteTemplate(&buf, "list", data); err != nil {
			log.Printf("render list: %v", err)
			http.Error(w, "template error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
		return
	}
	data["Speakers"] = speakerCnt
	data["Named"] = named
	// the model's run over a file of this language, if there is or was one
	data["Job"] = s.jobView(p, f.Lang, admin)
	// files that go into the game with the translation: all of them, and
	// those the full archive of this language would hold
	data["AttachURL"] = attachURL(p.Slug, f.Lang)
	if attached, err := s.db.Attachments(p.ID); err == nil {
		data["Attachments"] = len(attached)
		data["Attached"] = len(attachmentsFor(attached, f.Lang))
	}
	if admin && s.llm != nil && f.Lang != "" {
		// giving a file to the model
		data["TranslateURL"] = toolURL(p.Slug, f.Lang, "translate")
		data["Model"] = s.llm.Describe()
		data["BatchLines"] = s.batchLines
	}
	if admin {
		members, _ := s.db.ListMembers(p.ID)
		translators, _ := s.db.ListTranslators()
		memberIDs := map[int64]bool{}
		for _, m := range members {
			memberIDs[m.ID] = true
		}
		var nonMembers []db.User
		for _, t := range translators {
			if !memberIDs[t.ID] {
				nonMembers = append(nonMembers, t)
			}
		}
		data["Members"] = members
		data["NonMembers"] = nonMembers
		// what can be deleted, and whether a copy of the database is made first
		sources, _ := s.db.SourceFiles(p.ID)
		data["SourceFiles"] = sources
		// the game's own files come first, so the last tells if Ren'Py's are there
		data["EngineSources"] = len(sources) > 0 && sources[len(sources)-1].Engine
		data["Backups"] = s.backupKeep > 0
	}
	s.page(w, r, "project", data)
}

func (s *Server) importFiles(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	back := "/" + p.Slug
	user := s.currentUser(r)
	admin := s.isAdmin(user)
	maxBody := int64(importMaxRequest)
	if admin {
		maxBody = attachMaxRequest
	}
	// a tl folder picked whole brings pictures and fonts along, hence the room for admins
	allowLong(w, true) // a folder of pictures over a slow connection
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.setFlash(w, "err", "Не удалось загрузить: файлы слишком большие (максимум "+sizeLimit(maxBody)+" за раз) или форма повреждена.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer r.MultipartForm.RemoveAll()
	files, folder := r.MultipartForm.File["files"], r.MultipartForm.File["folder"]
	if len(files)+len(folder) == 0 {
		s.setFlash(w, "err", "Сначала выберите .rpy файлы или папку tl.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	inFolder := folderNames(r.MultipartForm, "folder")
	for _, name := range inFolder {
		// the folder of the whole game has thousands of files that are not the
		// translation's, and nothing here could tell which of them are
		if first, _, _ := strings.Cut(strings.ReplaceAll(name, `\`, "/"), "/"); strings.EqualFold(first, "game") {
			s.setFlash(w, "err", "Папка game целиком не принимается: выберите папку tl внутри неё или папку одного языка в tl.")
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
	}
	overwrite := r.FormValue("overwrite") == "1"
	if overwrite && s.backupKeep > 0 {
		// replacing translations in bulk: keep a way back to the state before it
		s.backupIfOlder(backupBeforeBulk)
	}
	// An admin's import brings the strings themselves: new ones, and what an
	// original says, who says it and the statements around it — all of which
	// go into the game as code. Anyone else's brings translations of the
	// strings the project has, and nothing more.
	importer := s.db.ImportTranslations
	if admin {
		importer = s.db.ImportEntries
	}

	var total db.ImportResult
	var problems []string
	imported := 0
	langs := map[string]bool{}         // languages the imported files translate into
	had, _ := s.db.ListLanguages(p.ID) // an admin's import adds those it brings
	take := func(name string, entries []rpy.Entry) {
		if problem := badImportLanguage(name, entries); problem != "" {
			problems = append(problems, problem)
			return
		}
		res, err := importer(p.ID, entries, overwrite, user.ID)
		if err != nil {
			problems = append(problems, name+": "+err.Error())
			return
		}
		total.Add(res)
		imported++
		for _, e := range entries {
			langs[e.Lang] = true
		}
	}
	for _, fh := range files {
		entries, problem := readTL(fh)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		take(fh.Filename, entries)
	}

	// A tl folder picked whole: every language in it but None, which is the
	// game's own. Files of translated strings are imported like those picked
	// one by one; the rest — a language's scripts, pictures, fonts — is what
	// attachments are (see attach.go), and goes there at the place it has.
	type extra struct {
		fh                *multipart.FileHeader
		name, lang, place string
		data              []byte
	}
	confirmed := admin && s.isConfirmed(r)
	var extras []extra
	var mixed []string
	none, junk, stray := 0, 0, 0
	notAllowed, unconfirmed := 0, 0
	for i, fh := range folder {
		name := inFolder[i]
		lang, place, ok := tlPlace(name)
		switch {
		case !ok:
			stray++
			continue
		case strings.EqualFold(lang, "None"):
			none++
			continue
		case leftover(name):
			junk++
			continue
		}
		if !reLangCode.MatchString(lang) {
			problems = append(problems, name+" — «"+lang+"» не похоже на папку языка")
			continue
		}
		var data []byte
		if isScript(place) {
			var problem string
			if data, problem = readUpload(fh); problem == "" && !utf8.Valid(data) {
				problem = "не UTF-8 (файлы Ren'Py должны быть в UTF-8)"
			}
			if problem != "" {
				problems = append(problems, name+" — "+problem)
				continue
			}
			if entries, _ := rpy.Parse(name, data); len(entries) > 0 {
				other := ""
				for _, e := range entries {
					if e.Lang != lang {
						other = e.Lang
					}
				}
				if other != "" {
					problems = append(problems, name+" — лежит в папке языка «"+lang+"», а переводит на «"+other+"»")
					continue
				}
				if reCodeBlock.Match(data) {
					mixed = append(mixed, place)
				}
				take(name, entries)
				continue
			}
		}
		switch {
		case !admin:
			notAllowed++ // scripts are code: attachments are an admin's to add
		case !confirmed:
			// attachments ask for the password again (twofactor.go), here as on
			// their own page; the translations are taken all the same
			unconfirmed++
		default:
			extras = append(extras, extra{fh, name, lang, place, data})
		}
	}
	var attached attachCount
	if len(extras) > 0 {
		known, _ := s.db.ListLanguages(p.ID)
		generated := s.generatedTL(p.ID)
		used, _, _ := s.db.AttachmentsSize(p.ID)
		for _, x := range extras {
			var problem string
			place := x.place
			if !contains(known, x.lang) {
				problem = "в проекте нет языка «" + x.lang + "»: в его папке не нашлось файлов перевода"
			} else if place, problem = attachPath(x.lang, "", x.place); problem == "" {
				problem = s.storeAttachment(r, p, x.lang, place, x.fh, x.data, generated, &used, &attached)
			}
			if problem != "" {
				problems = append(problems, x.name+" — "+problem)
			}
		}
	}

	// what needs no translator is filled in at once: lines without words, and
	// strings this server has translated before (see db.AutoFill) — in the
	// languages the project has
	if known, err := s.db.ListLanguages(p.ID); err == nil {
		for lang := range langs {
			if !contains(known, lang) {
				delete(langs, lang)
			}
		}
	}
	var filled db.AutoFillResult
	if r.FormValue("autofill") == "1" {
		for lang := range langs {
			res, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID)
			if err != nil {
				log.Printf("autofill %s (%s): %v", p.Slug, lang, err)
				continue
			}
			filled.Add(res)
		}
	}

	if imported > 0 {
		// written for every import, whatever its counts: an admin's brings
		// what goes into the game as code — who says a line, the statements
		// around it (see importer) — and nothing counts those
		s.audit(r, "import", "project=%s files=%d strings=%d new=%d added=%d replaced=%d",
			p.Slug, imported, total.New+total.Existing, total.New, total.TrAdded, total.TrUpdated)
		added := make([]string, 0, len(langs))
		for lang := range langs {
			if !contains(had, lang) {
				added = append(added, lang)
			}
		}
		sort.Strings(added)
		for _, lang := range added {
			s.audit(r, "language added", "project=%s lang=%s from=import", p.Slug, lang)
		}
	}

	var parts []string
	if imported > 0 && s.isAdmin(user) {
		parts = append(parts, fmt.Sprintf("Импорт: %s, %s (новых: %d).",
			plural(imported, "файл", "файла", "файлов"),
			plural(total.New+total.Existing, "строка", "строки", "строк"), total.New))
	} else if imported > 0 {
		parts = append(parts, fmt.Sprintf("Импорт переводов: %s, %s проекта.",
			plural(imported, "файл", "файла", "файлов"),
			plural(total.Existing, "строка", "строки", "строк")))
	}
	if imported > 0 {
		tr := fmt.Sprintf("Переводы: добавлено %d", total.TrAdded)
		if total.TrUpdated > 0 {
			tr += fmt.Sprintf(", заменено %d", total.TrUpdated)
		}
		if total.TrKept > 0 {
			tr += fmt.Sprintf(", отличаются от файла и оставлены как были: %d", total.TrKept)
		}
		if total.Untranslated > 0 {
			tr += fmt.Sprintf(", пустых или совпадающих с оригиналом: %d", total.Untranslated)
		}
		parts = append(parts, tr+".")
		if note := autoFillNote(filled); note != "" {
			parts = append(parts, note)
		}
	}
	// what a translator's import leaves to an admin
	if total.Unknown > 0 {
		parts = append(parts, fmt.Sprintf("Строк, которых нет в проекте: %d — переводы к ним не взяты. Новые строки добавляет админ, импортом или сверкой.", total.Unknown))
	}
	if total.Differs > 0 {
		parts = append(parts, fmt.Sprintf("Реплик, у которых оригинал в файле не такой, как в проекте: %d — переводы к ним не взяты: они сделаны к другим словам (файлы от другой версии игры?).", total.Differs))
	}
	if total.Around > 0 {
		parts = append(parts, fmt.Sprintf("Реплик, у которых в файле другой говорящий или другое рядом с репликой (voice, with …): %d — взят только перевод, остальное в проекте не менялось: это меняет админ.", total.Around))
	}
	if len(total.NoLanguage) > 0 {
		names := strings.Join(total.NoLanguage, ", ")
		if total.MoreLanguage {
			names += " и другие"
		}
		parts = append(parts, "Языков нет в проекте: "+names+" — их переводы не взяты. Язык добавляет админ.")
	}
	if attached.any() {
		note := fmt.Sprintf("Вложения языков: добавлено %d", attached.added)
		if attached.replaced > 0 {
			note += fmt.Sprintf(", заменено %d", attached.replaced)
		}
		if attached.same > 0 {
			note += fmt.Sprintf(", уже были такими же: %d", attached.same)
		}
		parts = append(parts, note+".")
	}
	if notAllowed > 0 {
		parts = append(parts, fmt.Sprintf("Файлов, которые не перевод строк, в папке %d: вложения добавляет только админ, они не взяты.", notAllowed))
	}
	if unconfirmed > 0 {
		parts = append(parts, fmt.Sprintf("Файлов, которые не перевод строк, в папке %d: они стали бы вложениями, а для этого нужно подтвердить пароль — на странице вложений. Затем импортируйте папку снова.", unconfirmed))
	}
	if len(mixed) > 0 {
		parts = append(parts, "В "+strings.Join(mixed, ", ")+" рядом с переводом строк есть блоки python или style: при экспорте locale собирает такой файл из строк, и эти блоки в него не попадут. Вынесите их в отдельный файл и добавьте его во вложения.")
	}
	var left []string
	if none > 0 {
		left = append(left, fmt.Sprintf("папка None (%s)", plural(none, "файл", "файла", "файлов")))
	}
	if junk > 0 {
		left = append(left, fmt.Sprintf("служебные и скомпилированные (.rpyc): %d", junk))
	}
	if stray > 0 {
		left = append(left, fmt.Sprintf("файлы вне папок языков: %d", stray))
	}
	if len(left) > 0 {
		parts = append(parts, "Не тронуты: "+strings.Join(left, "; ")+".")
	}
	if len(problems) > 0 {
		if len(problems) > 12 {
			problems = append(problems[:12], fmt.Sprintf("и ещё %d", len(problems)-12))
		}
		parts = append(parts, "Пропущено: "+strings.Join(problems, "; ")+".")
	}
	kind := "ok"
	if imported == 0 && !attached.any() {
		kind = "err"
	}
	if len(parts) == 0 {
		parts = append(parts, "В папке не нашлось ни файлов перевода, ни вложений.")
	}
	s.setFlash(w, kind, strings.Join(parts, " "))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// pickedRows reads what a page of the list sends about its ticked rows: each
// as "number.mark" (see db.Pick), so that what is acted on is what the page
// showed. It returns the project, the language, the rows and the address of
// the list to go back to. On failure it has written the response.
func (s *Server) pickedRows(w http.ResponseWriter, r *http.Request, adminOnly bool) (p *db.Project, lang string, picks []db.Pick, back string, ok bool) {
	if p, ok = s.project(w, r, adminOnly); !ok {
		return
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return p, lang, nil, "", false
	}
	q := r.URL.Query()
	back = projectURL(p.Slug, filterFrom(lang, q, langs), atoiDef(q.Get("page"), 1))

	for _, v := range r.PostForm["pick"] {
		num, mark, found := strings.Cut(v, ".")
		n, err := strconv.Atoi(num)
		if !found || err != nil || n < 1 || mark == "" {
			s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
			return p, lang, nil, back, false
		}
		picks = append(picks, db.Pick{Num: n, Mark: mark})
	}
	switch {
	case len(picks) == 0:
		s.setFlash(w, "err", "Не отмечено ни одной строки.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return p, lang, nil, back, false
	case len(picks) > 10*perPage:
		s.fail(w, r, http.StatusBadRequest, "Слишком много строк за один раз.")
		return p, lang, nil, back, false
	}
	return p, lang, picks, back, true
}

// approveMany approves the translations ticked on a page of the list. A
// translation that changed after the page was shown is left as it is.
func (s *Server) approveMany(w http.ResponseWriter, r *http.Request) {
	p, lang, picks, back, ok := s.pickedRows(w, r, false)
	if !ok {
		return
	}
	approved, changed, err := s.db.ApproveShown(p.ID, lang, picks, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "Одобрено: " + plural(approved, "перевод", "перевода", "переводов") + "."
	if changed > 0 {
		msg += fmt.Sprintf(" Не одобрено: %d — перевод изменился, пока страница была открыта. Посмотрите его ещё раз.", changed)
	}
	kind := "ok"
	if approved == 0 {
		kind = "err"
	}
	s.setFlash(w, kind, msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// clearMany removes the translations ticked on a page of the list — what a
// search for a mistranslated word found, say. The strings become
// untranslated; the texts stay in their histories. For admins: it undoes
// other people's work a page at a time.
func (s *Server) clearMany(w http.ResponseWriter, r *http.Request) {
	p, lang, picks, back, ok := s.pickedRows(w, r, true)
	if !ok {
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk)
	}
	cleared, changed, err := s.db.ClearShown(p.ID, lang, picks, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	msg := "Удалено: " + plural(cleared, "перевод", "перевода", "переводов") + "."
	if cleared > 0 {
		msg += " Прежний текст каждого остался в истории строки."
	}
	if changed > 0 {
		msg += fmt.Sprintf(" Не тронуто: %d — перевод изменился, пока страница была открыта.", changed)
	}
	kind := "ok"
	if cleared == 0 {
		kind = "err"
	}
	s.setFlash(w, kind, msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// autoFillNote says what was filled in without a translator, or nothing.
func autoFillNote(res db.AutoFillResult) string {
	if res.Total() == 0 {
		return ""
	}
	var how []string
	if res.Memory > 0 {
		how = append(how, fmt.Sprintf("из готовых переводов: %d", res.Memory))
	}
	if res.Symbols > 0 {
		how = append(how, fmt.Sprintf("строк без слов: %d", res.Symbols))
	}
	return fmt.Sprintf("Подставлено без переводчика: %d (%s).", res.Total(), strings.Join(how, ", "))
}

// autoFill fills in, for one language of a project, the translations that are
// known without a translator. It is what an import does on its own, at hand
// for a project that was imported before its strings were translated
// elsewhere.
func (s *Server) autoFill(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk) // it may write thousands of translations
	}
	res, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if note := autoFillNote(res); note != "" {
		s.setFlash(w, "ok", note)
	} else {
		s.setFlash(w, "ok", "Подставлять нечего: для строк без перевода нет ни готовых переводов, ни строк без слов.")
	}
	http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang}, 1), http.StatusSeeOther)
}

// readTL reads an uploaded translation file. If it cannot be used, it says
// why in words fit to show the user.
func readTL(fh *multipart.FileHeader) (entries []rpy.Entry, problem string) {
	if !strings.HasSuffix(strings.ToLower(fh.Filename), ".rpy") {
		return nil, fh.Filename + " — не .rpy файл"
	}
	data, problem := readUpload(fh)
	if problem != "" {
		return nil, fh.Filename + " — " + problem
	}
	if !utf8.Valid(data) {
		return nil, fh.Filename + " — не UTF-8 (файлы Ren'Py должны быть в UTF-8)"
	}
	entries, _ = rpy.Parse(fh.Filename, data)
	if len(entries) == 0 {
		return nil, fh.Filename + " — нет блоков translate (нужны файлы из game/tl/<язык>/)"
	}
	return entries, ""
}

// badImportLanguage checks the language codes named in a translation file:
// None belongs to the game itself, codes must match Ren'Py's folder naming
// (reLangCode), and names taken by a page of the project (such as /Game/context)
// cannot be used as languages.
func badImportLanguage(filename string, entries []rpy.Entry) string {
	for _, e := range entries {
		switch {
		case strings.EqualFold(e.Lang, "None"):
			return filename + " — язык «" + e.Lang + "» принадлежит самой игре, а не переводу"
		case !reLangCode.MatchString(e.Lang):
			return filename + " — «" + e.Lang + "» не похоже на имя языка (латинские буквы, цифры и _, до 32 символов)"
		case db.ReservedLanguages[strings.ToLower(e.Lang)]:
			return filename + " — язык «" + e.Lang + "» назвать так нельзя: это слово занято адресом страницы проекта"
		}
	}
	return ""
}

// syncSources compares the project with a fresh set of the game's strings:
// what is no longer in the game is marked obsolete, what is new is added.
// See db.SyncSources. All files are judged together, and a file that cannot
// be read cancels the whole sync — half a set would bury living strings.
func (s *Server) syncSources(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := "/" + p.Slug
	allowLong(w, true)
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	if err := r.ParseMultipartForm(16 << 20); err != nil {
		s.setFlash(w, "err", "Не удалось загрузить: файлы слишком большие (максимум 64 МБ) или форма повреждена.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	defer r.MultipartForm.RemoveAll()

	var all []rpy.Entry
	var problems []string
	for _, fh := range r.MultipartForm.File["files"] {
		entries, problem := readTL(fh)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		all = append(all, entries...)
	}
	switch {
	case len(problems) > 0:
		s.setFlash(w, "err", "Сверка не выполнена, ничего не изменено: "+strings.Join(problems, "; ")+".")
	case len(all) == 0:
		s.setFlash(w, "err", "Сначала выберите свежие .rpy файлы игры.")
	default:
		if s.backupKeep > 0 {
			s.backupIfOlder(backupBeforeBulk)
		}
		// "this is the whole game": files the set lacks are gone from the game
		complete := r.FormValue("complete") == "1"
		res, err := s.db.SyncSources(p.ID, all, complete)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if res.Refused {
			s.setFlash(w, "err", fmt.Sprintf("Сверка не выполнена, ничего не изменено: набор назван полным, но в нём нет большей части файлов проекта (%s: %s). Загрузите все файлы из game/tl/<свежий язык>/ или снимите отметку «Это вся игра».",
				plural(len(res.Retired), "файла", "файлов", "файлов"), someOf(res.Retired, 4)))
			break
		}
		// written for every sync, whatever its counts: it rewrites who says
		// a line and the statements around it, and nothing counts those
		s.audit(r, "sync", "project=%s strings=%d new=%d obsolete=%d revived=%d whole=%t",
			p.Slug, res.Current, res.New, res.Obsoleted, res.Revived, complete)
		msg := fmt.Sprintf("Сверка выполнена: в наборе %s. Новых: %d, устарело: %d, вернулось в работу: %d.",
			plural(res.Current, "строка", "строки", "строк"), res.New, res.Obsoleted, res.Revived)
		if n := len(res.Retired); n > 0 {
			msg += fmt.Sprintf(" Файлов в игре больше нет, их строки стали устаревшими: %s.", someOf(res.Retired, 6))
		}
		if n := len(res.Untouched); n > 0 {
			msg += fmt.Sprintf(" Не затронуты файлы, которых нет в наборе: %s.", someOf(res.Untouched, 4))
		}
		// the new version's new strings may be ones that are known already
		if res.New > 0 {
			var filled db.AutoFillResult
			langs, _ := s.db.ListLanguages(p.ID)
			for _, lang := range langs {
				if one, err := s.db.AutoFill(p.ID, lang, s.currentUser(r).ID); err == nil {
					filled.Add(one)
				}
			}
			if note := autoFillNote(filled); note != "" {
				msg += " " + note
			}
		}
		s.setFlash(w, "ok", msg)
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// someOf lists up to n names and says how many more there are.
func someOf(names []string, n int) string {
	if len(names) <= n {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s и ещё %d", strings.Join(names[:n], ", "), len(names)-n)
}

func (s *Server) exportLang(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	allowLong(w, false) // the full archive carries the attachments, up to a gigabyte
	// Markup the game cannot read is better met here than in the game: show
	// the lines first. The list has a button to export regardless.
	if r.URL.Query().Get("force") != "1" {
		problems, _, err := s.db.IssueCounts(p.ID, lang, "")
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if problems > 0 {
			s.setFlash(w, "err", fmt.Sprintf("Экспорт остановлен: %s с ошибками разметки. В игре такие строки вызывают сбой или показываются испорченными.",
				plural(problems, "перевод", "перевода", "переводов")))
			http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: lang, Status: db.StatusErrors}, 1), http.StatusSeeOther)
			return
		}
	}
	rows, err := s.db.AllStringsForExport(p.ID, lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	format := r.URL.Query().Get("format")
	packedArchive := format == "zip" || format == "full"
	var entries []rpy.Entry
	var byFile map[string][]rpy.Entry
	if packedArchive {
		byFile = map[string][]rpy.Entry{}
	} else {
		entries = make([]rpy.Entry, 0, len(rows))
	}
	for _, row := range rows {
		// A string without a translation goes out with its original text, as
		// Ren'Py itself fills its templates. Leaving it out would do for a
		// string the game has no block for, but not for one whose block in
		// game/tl is an empty placeholder: half-translated, the game would
		// show blank lines there. The import reads such a copy back as
		// untranslated.
		target := row.Text
		if target == "" {
			target = row.SourceText
		}
		e := rpy.Entry{
			Kind:      row.Kind,
			Lang:      lang,
			RenpyID:   row.RenpyID,
			Source:    row.SourceText,
			Target:    target,
			Speaker:   row.Speaker,
			SayFlags:  row.SayFlags,
			Pre:       row.Pre,
			SourceRef: row.SourceRef,
			Seq:       row.Seq,
		}
		if packedArchive {
			file := rpy.TLPath(row.RefFile, row.RefRank == 1)
			byFile[file] = append(byFile[file], e)
		} else {
			entries = append(entries, e)
		}
	}

	if format == "full" {
		// the translation with the files that go into the game along with it
		// (see attach.go), laid out from the folder that holds game/
		all, err := s.db.Attachments(p.ID)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		files := attachmentsFor(all, lang)
		for _, a := range files {
			if !s.blobKept(a.Hash) {
				// better said now than found out from an archive that lacks a file
				s.setFlash(w, "err", "Архив не собран: содержимое вложения "+a.GamePath()+" на сервере не найдено. Загрузите этот файл заново.")
				http.Redirect(w, r, attachURL(p.Slug, lang), http.StatusSeeOther)
				return
			}
		}
		name := strings.TrimSuffix(rpy.FileName(p.Name, lang), ".rpy") + "_full.zip"
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
		if err := s.writeFullArchive(w, byFile, lang, files); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
		return
	}
	if format != "zip" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, rpy.FileName(p.Name, lang)))
		bw := bufio.NewWriterSize(w, 32<<10)
		if err := rpy.WriteExport(bw, entries, lang); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
			return
		}
		if err := bw.Flush(); err != nil {
			log.Printf("export %s (%s): %v", p.Slug, lang, err)
		}
		return
	}

	name := strings.TrimSuffix(rpy.FileName(p.Name, lang), ".rpy") + "_tl.zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	if err := writeTLArchive(w, byFile, lang); err != nil {
		log.Printf("export %s (%s): %v", p.Slug, lang, err)
	}
}

// exportLinks are the ways to download a language: as an archive laid out
// like game/tl/, as one combined .rpy file, or — with the project's
// attachments — as an archive laid out like the folder of the game.
func exportLinks(slug, lang, force string) map[string]string {
	if lang == "" {
		return nil // nothing to export until the project has a language
	}
	base := toolURL(slug, lang, "export")
	v := url.Values{}
	if force != "" {
		v.Set("force", force)
	}
	file := withQuery(base, v)
	v.Set("format", "zip")
	zip := withQuery(base, v)
	v.Set("format", "full")
	return map[string]string{"Zip": zip, "File": file, "Full": withQuery(base, v)}
}

// writeTLArchive streams translations packed the way game/tl/ holds them: a
// folder named after the language with one .rpy per source file of the game,
// and common.rpy for the engine's own strings. Unpacked into game/tl/ over
// what is there, it replaces those files one for one and touches nothing else
// — which a single combined file cannot do: next to the old files it would
// give Ren'Py two translations of every line.
//
// Each file has its dialogue first, then one strings block, as Ren'Py
// writes them.
func writeTLArchive(w io.Writer, byFile map[string][]rpy.Entry, lang string) error {
	zw := zip.NewWriter(w)
	if err := writeTL(zw, lang+"/", byFile, lang, time.Now()); err != nil {
		return err
	}
	return zw.Close()
}

// writeTL writes the translation files of a language into an archive, each
// under dir.
func writeTL(zw *zip.Writer, dir string, byFile map[string][]rpy.Entry, lang string, now time.Time) error {
	names := make([]string, 0, len(byFile))
	for name := range byFile {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		entries := byFile[name]
		sort.SliceStable(entries, func(i, j int) bool {
			return entries[i].Kind == rpy.KindDialog && entries[j].Kind != rpy.KindDialog
		})
		f, err := zw.CreateHeader(&zip.FileHeader{Name: dir + name, Method: zip.Deflate, Modified: now})
		if err != nil {
			return err
		}
		if err := rpy.WriteExport(f, entries, lang); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) addLanguage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	code := strings.TrimSpace(r.FormValue("code"))
	if !reLangCode.MatchString(code) {
		s.setFlash(w, "err", "Язык называется так же, как его папка в game/tl/: латинские буквы, цифры и _ (например, russian).")
		http.Redirect(w, r, "/"+p.Slug, http.StatusSeeOther)
		return
	}
	if db.ReservedLanguages[strings.ToLower(code)] {
		s.setFlash(w, "err", "Язык не может называться «"+code+"»: это слово занято адресом страницы проекта.")
		http.Redirect(w, r, "/"+p.Slug, http.StatusSeeOther)
		return
	}
	langs, _ := s.db.ListLanguages(p.ID)
	if err := s.db.EnsureLanguage(p.ID, code, code); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if !contains(langs, code) {
		s.audit(r, "language added", "project=%s lang=%s", p.Slug, code)
	}
	http.Redirect(w, r, projectURL(p.Slug, db.Filter{Lang: code}, 1), http.StatusSeeOther)
}

func (s *Server) addMember(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64); uid > 0 {
		if target, err := s.db.UserByID(uid); err == nil {
			if added, err := s.db.AddMember(p.ID, uid); err != nil {
				log.Printf("members %s: %v", p.Slug, err)
			} else if added {
				s.audit(r, "member added", "project=%s account=%s", p.Slug, loggedName(target.Username))
			}
		}
	}
	http.Redirect(w, r, "/"+p.Slug+"#members", http.StatusSeeOther)
}

func (s *Server) removeMember(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if uid, _ := strconv.ParseInt(r.FormValue("user_id"), 10, 64); uid > 0 {
		if target, err := s.db.UserByID(uid); err == nil {
			if removed, err := s.db.RemoveMember(p.ID, uid); err != nil {
				log.Printf("members %s: %v", p.Slug, err)
			} else if removed {
				s.audit(r, "member removed", "project=%s account=%s", p.Slug, loggedName(target.Username))
			}
		}
	}
	http.Redirect(w, r, "/"+p.Slug+"#members", http.StatusSeeOther)
}

// ---------- deleting ----------
//
// A file can be taken out of a project, and a project removed whole. Both are
// for admins and for good, so each first makes sure there is a way back.

// copyBeforeDelete sees to it that a copy of the database from the last few
// minutes exists before something is deleted, and refuses to go on if one
// cannot be made: then it has answered already. With copies switched off
// (BACKUP_KEEP=0) there is nothing to make, and the forms say so.
func (s *Server) copyBeforeDelete(w http.ResponseWriter, r *http.Request, back string) bool {
	if s.backupKeep <= 0 {
		return true
	}
	if err := s.backupIfOlder(backupBeforeBulk); err != nil {
		s.setFlash(w, "err", "Ничего не удалено: не получилось сделать копию базы ("+err.Error()+").")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return false
	}
	return true
}

// copyNote is what a message about a deletion adds on where to look for what
// was deleted.
func (s *Server) copyNote() string {
	if s.backupKeep <= 0 {
		return ""
	}
	return " Каким всё было до этого, хранит копия базы на странице «Сервер»."
}

// deleteFile takes one source file out of a project: its strings, with their
// translations in every language.
func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := "/" + p.Slug
	file := r.FormValue("file")
	files, err := s.db.SourceFiles(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	known := false
	for _, f := range files {
		known = known || f.File == file
	}
	if !known {
		msg := "Сначала выберите файл."
		if file != "" {
			msg = "В проекте нет файла " + file + " — возможно, его уже удалили."
		}
		s.setFlash(w, "err", msg)
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if !s.copyBeforeDelete(w, r, back) {
		return
	}
	s.stopFileJobs(p.ID, file) // a model translating the file has nothing left to write to
	n, err := s.db.DeleteFile(p.ID, file)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "file deleted", "project=%s file=%s strings=%d", p.Slug, logged(file), n)
	s.setFlash(w, "ok", fmt.Sprintf("Файл %s удалён из проекта: %s вместе с переводами.%s",
		file, plural(n, "строка", "строки", "строк"), s.copyNote()))
	http.Redirect(w, r, back, http.StatusSeeOther)
}

// deleteProject removes a project with all that is in it. The form asks for
// the project's name, and it is checked here: a stray click, or a request
// made up elsewhere, deletes nothing.
func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	back := "/" + p.Slug
	if !s.confirmed(w, r, back) {
		return
	}
	if typed := strings.TrimSpace(r.FormValue("name")); !strings.EqualFold(typed, p.Name) {
		s.setFlash(w, "err", "Проект не удалён: для подтверждения нужно ввести его название — "+p.Name+".")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if !s.copyBeforeDelete(w, r, back) {
		return
	}
	s.stopFileJobs(p.ID, "")
	// the contents of its attachments are on disk, and go once nothing else has them
	s.blobMu.Lock()
	contents, _ := s.db.AttachmentHashes(p.ID)
	err := s.db.DeleteProject(p.ID)
	if err == nil {
		for _, hash := range contents {
			s.dropBlobLocked(hash)
		}
	}
	s.blobMu.Unlock()
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "project deleted", "project=%s name=%s", p.Slug, logged(p.Name))
	s.setFlash(w, "ok", "Проект «"+p.Name+"» удалён."+s.copyNote())
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// ---------- strings ----------

// stringCtx resolves the project, language and string of a
// /{project}/{lang}/{num} request, plus the list filter the editor was opened
// with.
func (s *Server) stringCtx(w http.ResponseWriter, r *http.Request) (*db.Project, *db.String, db.Filter, []string, bool) {
	var f db.Filter
	p, ok := s.project(w, r, false)
	if !ok {
		return nil, nil, f, nil, false
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return nil, nil, f, nil, false
	}
	// "37", not "037" or "+37": one string, one address
	num, err := strconv.Atoi(r.PathValue("num"))
	if err != nil || num < 1 || strconv.Itoa(num) != r.PathValue("num") {
		s.fail(w, r, http.StatusNotFound, "Такой страницы нет.")
		return nil, nil, f, nil, false
	}
	var row *db.String
	if isReadOnly(r) {
		row, err = s.db.StringByNumRead(p.ID, num)
	} else {
		row, err = s.db.StringByNum(p.ID, num)
	}
	if err != nil {
		s.fail(w, r, http.StatusNotFound, fmt.Sprintf("В проекте «%s» нет строки № %d.", p.Name, num))
		return nil, nil, f, nil, false
	}
	return p, row, filterFrom(lang, r.URL.Query(), langs), langs, true
}

func (s *Server) stringEdit(w http.ResponseWriter, r *http.Request) {
	p, row, f, langs, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	tr, err := s.db.TranslationForRead(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	nav, err := s.db.Navigate(row, f)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// next untranslated string after this one, wrapping around to the start
	uf := db.Filter{Lang: f.Lang, Status: "untranslated"}
	nextUntr, _ := s.db.NextMatch(row, uf)
	if nextUntr == 0 {
		if first, _ := s.db.FirstMatch(p.ID, uf); first != row.Num {
			nextUntr = first
		}
	}

	chars, _ := s.db.Characters(p.ID)
	type ctxRow struct {
		db.StringRow
		URL string
		Who who
	}
	before, after, _ := s.db.Context(row, f.Lang, contextLines)
	wrap := func(rows []db.StringRow) []ctxRow {
		out := make([]ctxRow, len(rows))
		for i, sr := range rows {
			out[i] = ctxRow{sr, stringURL(p.Slug, sr.Num, f), describe(chars, sr.Speaker)}
		}
		return out
	}

	type sugg struct {
		db.Suggestion
		URL string // empty if the user may not open the other project
	}
	// the wording this line had before it was edited in the game, if the old
	// string is still around with a translation
	type similar struct {
		db.Similar
		URL string
	}
	var earlier []similar
	if !row.Obsolete && (tr == nil || tr.Status != "approved") {
		near, _ := s.db.SimilarObsolete(row, f.Lang, similarMinScore, 3)
		for _, c := range near {
			earlier = append(earlier, similar{c, stringURL(p.Slug, c.Num, db.Filter{Lang: f.Lang, Status: db.StatusObsolete})})
		}
	}

	found, _ := s.db.FindSuggestions(row, f.Lang, 8, u.ID, s.isAdmin(u))
	suggestions := make([]sugg, len(found))
	for i, sg := range found {
		suggestions[i].Suggestion = sg
		if sg.SameProject || s.isAdmin(u) {
			suggestions[i].URL = stringURL(sg.Slug, sg.Num, db.Filter{Lang: f.Lang})
		}
	}

	langTabs := make([]link, len(langs))
	for i, l := range langs {
		lf := f
		lf.Lang = l
		langTabs[i] = link{Label: l, URL: stringURL(p.Slug, row.Num, lf), Cur: l == f.Lang}
	}

	var filterDesc []string
	if f.Status != "" {
		filterDesc = append(filterDesc, statusLabel(f.Status))
	}
	if f.File != "" {
		filterDesc = append(filterDesc, f.File)
	}
	if f.Q != "" {
		filterDesc = append(filterDesc, "«"+f.Q+"»")
	}

	urlOr := func(num int) string {
		if num == 0 {
			return ""
		}
		return stringURL(p.Slug, num, f)
	}
	// earlier versions of this translation; nothing to show while the only
	// version is the one in the field
	type version struct {
		db.Version
		Current    bool   // the newest: what the translation is now
		CanRestore bool   // its text differs from the current one
		By         string // who or what made it
	}
	history, _ := s.db.History(row.ID, f.Lang, historyShown)
	versions := make([]version, len(history))
	for i, v := range history {
		versions[i] = version{v, i == 0, v.Text != tr.Text, versionAuthor(v)}
	}
	if len(versions) == 1 && !versions[0].CanRestore {
		versions = nil
	}

	title := row.RenpyID
	if title == "" {
		title = "Строка"
	}
	s.page(w, r, "string_edit", map[string]any{
		"History":     versions,
		"RestoreURL":  withQuery(stringPath(p.Slug, f.Lang, row.Num, "restore"), filterValues(f)),
		"Title":       title + " · " + p.Name,
		"Section":     "projects",
		"Project":     p,
		"String":      row,
		"Trans":       tr,
		"F":           f,
		"LangTabs":    langTabs,
		"Nav":         nav,
		"Pos":         nav.Pos + 1,
		"FilterDesc":  strings.Join(filterDesc, " · "),
		"BackURL":     projectURL(p.Slug, f, nav.Pos/perPage+1),
		"PrevURL":     urlOr(nav.Prev),
		"NextURL":     urlOr(nav.Next),
		"NextUntrURL": urlOr(nextUntr),
		"SaveURL":     withQuery(stringPath(p.Slug, f.Lang, row.Num, "save"), filterValues(f)),
		"Before":      wrap(before),
		"After":       wrap(after),
		"Suggestions": suggestions,
		"Earlier":     earlier,
		"Glossary":    s.glossaryFor(p.ID, f.Lang, row.SourceText),
		"ObsoleteURL": withQuery(stringPath(p.Slug, f.Lang, row.Num, "obsolete"), filterValues(f)),
		"Who":         describe(chars, row.Speaker),
		"ContextURL":  contextURL(p.Slug, f.Lang),
		"MT":          s.machineBlock(p, row, f.Lang, s.isAdmin(u), ""),
	})
}

// ---------- machine suggestions ----------

// machineBlock is the data of the "mt" template: the model's last answer for
// a string, and the button that asks for a new one.
func (s *Server) machineBlock(p *db.Project, row *db.String, lang string, admin bool, problem string) map[string]any {
	m := map[string]any{
		"Enabled":    s.llm != nil,
		"IsAdmin":    admin,
		"Error":      problem,
		"SuggestURL": stringPath(p.Slug, lang, row.Num, "suggest"),
	}
	if saved, _ := s.db.MachineSuggestionsFor(row.ID, lang); saved != nil {
		m["Variants"], m["Model"], m["At"] = saved.Variants, saved.Model, saved.CreatedAt
	}
	return m
}

// stringSuggest asks the model for translations of one string and answers
// with the "mt" block, which the editor swaps in place.
func (s *Server) stringSuggest(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	reply := func(problem string) {
		var buf bytes.Buffer
		data := s.machineBlock(p, row, f.Lang, s.isAdmin(u), problem)
		if err := s.tmpls["string_edit"].ExecuteTemplate(&buf, "mt", data); err != nil {
			log.Printf("render mt: %v", err)
			http.Error(w, "template error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(buf.Bytes())
	}
	if s.llm == nil {
		reply("Подсказки модели на этом сервере выключены.")
		return
	}
	select {
	case s.llmSlots <- struct{}{}:
		defer func() { <-s.llmSlots }()
	default:
		if s.suggestWait <= 0 {
			reply("Модель занята другими запросами. Попробуйте через несколько секунд.")
			return
		}
		t := time.NewTimer(s.suggestWait)
		defer t.Stop()
		select {
		case s.llmSlots <- struct{}{}:
			defer func() { <-s.llmSlots }()
		case <-t.C:
			reply("Модель занята другими запросами. Попробуйте через несколько секунд.")
			return
		case <-r.Context().Done():
			return
		}
	}

	// what the translator has typed so far, saved or not
	draft := cleanText(r.FormValue("text"))
	if len(draft) > maxTranslation {
		reply(fmt.Sprintf("Набранный перевод длиннее %d КБ — модели его не отправить.", maxTranslation>>10))
		return
	}
	tr, _ := s.db.TranslationForRead(row.ID, f.Lang)
	if draft == "" && tr != nil {
		draft = tr.Text
	}
	req := llm.Request{
		Lang:      f.Lang,
		Interface: row.Kind != rpy.KindDialog,
		Rules:     s.modelRules(),
		GameNotes: p.Notes,
		Line:      llm.Line{Speaker: row.Speaker, Text: row.SourceText, Translation: draft},
	}
	chars, _ := s.db.Characters(p.ID)
	for _, c := range chars {
		req.Characters = append(req.Characters, llm.Character{Code: c.Code, Name: c.Name, Note: c.Note})
	}
	before, after, _ := s.db.Context(row, f.Lang, llmLinesBefore)
	if len(after) > llmLinesAfter {
		after = after[:llmLinesAfter]
	}
	lines := func(rows []db.StringRow) []llm.Line {
		out := make([]llm.Line, len(rows))
		for i, sr := range rows {
			out[i] = llm.Line{Speaker: sr.Speaker, Text: sr.SourceText, Translation: sr.Text}
		}
		return out
	}
	req.Before, req.After = lines(before), lines(after)
	for _, t := range s.glossaryFor(p.ID, f.Lang, row.SourceText) {
		req.Glossary = append(req.Glossary, llm.Term{Term: t.Term, Translation: t.Translation, Note: t.Note})
	}
	if !row.Obsolete && (tr == nil || tr.Status != "approved") {
		near, _ := s.db.SimilarObsolete(row, f.Lang, similarMinScore, 2)
		for _, c := range near {
			req.Earlier = append(req.Earlier, llm.Line{Speaker: c.Speaker, Text: c.SourceText, Translation: c.Text})
		}
	}

	// counted before the model is asked (see db.TakeSuggestion); admins have
	// no limit: running the model over whole files is theirs anyway
	day, quota := db.Today(), 0
	if !s.isAdmin(u) {
		quota, _ = s.db.SuggestQuota()
	}
	took, err := s.db.TakeSuggestion(u.ID, day, quota)
	if err != nil {
		log.Printf("suggest string %d (%s): count: %v", row.ID, f.Lang, err)
		reply("Не удалось получить ответ модели.")
		return
	}
	if !took {
		reply(quotaProblem(quota, time.Now()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), llmTimeout)
	defer cancel()
	res, err := s.llm.Suggest(ctx, req)
	if err != nil {
		log.Printf("suggest string %d (%s): %v", row.ID, f.Lang, err)
		if turnedAway(err) {
			if err := s.db.GiveBackSuggestion(u.ID, day); err != nil {
				log.Printf("suggest string %d (%s): give back: %v", row.ID, f.Lang, err)
			}
		}
		reply(suggestProblem(err))
		return
	}
	variants := make([]db.MachineVariant, len(res.Variants))
	for i, v := range res.Variants {
		variants[i] = db.MachineVariant{Text: v.Text, Note: v.Note}
	}
	if err := s.db.SaveMachineSuggestions(row.ID, f.Lang, variants, res.Model, u.ID); err != nil {
		log.Printf("save suggestions for string %d: %v", row.ID, err)
		reply("Не удалось сохранить ответ модели.")
		return
	}
	reply("")
}

// turnedAway tells a request the API refused, or that never reached it, as
// far as the error shows: it does not count against the day's limit. A
// connection lost halfway through the answer looks the same and is given
// back too: rare, and nothing a translator can bring about. A request that
// timed out, met an overloaded API or was given up on counts: the model may
// have done the work all the same, and the limit would not hold if dropping
// requests halfway were free.
func turnedAway(err error) bool {
	var e *llm.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Kind {
	case llm.KindAuth, llm.KindRateLimit, llm.KindRequest, llm.KindNetwork, llm.KindTooLong:
		return true
	}
	return false
}

// quotaProblem tells a translator that the day's suggestions are spent, and
// when there will be new ones.
func quotaProblem(quota int, now time.Time) string {
	now = now.UTC()
	left := now.Truncate(24 * time.Hour).Add(24 * time.Hour).Sub(now)
	in := plural(int(math.Ceil(left.Hours())), "час", "часа", "часов")
	if left < time.Hour {
		in = plural(int(math.Ceil(left.Minutes())), "минуту", "минуты", "минут")
	}
	return fmt.Sprintf("На сегодня подсказки модели закончились: переводчику — %s в сутки. Новые будут через %s, в полночь по UTC. Лимит задаёт админ на странице «Сервер».",
		plural(quota, "подсказка", "подсказки", "подсказок"), in)
}

// suggestProblem says in the user's words why the model gave no answer.
func suggestProblem(err error) string {
	var e *llm.Error
	if !errors.As(err, &e) {
		return "Не удалось получить ответ модели."
	}
	switch e.Kind {
	case llm.KindAuth:
		return "API не принял ключ. Проверьте ключ в окружении сервера (LLM_API_KEY или ANTHROPIC_API_KEY)."
	case llm.KindRateLimit:
		return "Превышен лимит запросов к API. Попробуйте чуть позже."
	case llm.KindRefused:
		return "Модель отказалась переводить эту строку."
	case llm.KindRequest:
		return "API отклонил запрос — возможно, в LLM_MODEL неверное имя модели или в LLM_BASE_URL неверный адрес. Подробности в журнале сервера."
	case llm.KindUnavailable:
		return "API перегружен или не отвечает. Попробуйте позже."
	case llm.KindTooLong:
		return "Запрос слишком длинный для окна этой модели."
	case llm.KindNetwork:
		return "Нет связи с API."
	default:
		return "Модель ответила не по форме. Попробуйте ещё раз."
	}
}

// cleanText normalizes text typed into a textarea: browsers submit line
// breaks as CRLF, and NUL bytes cannot appear in a Ren'Py source file.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.ReplaceAll(s, "\x00", "")
	return strings.ToValidUTF8(s, "�")
}

// ---------- project context ----------

// who is how a speaker is shown: by the name the team gave the character,
// or, until someone does, by the raw code from the script.
type who struct {
	Code  string // character code, "" for narration and string-literal speakers
	Label string // name, or the speaker as written in the script
	Named bool
	Note  string
	Title string // tooltip
}

func describe(chars map[string]db.Character, speaker string) who {
	code := db.SpeakerCode(speaker)
	c := chars[code]
	if c.Name == "" {
		return who{Code: code, Label: speaker, Note: c.Note, Title: "Кто говорит: " + speaker}
	}
	title := c.Name + " (" + speaker + ")"
	if c.Note != "" {
		// a tooltip is for a glance: of a long description, its beginning
		note := strings.Join(strings.Fields(c.Note), " ")
		if r := []rune(note); len(r) > tooltipNoteLen {
			note = strings.TrimSpace(string(r[:tooltipNoteLen])) + "…"
		}
		title += " — " + note
	}
	return who{Code: code, Label: c.Name, Named: true, Note: c.Note, Title: title}
}

// Limits of what is typed on the context page and for the model, in
// characters. A character's description is as much for the model as for
// people — who she is, how she talks, whom she calls what — and takes room.
const (
	maxGameNotes     = 4000
	maxCharacterName = 80
	maxCharacterNote = 2000
	maxModelRules    = 4000
	tooltipNoteLen   = 200
)

// modelRules is what the team asks of a model in every project (the server
// page sets it).
func (s *Server) modelRules() string {
	rules, err := s.db.Setting(db.SettingModelRules)
	if err != nil {
		log.Printf("model rules: %v", err)
	}
	return rules
}

// contextURL is the project's context page; lang picks the glossary shown
// there, the one thing on it that is kept per language.
func contextURL(slug, lang string) string {
	v := url.Values{}
	if lang != "" {
		v.Set("lang", lang)
	}
	return withQuery("/"+slug+"/context", v)
}

// clip trims s and cuts it to at most n characters.
func clip(s string, n int) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, ""))
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
	}
	return s
}

func (s *Server) contextPage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	speakers, err := s.db.Speakers(p.ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	// the glossary is kept per language; the page edits the one in ?lang=
	langs, _ := s.db.ListLanguages(p.ID)
	lang := r.URL.Query().Get("lang")
	if !contains(langs, lang) {
		lang = ""
		if len(langs) > 0 {
			lang = langs[0]
		}
	}
	langTabs := make([]link, len(langs))
	for i, l := range langs {
		langTabs[i] = link{Label: l, URL: contextURL(p.Slug, l), Cur: l == lang}
	}
	terms, _ := s.db.Glossary(p.ID, lang)
	// room for new entries below the existing ones
	for i := 0; i < glossaryBlankRows; i++ {
		terms = append(terms, db.Term{})
	}
	s.page(w, r, "context", map[string]any{
		"Title":      "Контекст · " + p.Name,
		"Section":    "projects",
		"Project":    p,
		"Speakers":   speakers,
		"Lang":       lang,
		"LangTabs":   langTabs,
		"Terms":      terms,
		"BackURL":    projectURL(p.Slug, db.Filter{Lang: lang}, 1),
		"ContextURL": contextURL(p.Slug, lang),
		"NotesMax":   maxGameNotes,
		"NameMax":    maxCharacterName,
		"NoteMax":    maxCharacterNote,
	})
}

// contextSave stores the notes and the character list. Any member of the
// project may edit them: translators are the ones who know the characters.
func (s *Server) contextSave(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, false)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	codes, names, notes := r.PostForm["code"], r.PostForm["name"], r.PostForm["note"]
	if len(names) != len(codes) || len(notes) != len(codes) {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	chars := make([]db.Character, 0, len(codes))
	for i, code := range codes {
		if code == "" || len(code) > 100 {
			continue
		}
		chars = append(chars, db.Character{Code: code, Name: clip(names[i], maxCharacterName), Note: clip(cleanText(notes[i]), maxCharacterNote)})
	}
	about := strings.ReplaceAll(r.PostFormValue("about"), "\r\n", "\n")
	if err := s.db.SetProjectNotes(p.ID, clip(about, maxGameNotes)); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.db.SaveCharacters(p.ID, chars); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	// the glossary of the language the page was showing
	langs, _ := s.db.ListLanguages(p.ID)
	lang := r.URL.Query().Get("lang")
	if contains(langs, lang) {
		terms, translations, termNotes := r.PostForm["g_term"], r.PostForm["g_translation"], r.PostForm["g_note"]
		if len(translations) != len(terms) || len(termNotes) != len(terms) {
			s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
			return
		}
		glossary := make([]db.Term, 0, len(terms))
		for i := range terms {
			if term := clip(terms[i], 100); term != "" {
				glossary = append(glossary, db.Term{Term: term, Translation: clip(translations[i], 200), Note: clip(termNotes[i], 200)})
			}
		}
		if err := s.db.SaveGlossary(p.ID, lang, glossary); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
	}

	s.setFlash(w, "ok", "Контекст сохранён.")
	http.Redirect(w, r, contextURL(p.Slug, lang), http.StatusSeeOther)
}

// glossaryFor returns the glossary terms that occur in a source text and have
// a translation into lang.
func (s *Server) glossaryFor(projectID int64, lang, source string) []db.Term {
	all, _ := s.db.Glossary(projectID, lang)
	var out []db.Term
	for _, t := range db.MatchTerms(all, source) {
		if t.Translation != "" {
			out = append(out, t)
		}
	}
	return out
}

// ---------- search and replace ----------

// replaceOptions reads the search-and-replace form.
func replaceOptions(v url.Values) db.ReplaceOptions {
	return db.ReplaceOptions{
		Find:      cleanText(v.Get("find")),
		Replace:   cleanText(v.Get("replace")),
		MatchCase: v.Get("case") == "1",
		WholeWord: v.Get("word") == "1",
		File:      v.Get("file"),
	}
}

// marked renders text with the given stretches highlighted.
func marked(text string, spans []db.Span, class string) template.HTML {
	var b strings.Builder
	last := 0
	for _, s := range spans {
		if s.Start < last || s.End > len(text) {
			continue
		}
		b.WriteString(template.HTMLEscapeString(text[last:s.Start]))
		b.WriteString(`<mark class="` + class + `">`)
		b.WriteString(template.HTMLEscapeString(text[s.Start:s.End]))
		b.WriteString(`</mark>`)
		last = s.End
	}
	b.WriteString(template.HTMLEscapeString(text[last:]))
	return template.HTML(b.String())
}

// replacePage is the search-and-replace form and, once something is searched
// for, a preview of every translation it would change.
func (s *Server) replacePage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	lang, langs, ok := s.language(w, r, p)
	if !ok {
		return
	}
	o := replaceOptions(r.URL.Query())

	type hit struct {
		db.ReplaceHit
		URL           string
		Before, After template.HTML
	}
	var shown []hit
	total, occurrences := 0, 0
	if lang != "" && o.Find != "" {
		hits, err := s.db.FindReplace(p.ID, lang, o)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		total = len(hits)
		for i, h := range hits {
			occurrences += h.Count
			if i < replaceShown {
				shown = append(shown, hit{h, stringURL(p.Slug, h.Num, db.Filter{Lang: lang}),
					marked(h.Before, h.Old, "old"), marked(h.After, h.New, "new")})
			}
		}
	}
	// the same search in another language
	langTabs := make([]link, len(langs))
	for i, l := range langs {
		langTabs[i] = link{Label: l, URL: withQuery(toolURL(p.Slug, l, "replace"), r.URL.Query()), Cur: l == lang}
	}
	files, _, _ := s.db.FileStats(p.ID, lang)
	s.page(w, r, "replace", map[string]any{
		"Title":       "Найти и заменить · " + p.Name,
		"Section":     "projects",
		"Project":     p,
		"Lang":        lang,
		"LangTabs":    langTabs,
		"ReplaceURL":  toolURL(p.Slug, lang, "replace"),
		"O":           o,
		"Files":       files,
		"Searched":    o.Find != "",
		"Hits":        shown,
		"Total":       total,
		"Occurrences": occurrences,
		"BackURL":     projectURL(p.Slug, db.Filter{Lang: lang}, 1),
	})
}

// replaceApply carries the replacement out. It is computed again here from
// the same form, so what is replaced is what matches now, not what a preview
// showed a while ago.
func (s *Server) replaceApply(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r, true)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
		return
	}
	lang, _, ok := s.language(w, r, p)
	if !ok {
		return
	}
	o := replaceOptions(r.PostForm)
	back := toolURL(p.Slug, lang, "replace")
	if o.Find == "" {
		s.setFlash(w, "err", "Укажите, что искать.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if s.backupKeep > 0 {
		s.backupIfOlder(backupBeforeBulk)
	}
	n, occurrences, err := s.db.ApplyReplace(p.ID, lang, o, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if n == 0 {
		s.setFlash(w, "err", "Ничего не заменено: совпадений нет.")
	} else {
		s.setFlash(w, "ok", fmt.Sprintf("Заменено: %s в %s. Прежний текст каждого есть в истории строки.",
			plural(occurrences, "вхождение", "вхождения", "вхождений"), plural(n, "переводе", "переводах", "переводах")))
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) stringSave(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	u := s.currentUser(r)
	cur, err := s.db.TranslationFor(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}

	text := cleanText(r.FormValue("text"))
	if len(text) > maxTranslation {
		// every version goes into the history, and the editor compares it with the rest
		s.setFlash(w, "err", fmt.Sprintf("Перевод не сохранён: он длиннее %d КБ. Строка игры столько не вмещает — проверьте, не вставилось ли лишнее.", maxTranslation>>10))
		http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
		return
	}

	action := r.FormValue("action") // save | next | approve | approve_next | unapprove
	status := "translated"
	switch {
	case action == "approve" || action == "approve_next":
		status = "approved"
	case action == "unapprove":
	case cur.Status == "approved" && text == cur.Text:
		status = "approved" // saving without changes keeps the approval
	}
	if text == "" {
		status = "untranslated"
	}

	// a model's translation saved as it is has been read by a person: it
	// becomes theirs, with a version in the history to say who took it
	if text != cur.Text || status != cur.Status || cur.Machine {
		if err := s.db.SetTranslation(row.ID, f.Lang, text, status, u.ID, db.SourceEdit); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		switch {
		case status == "approved" && cur.Status != "approved":
			s.setFlash(w, "toast", "Одобрено")
		case text == "" && cur.Text != "":
			s.setFlash(w, "toast", "Перевод очищен")
		default:
			s.setFlash(w, "toast", "Сохранено")
		}
	}

	if action == "next" || action == "approve_next" {
		next, _ := s.db.NextMatch(row, f)
		if next == 0 {
			s.setFlash(w, "ok", "Это была последняя строка списка.")
			nav, _ := s.db.Navigate(row, f)
			http.Redirect(w, r, projectURL(p.Slug, f, nav.Pos/perPage+1), http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, stringURL(p.Slug, next, f), http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

// versionAuthor says who or what made a version of a translation.
func versionAuthor(v db.Version) string {
	switch v.Source {
	case db.SourceImport:
		if v.User != "" {
			return "импорт · " + v.User
		}
		return "импорт"
	case db.SourceInitial:
		if v.User != "" {
			return v.User + " · до ведения истории"
		}
		return "до ведения истории"
	case db.SourceReplace:
		if v.User != "" {
			return v.User + " · поиск и замена"
		}
		return "поиск и замена"
	case db.SourceRestore:
		if v.User != "" {
			return v.User + " · возврат версии"
		}
		return "возврат версии"
	case db.SourceMachine:
		if v.User != "" {
			return "модель · запустил " + v.User
		}
		return "модель"
	case db.SourceAuto:
		if v.User != "" {
			return "автоподстановка · " + v.User
		}
		return "автоподстановка"
	case db.SourceRevert:
		if v.User != "" {
			return v.User + " · откат правок"
		}
		return "откат правок"
	}
	if v.User != "" {
		return v.User
	}
	return "пользователь удалён"
}

// stringRestore brings an earlier version of a translation back. The current
// text is not lost: it stays in the history as a version of its own.
func (s *Server) stringRestore(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	id, _ := strconv.ParseInt(r.FormValue("version"), 10, 64)
	v, err := s.db.VersionByID(id)
	if err != nil || v.StringID != row.ID || v.Language != f.Lang {
		s.fail(w, r, http.StatusNotFound, "У этой строки нет такой версии.")
		return
	}
	cur, err := s.db.TranslationFor(row.ID, f.Lang)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if v.Text != cur.Text {
		// a restored text is a translation again, to be approved anew
		if err := s.db.SetTranslation(row.ID, f.Lang, v.Text, "translated", s.currentUser(r).ID, db.SourceRestore); err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		s.setFlash(w, "toast", "Версия возвращена")
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

// stringObsolete marks one string as gone from the game, or brings it back,
// by hand — for what a sync cannot know, such as a file deleted from the game.
func (s *Server) stringObsolete(w http.ResponseWriter, r *http.Request) {
	p, row, f, _, ok := s.stringCtx(w, r)
	if !ok {
		return
	}
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Это может делать только админ.")
		return
	}
	obsolete := r.FormValue("value") == "1"
	if err := s.db.SetObsolete(row.ID, obsolete); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if obsolete {
		s.setFlash(w, "toast", "Строка помечена устаревшей")
	} else {
		s.setFlash(w, "toast", "Строка возвращена в работу")
	}
	http.Redirect(w, r, stringURL(p.Slug, row.Num, f), http.StatusSeeOther)
}

// ---------- server page & backups ----------

func (s *Server) adminServer(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	type backup struct {
		Name string
		Size string
		Time string // UTC, as the timestamps from the database
	}
	list, err := db.ListBackups(s.backupDir)
	if err != nil {
		log.Printf("backup: %v", err)
	}
	backups := make([]backup, len(list))
	for i, b := range list {
		backups[i] = backup{b.Name, fileSize(b.Size), b.Time.UTC().Format("2006-01-02 15:04:05")}
	}
	dir, err := filepath.Abs(s.backupDir)
	if err != nil {
		dir = s.backupDir
	}
	model := ""
	if s.llm != nil {
		model = s.llm.Describe()
	}
	quota, _ := s.db.SuggestQuota()
	usage, err := s.db.SuggestionsOn(db.Today())
	if err != nil {
		log.Printf("model usage: %v", err)
	}
	more := 0
	if len(usage) > usageShown {
		usage, more = usage[:usageShown], len(usage)-usageShown
	}
	s.page(w, r, "admin_server", map[string]any{
		"Title":     "Сервер",
		"Section":   "server",
		"Backups":   backups,
		"BackupDir": dir,
		"Keep":      s.backupKeep,
		"Model":     model,
		"Rules":     s.modelRules(),
		"RulesMax":  maxModelRules,
		"Quota":     quota,
		"QuotaMax":  maxSuggestQuota,
		"Usage":     usage,
		"UsageMore": more,
		"Version":   s.version,
	})
}

// Limits of the model's suggestions on the Server page.
const (
	maxSuggestQuota = 100000 // suggestions a day; more is no limit, and 0 says so
	usageShown      = 10     // people listed with today's count, the rest summed up
)

// modelQuotaSave sets how many suggestions of the model a translator may ask
// for a day (see db.TakeSuggestion).
func (s *Server) modelQuotaSave(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(r.PostFormValue("quota")))
	if err != nil || n < 0 || n > maxSuggestQuota {
		s.setFlash(w, "err", fmt.Sprintf("Лимит — число от 0 до %d; 0 — без ограничения.", maxSuggestQuota))
		http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
		return
	}
	was, _ := s.db.SuggestQuota()
	if err := s.db.SetSuggestQuota(n); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if n != was {
		s.audit(r, "model quota set", "daily=%d was=%d", n, was)
	}
	if n == 0 {
		s.setFlash(w, "ok", "Подсказки модели больше не ограничены.")
	} else {
		s.setFlash(w, "ok", fmt.Sprintf("Лимит сохранён: переводчику — %s модели в сутки.", plural(n, "подсказка", "подсказки", "подсказок")))
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

// modelRulesSave stores what the model is told in every project. Admins
// only: it changes what every translator's suggestions come out like.
func (s *Server) modelRulesSave(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	rules := clip(cleanText(r.PostFormValue("rules")), maxModelRules)
	was := s.modelRules()
	if err := s.db.SetSetting(db.SettingModelRules, rules); err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if rules != was {
		s.audit(r, "model rules set", "chars=%d", utf8.RuneCountInString(rules))
	}
	if rules == "" {
		s.setFlash(w, "ok", "Общих указаний для модели больше нет.")
	} else {
		s.setFlash(w, "ok", "Указания сохранены. Модель получит их со следующего запроса; перевод файла, который уже идёт, закончится с прежними.")
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

func (s *Server) backupNow(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	b, err := func() (db.BackupFile, error) {
		s.backupMu.Lock()
		defer s.backupMu.Unlock() // a panic in the copy must not leave every later copy waiting
		return s.db.BackupContext(r.Context(), s.backupDir, s.backupKeep)
	}()
	if err != nil {
		log.Printf("backup: %v", err)
		s.setFlash(w, "err", "Не удалось сделать копию: "+err.Error())
	} else {
		s.audit(r, "backup made", "file=%s", b.Name)
		s.setFlash(w, "ok", "Копия создана: "+b.Name)
	}
	http.Redirect(w, r, "/admin/server", http.StatusSeeOther)
}

func (s *Server) backupDownload(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	// every account's password hash goes with it: the password again
	if !s.confirmed(w, r, "/admin/server") {
		return
	}
	name := r.PathValue("name")
	path := filepath.Join(s.backupDir, name)
	if !db.IsBackupName(name) { // also keeps the path inside the backup directory
		s.fail(w, r, http.StatusNotFound, "Такой копии нет.")
		return
	}
	if _, err := os.Stat(path); err != nil {
		s.fail(w, r, http.StatusNotFound, "Такой копии нет.")
		return
	}
	// every account's password hash and every session goes with it
	s.audit(r, "backup downloaded", "file=%s", name)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
	w.Header().Set("Content-Type", "application/vnd.sqlite3")
	allowLong(w, false)
	http.ServeFile(w, r, path)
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

// ---------- admin ----------

func (s *Server) adminUsers(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	users, _ := s.db.ListUsers()
	byUser, _ := s.db.AllUserProjects()
	type row struct {
		db.User
		Projects  []db.Project
		RemovedAt string // when a request nobody answers goes (StartHousekeeping)
	}
	rows := make([]row, 0, len(users))
	pending := 0
	for _, u := range users {
		projs := byUser[u.ID]
		removed := ""
		if at, err := time.Parse(time.DateTime, u.AppliedAt); err == nil && u.Role == "pending" {
			removed = at.Add(pendingKept).Format(time.DateTime)
		}
		rows = append(rows, row{u, projs, removed})
		if u.Role == "pending" {
			pending++
		}
	}
	invites, err := s.db.OpenInvites()
	if err != nil {
		log.Printf("invites: %v", err)
	}
	s.page(w, r, "admin_users", map[string]any{
		"Title":   "Пользователи",
		"Section": "users",
		"Users":   rows,
		"Pending": pending,
		"Me":      s.currentUser(r).ID,
		"Mode":    s.registrationMode(),
		"Invites": invites,
		"Program": Program(),
	})
}

func (s *Server) setRole(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	// giving and taking rights asks for the password again; keeping a
	// request waiting does not
	if r.FormValue("keep") == "" && !s.confirmed(w, r, "/admin/users") {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	role := r.FormValue("role")
	target, err := s.db.UserByID(id)
	switch {
	case err != nil:
		s.setFlash(w, "err", "Такого пользователя нет.")
	case r.FormValue("keep") != "":
		// "не удалять": a request kept waiting by an admin is no longer one
		// that runs out — if it is still a request: another admin may have
		// answered it meanwhile, and that answer stands
		if !s.db.IsApplicant(id) {
			s.setFlash(w, "err", fmt.Sprintf("Заявки %s уже нет — роль не изменена.", target.Username))
		} else if err := s.db.SetUserRole(id, "pending"); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.setFlash(w, "ok", fmt.Sprintf("%s ждёт дальше: заявку не удалят через две недели.", target.Username))
		}
	case role != "admin" && role != "translator" && role != "pending":
		s.setFlash(w, "err", "Неизвестная роль.")
	case target.Role == role:
	default:
		if target.Role == "admin" {
			if n, _ := s.db.CountAdmins(); n <= 1 {
				s.setFlash(w, "err", "Это единственный админ. Сначала назначьте админом кого-то ещё.")
				break
			}
		}
		if err := s.db.SetUserRole(id, role); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.audit(r, "role changed", "account=%s role=%s was=%s", loggedName(target.Username), role, target.Role)
			s.setFlash(w, "ok", fmt.Sprintf("Роль %s: %s.", target.Username, roleLabel(role)))
		}
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- a person's edits ----------

// editsShown is how many of a person's versions their page lists.
const editsShown = 300

// editsSince reads the day a person's page starts from, "ГГГГ-ММ-ДД" in
// UTC, as a time.DateTime; "" with ok for none given, !ok for one that is
// not a day.
func editsSince(day string) (since string, ok bool) {
	if day == "" {
		return "", true
	}
	t, err := time.Parse(time.DateOnly, day)
	if err != nil {
		return "", false
	}
	return t.Format(time.DateTime), true
}

func editsURL(id int64, day string) string {
	v := url.Values{}
	if day != "" {
		v.Set("since", day)
	}
	return withQuery("/admin/users/"+strconv.FormatInt(id, 10)+"/edits", v)
}

// userEdits lists what one person changed in translations, newest first,
// and offers to undo it.
func (s *Server) userEdits(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := s.db.UserByID(id)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Такого пользователя нет.")
		return
	}
	day := r.URL.Query().Get("since")
	since, ok := editsSince(day)
	if !ok {
		day, since = "", ""
	}
	edits, total, err := s.db.UserEdits(id, since, editsShown)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	type row struct {
		db.Edit
		URL string
		How string // how the version was made, when not in the editor
	}
	rows := make([]row, len(edits))
	for i, e := range edits {
		rows[i] = row{Edit: e, URL: stringURL(e.Slug, e.Num, db.Filter{Lang: e.Language})}
		if e.Source != db.SourceEdit {
			rows[i].How = versionAuthor(db.Version{Source: e.Source})
		}
	}
	s.page(w, r, "user_edits", map[string]any{
		"Title":   "Правки · " + target.Username,
		"Section": "users",
		"Target":  target,
		"Edits":   rows,
		"Total":   total,
		"Shown":   len(rows),
		"Since":   day,
		"Today":   time.Now().UTC().Format(time.DateOnly),
		"Backups": s.backupKeep > 0,
	})
}

// revertEdits undoes what one person changed since a day (see
// db.RevertEdits). A copy of the database is made first.
func (s *Server) revertEdits(w http.ResponseWriter, r *http.Request) {
	if !s.isAdmin(s.currentUser(r)) {
		s.fail(w, r, http.StatusForbidden, "Эта страница только для админов.")
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	target, err := s.db.UserByID(id)
	if err != nil {
		s.fail(w, r, http.StatusNotFound, "Такого пользователя нет.")
		return
	}
	day := r.FormValue("since")
	since, ok := editsSince(day)
	back := editsURL(id, day)
	if !ok || since == "" {
		s.setFlash(w, "err", "Выберите день, с которого откатить правки.")
		http.Redirect(w, r, back, http.StatusSeeOther)
		return
	}
	if s.backupKeep > 0 {
		if err := s.backupIfOlder(backupBeforeBulk); err != nil {
			s.setFlash(w, "err", "Не удалось сделать копию базы перед откатом, поэтому ничего не изменено: "+err.Error())
			http.Redirect(w, r, back, http.StatusSeeOther)
			return
		}
	}
	reverted, left, err := s.db.RevertEdits(id, since, s.currentUser(r).ID)
	if err != nil {
		s.fail(w, r, http.StatusInternalServerError, err.Error())
		return
	}
	if reverted > 0 {
		s.audit(r, "edits reverted", "account=%s since=%s strings=%d left=%d", loggedName(target.Username), day, reverted, left)
	}
	msg := fmt.Sprintf("Правки %s с %s откачены: %s.", target.Username, day, plural(reverted, "перевод", "перевода", "переводов"))
	if reverted == 0 {
		msg = fmt.Sprintf("Откатывать нечего: с %s нет переводов, где последняя версия — от %s.", day, target.Username)
	}
	if left > 0 {
		msg += " " + fmt.Sprintf("Не тронуто: %s — их потом меняли другие или их уже откатили.", plural(left, "перевод", "перевода", "переводов"))
	}
	s.setFlash(w, "ok", msg)
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *Server) deleteUser(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	if !s.isAdmin(u) {
		s.fail(w, r, http.StatusForbidden, "Управлять пользователями могут только админы.")
		return
	}
	if !s.confirmed(w, r, "/admin/users") {
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if id == u.ID {
		s.setFlash(w, "err", "Нельзя удалить собственный аккаунт.")
	} else if target, err := s.db.UserByID(id); err == nil {
		if err := s.db.DeleteUser(id); err != nil {
			s.setFlash(w, "err", err.Error())
		} else {
			s.audit(r, "account deleted", "account=%s role=%s", loggedName(target.Username), target.Role)
			s.setFlash(w, "ok", "Пользователь "+target.Username+" удалён.")
		}
	}
	http.Redirect(w, r, "/admin/users", http.StatusSeeOther)
}

// ---------- account ----------

func (s *Server) accountForm(w http.ResponseWriter, r *http.Request) {
	s.page(w, r, "account", map[string]any{"Title": "Аккаунт", "Section": "account", "MinPassword": minPassword})
}

func (s *Server) accountSave(w http.ResponseWriter, r *http.Request) {
	u := s.currentUser(r)
	username := strings.TrimSpace(r.FormValue("username"))
	current := r.FormValue("current_password")
	newPass := r.FormValue("new_password")
	back := func(kind, msg string) {
		s.setFlash(w, kind, msg)
		http.Redirect(w, r, "/account", http.StatusSeeOther)
	}

	if !reUsername.MatchString(username) {
		back("err", "Имя пользователя: 3–32 символа, только латинские буквы, цифры и _ . -")
		return
	}
	if username == u.Username && newPass == "" {
		back("ok", "Менять нечего.")
		return
	}
	if newPass != "" {
		if problem := PasswordProblem(newPass, username); problem != "" {
			back("err", problem)
			return
		}
	}
	checked, problem, done := s.checkPassword(w, r, u, current)
	if done {
		return
	} else if problem != "" {
		back("err", problem)
		return
	}
	// the password was given: actions that ask for it again need it not now
	_ = s.db.ConfirmSession(s.sessionToken(r), time.Now())
	// a new name must not be the password either
	if newPass == "" && strings.EqualFold(current, username) {
		back("err", "Имя пользователя не должно совпадать с паролем.")
		return
	}
	if username != u.Username {
		if other, err := s.db.UserByName(username); err == nil && other.ID != u.ID {
			back("err", "Это имя уже занято.")
			return
		}
	}
	var newHash []byte
	if newPass != "" {
		release, ok := s.passwordSlot(w, r)
		if !ok {
			return
		}
		var err error
		newHash, err = bcrypt.GenerateFromPassword([]byte(newPass), bcrypt.DefaultCost)
		release()
		if err != nil {
			back("err", "Новый пароль слишком длинный.")
			return
		}
	}

	// the password first: if another was set meanwhile, nothing changes
	if newHash != nil {
		// only over the password just checked: if another was set meanwhile
		// ("locale passwd", another browser), that one stands
		changed, err := s.db.ChangePassword(u.ID, checked, string(newHash))
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, err.Error())
			return
		}
		if !changed {
			msg := "Пароль этого аккаунта только что сменили в другом месте, поэтому новый не сохранён."
			if username != u.Username {
				msg = "Пароль этого аккаунта только что сменили в другом месте, поэтому ни новый пароль, ни новое имя не сохранены."
			}
			back("err", msg+" Если вход завершился, войдите с тем паролем.")
			return
		}
		// whoever got hold of the old password, or of a session, is out now,
		// and no browser is known to the account any more; this one stays
		// logged in and known
		if c, err := r.Cookie(s.sessionCookie()); err == nil {
			if err := s.db.EndOtherSessions(u.ID, c.Value); err != nil {
				log.Printf("account %s: ending other sessions: %v", u.Username, err)
			}
		}
		codes, _ := s.db.Codes(u.ID)
		s.markDevice(w, r, u.ID, deviceProof(string(newHash), codes))
		s.audit(r, "password changed", "")
	}
	if username != u.Username {
		if err := s.db.UpdateUsername(u.ID, username); err != nil {
			msg := "Это имя уже занято."
			if newHash != nil {
				msg = "Пароль сменён, вход на других устройствах завершён. А имя уже занято — выберите другое."
			}
			back("err", msg)
			return
		}
		s.audit(r, "name changed", "new=%s", loggedName(username))
	}
	if newHash != nil {
		back("ok", "Сохранено. Вход на других устройствах завершён.")
		return
	}
	back("ok", "Сохранено.")
}
