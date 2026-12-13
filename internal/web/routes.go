package web

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"locale/internal/db"
)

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
//	/{project}/settings                 the forms that set the project up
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
		case "settings":
			h = pick(s.projectSettings, nil)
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
			if r.URL.Query().Get("scope") == db.RunScopeProject {
				post := s.startProjectTranslate
				if r.URL.Query().Get("resume") == "1" {
					post = s.resumeProjectTranslate
				}
				lang, h = seg[1], pick(s.projectTranslateStatus, post)
			} else {
				lang, h = seg[1], pick(s.fileTranslateStatus, s.fileTranslateStart)
			}
		case seg[2] == "review":
			post := s.startReviewA
			if r.URL.Query().Get("resume") == "1" {
				post = s.resumeReviewA
			}
			lang, h = seg[1], pick(s.projectReviewStatus, post)
		case seg[2] == "autofill":
			lang, h = seg[1], pick(nil, s.autoFill)
		case seg[2] == "approve":
			lang, h = seg[1], pick(nil, s.approveMany)
		case seg[2] == "clear":
			lang, h = seg[1], pick(nil, s.clearMany)
		case seg[2] == "merge-duplicates":
			lang, h = seg[1], pick(nil, s.mergeDuplicates)
		default:
			lang, num, h = seg[1], seg[2], pick(s.stringEdit, nil)
		}
	case 4:
		lang, num = seg[1], seg[2]
		switch {
		case seg[2] == "translate":
			num = ""
			switch seg[3] {
			case "stop":
				if r.URL.Query().Get("scope") == db.RunScopeProject {
					h = pick(nil, s.stopProjectTranslate)
				} else {
					h = pick(nil, s.fileTranslateStop)
				}
			case "abandon":
				h = pick(nil, s.abandonProjectTranslate)
			}
		case seg[2] == "review":
			num = ""
			switch seg[3] {
			case "stop":
				h = pick(nil, s.stopReviewA)
			case "abandon":
				h = pick(nil, s.abandonReviewA)
			case "b":
				post := s.startReviewB
				if r.URL.Query().Get("resume") == "1" {
					post = s.resumeReviewB
				}
				h = pick(s.projectReviewStatus, post)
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
	case 5:
		if seg[2] == "review" {
			lang = seg[1]
			switch {
			case seg[3] == "b" && seg[4] == "stop":
				h = pick(nil, s.stopReviewB)
			case seg[3] == "b" && seg[4] == "abandon":
				h = pick(nil, s.abandonReviewB)
			case seg[4] == "accept":
				num, h = seg[3], pick(nil, s.acceptFinding)
			case seg[4] == "reject":
				num, h = seg[3], pick(nil, s.rejectFinding)
			case seg[4] == "dismiss":
				num, h = seg[3], pick(nil, s.dismissOpenFinding)
			}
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
	case "untranslated", "translated", "approved", db.StatusObsolete, db.StatusErrors, db.StatusWarnings, db.StatusMachine, db.StatusReview, db.StatusDuplicates:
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
