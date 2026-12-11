package web

import (
	"errors"
	"log"
	"mime"
	"net/http"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// Limits for a server reachable from the internet.
//
// Whoever can reach the address can send a request, logged in or not, so
// nothing a request sends may cost the server more than a bound: how long it
// may take to send it, how big it may be, how much password hashing it may
// start. Each bound is well above what the team's own work needs.

const (
	// The connection: headers must arrive in 10 s, a request with its body in
	// 2 min, a response may take 3 min — longer than the editor's wait for the
	// model (llmTimeout) — and an idle keep-alive connection is closed after
	// 2 min. Uploads and downloads get more time of their own: see allowLong.
	headerTimeout = 10 * time.Second
	readTimeout   = 2 * time.Minute
	writeTimeout  = 3 * time.Minute
	idleTimeout   = 2 * time.Minute
	maxHeaderSize = 64 << 10

	// Uploads and downloads: a 256 MB folder over a slow connection, or the
	// full archive of a project with its attachments.
	longTransfer = time.Hour

	// Request bodies. The forms of /login, /register and /reset hold a name
	// or a key and a password; the largest form of the rest is the context page with its
	// notes, characters and a glossary. Uploads set their own limits.
	maxAnonForm = 16 << 10
	maxForm     = 4 << 20

	// The longest translation a string may be given, in bytes: a line of a
	// game is a few hundred; a whole chapter in one string is a mistake.
	maxTranslation = 64 << 10

	// How long a request waits for a free slot to check or hash a password
	// before it is told the server is busy.
	hashWait = 2 * time.Second

	// How long /healthz waits for the database before saying it does not
	// answer. A copy of the database or a big import holds it for seconds;
	// monitors wait about this long for an answer.
	healthWait = 10 * time.Second
)

// HTTPServer is the server that serves h on addr with the limits above. A
// bare http.ListenAndServe has none: a client could hold a connection for
// ever by sending its request a byte at a time.
func HTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: headerTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		MaxHeaderBytes:    maxHeaderSize,
	}
}

// allowLong gives a request that moves a lot of data more time than the
// server's timeouts allow. read is for uploads, and must be given before the
// body is read: on a request whose body has been read — any GET, for
// instance — a new read deadline would cancel the request when it passed.
func allowLong(w http.ResponseWriter, read bool) {
	rc := http.NewResponseController(w)
	t := time.Now().Add(longTransfer)
	if read {
		_ = rc.SetReadDeadline(t)
	}
	_ = rc.SetWriteDeadline(t)
}

// uploadPath says whether a POST goes to one of the forms that send files:
// those limit their bodies themselves, with room for whole folders.
func uploadPath(path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	if len(seg) != 2 {
		return false
	}
	switch seg[1] {
	case "import", "sync", "attachments":
		return true
	}
	return false
}

// limitBodies bounds what a POST may send. Only the upload forms may send
// files (multipart); the rest send a plain form, which is read here, up to
// its limit, so that the handlers find it parsed. A form that is too big is
// refused before any handler sees it.
func (s *Server) limitBodies(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || uploadPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		limit := int64(maxForm)
		if r.URL.Path == "/login" || r.URL.Path == "/login/code" || r.URL.Path == "/register" || r.URL.Path == "/reset" {
			limit = maxAnonForm
		}
		if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); strings.HasPrefix(kind, "multipart/") {
			s.fail(w, r, http.StatusUnsupportedMediaType, "Сюда файлы не отправляют.")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if err := r.ParseForm(); err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				s.fail(w, r, http.StatusRequestEntityTooLarge, "Слишком большой запрос.")
				return
			}
			s.fail(w, r, http.StatusBadRequest, "Форма повреждена.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hashSlotCount is how many passwords may be checked or hashed at once: as
// many as there are processors. bcrypt keeps a core busy for tens of
// milliseconds by design, and a few dozen requests a second to /login would
// otherwise take all of them.
func hashSlotCount() int { return max(2, runtime.NumCPU()) }

// passwordSlot waits, briefly, for a slot to check or hash a password in. It
// returns the function that frees the slot, or false when the server stays
// busy — then the answer has been written.
func (s *Server) passwordSlot(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	t := time.NewTimer(s.hashWait)
	defer t.Stop()
	select {
	case s.hashSlots <- struct{}{}:
		return func() { <-s.hashSlots }, true
	case <-t.C:
	case <-r.Context().Done():
	}
	w.Header().Set("Retry-After", "5")
	s.fail(w, r, http.StatusServiceUnavailable, "Сервер занят. Попробуйте ещё раз через несколько секунд.")
	return nil, false
}

// background runs fn in its own goroutine, which the server waits for when
// it stops. A panic in it is logged and ends that goroutine only: outside a
// request nothing else would catch it, and it would take the whole server
// down.
func (s *Server) background(name string, fn func()) {
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		defer func() {
			if p := recover(); p != nil {
				log.Printf("%s: panic: %v\n%s", name, p, debug.Stack())
			}
		}()
		fn()
	}()
}

// Close stops what the server does on its own — the daily backups and the
// model's runs over files — and waits for it, so that the database can be
// closed after. A run that is stopped keeps what it has translated; started
// again, it goes on from there. Requests are the http.Server's to finish.
func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.stop)
		if s.stopCancel != nil {
			s.stopCancel()
		}
	})
	s.jobsMu.Lock()
	var runningFiles []*fileJob
	for _, job := range s.fileJobs {
		runningFiles = append(runningFiles, job)
	}
	var runningRuns []*runJob
	for _, job := range s.runJobs {
		runningRuns = append(runningRuns, job)
	}
	s.jobsMu.Unlock()
	for _, job := range runningFiles {
		job.cancel()
	}
	for _, job := range runningRuns {
		if job.cancel != nil {
			job.cancel()
		}
	}
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		log.Printf("stop: background work did not end in 30 s")
	}
}
