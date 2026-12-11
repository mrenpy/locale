package web

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// What the server tells those who keep it running.
//
// Security events are always written to the log, one line each, as
// "audit: event: ip=… user=… key=value…" (README lists them): who was let
// in, who got or lost which rights, what goes into the game as code, what
// was deleted, which copy of the database left the server. The lines that
// start with "audit: " are all of them — and only they: text someone typed
// can be anywhere else in a line, never at its start. Failed attempts —
// login failed, login refused, session ended, password check failed — keep
// the lines they had: fail2ban reads them.
//
// Every request, with who made it, is logged only when asked for
// (ACCESS_LOG=1): the proxy in front of locale has an access log of its own,
// and this one adds the user to it.
//
// /healthz tells a monitor whether the server works.

// SetAccessLog turns the access log on. It must be called before Handler
// and LogRequests.
func (s *Server) SetAccessLog(on bool) { s.accessLog = on }

// ---------- audit ----------

// audit writes the line of a security event done by the user logged in.
// detail is "key=value …", with whatever someone typed in it passed through
// loggedName or logged first.
func (s *Server) audit(r *http.Request, event, format string, args ...any) {
	name := ""
	if u := s.currentUser(r); u != nil {
		name = u.Username
	}
	s.auditAs(r, name, event, fmt.Sprintf(format, args...))
}

// auditAs is audit for a request made before anyone is logged in: a login,
// a registration.
func (s *Server) auditAs(r *http.Request, name, event, detail string) {
	auditLine(s.clientIP(r).String(), name, event, detail)
}

func auditLine(ip, name, event, detail string) {
	if ip == "" {
		ip = "-"
	}
	if detail != "" {
		detail = " " + detail
	}
	log.Printf("audit: %s: ip=%s user=%s%s", event, ip, loggedName(name), detail)
}

// auditRunStart logs that a user started a persistent LLM run.
func (s *Server) auditRunStart(r *http.Request, kind, scope, lang string, runID int64) {
	s.audit(r, "llm run start", "kind=%s scope=%s lang=%s run=%d", kind, scope, lang, runID)
}

// auditRunResume logs that a user resumed a paused persistent LLM run.
func (s *Server) auditRunResume(r *http.Request, kind, scope, lang string, runID int64) {
	s.audit(r, "llm run start", "kind=%s scope=%s lang=%s run=%d resume=1", kind, scope, lang, runID)
}

// auditRunStop logs that a user stopped a persistent LLM run.
func (s *Server) auditRunStop(r *http.Request, kind string, runID int64, status string) {
	s.audit(r, "llm run stop", "kind=%s run=%d status=%s", kind, runID, status)
}

// auditRunFinish logs that a persistent LLM run ended in the background.
// ip and user are captured when the run starts because no HTTP request is
// alive when it finishes.
func (s *Server) auditRunFinish(ip, user, kind string, runID int64, status string, stringsCount int) {
	auditLine(ip, user, "llm run finish", fmt.Sprintf("kind=%s run=%d status=%s strings=%d", kind, runID, status, stringsCount))
}

// logged makes text someone typed — a project's name, a file's — safe for a
// log line, as loggedName does names: quoted, with control characters and
// line breaks escaped, and cut short.
func logged(text string) string {
	if r := []rune(text); len(r) > 120 {
		text = string(r[:120]) + "…"
	}
	return strconv.Quote(text)
}

// loggedPath is the path a request asked for, safe for a log line: escaped
// as in an address, so it brings no line break of its own, and cut short.
// The query is left out: invite links carry their secret in it. A request
// with no path — a scanner's CONNECT, an absolute address with nothing
// after the host — gets "-", so the fields after it keep their place.
func loggedPath(r *http.Request) string {
	p := r.URL.EscapedPath()
	if p == "" {
		return "-"
	}
	if len(p) > 200 {
		p = p[:200] + "…"
	}
	return p
}

// loggedMethod is the method of a request, safe for a log line. HTTP/1.1
// lets only a token through, but HTTP/2 also lets in spaces, quotes and
// bytes that are not UTF-8: a method with any of those is quoted. A long one
// is cut short.
func loggedMethod(r *http.Request) string {
	m := r.Method
	cut := len(m) > 16
	if cut {
		m = m[:16]
	}
	if !isToken(m) {
		m = strconv.Quote(m)
	}
	if cut {
		m += "…"
	}
	return m
}

// isToken says whether s is a token of HTTP (RFC 9110, 5.6.2).
func isToken(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0) {
			return false
		}
	}
	return s != ""
}

// ---------- the access log ----------

const ctxAccess ctxKey = "access"

// accessUser is where a handler notes who made a request, for its line in
// the access log: requireAuth for the pages behind it, the login,
// registration and logout pages for their own.
type accessUser struct{ name string }

// noteUser tells the access log who made the request.
func noteUser(r *http.Request, name string) {
	if a, ok := r.Context().Value(ctxAccess).(*accessUser); ok {
		a.name = name
	}
}

// accessWriter notes what went back: the status and how many bytes.
type accessWriter struct {
	http.ResponseWriter
	status int
	size   int64
}

func (a *accessWriter) WriteHeader(code int) {
	if a.status == 0 && code >= 200 { // 1xx are not the answer
		a.status = code
	}
	a.ResponseWriter.WriteHeader(code)
}

func (a *accessWriter) Write(b []byte) (int, error) {
	if a.status == 0 {
		a.status = http.StatusOK
	}
	n, err := a.ResponseWriter.Write(b)
	a.size += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController reach the connection (allowLong).
func (a *accessWriter) Unwrap() http.ResponseWriter { return a.ResponseWriter }

// LogRequests writes a line for every request once it is answered:
//
//	access: ip=203.0.113.7 user="ann" GET /Game/russian 200 5321 14ms
//
// user is - where no login was looked up: someone not logged in, the static
// files, a request refused before the pages. /healthz, asked every few
// seconds by a monitor, is left out. Handler has it already; the plain HTTP
// server that answers Let's Encrypt and sends the rest to HTTPS (TLS_DOMAIN)
// is put behind it by main, or its requests would go unseen.
func (s *Server) LogRequests(next http.Handler) http.Handler {
	if !s.accessLog {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		who := &accessUser{}
		aw := &accessWriter{ResponseWriter: w}
		answered := false
		// written even if the handler panics: net/http then logs the panic
		// without the user or the path, and drops the connection
		defer func() {
			status := aw.status
			switch {
			case status == 0 && !answered:
				status = http.StatusInternalServerError
			case status == 0:
				status = http.StatusOK // nothing written: net/http sends an empty 200
			}
			size := aw.size
			if r.Method == http.MethodHead {
				size = 0 // net/http sends no body for HEAD, whatever the handler wrote
			}
			user := "-"
			if who.name != "" {
				user = loggedName(who.name)
			}
			log.Printf("access: ip=%s user=%s %s %s %d %d %s", s.clientIP(r), user, loggedMethod(r), loggedPath(r),
				status, size, time.Since(start).Round(time.Millisecond))
		}()
		next.ServeHTTP(aw, r.WithContext(context.WithValue(r.Context(), ctxAccess, who)))
		answered = true
	})
}

// ---------- health ----------

// healthz tells a monitor whether the server works: "ok" once the database
// answers a read through the read pool (so a long write such as a backup or
// import does not cause false 503s), and 503 if it does not in healthWait.
// Anyone may ask, and it says nothing more: no version, nothing of what is
// in the database.
func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.healthWait)
	defer cancel()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := s.db.Healthy(ctx); err != nil {
		if r.Context().Err() != nil {
			return // whoever asked is gone
		}
		log.Printf("healthz: the database does not answer: %v", err)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, "база данных не отвечает\n")
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}
