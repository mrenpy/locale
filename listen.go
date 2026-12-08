package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/acme/autocert"
	"golang.org/x/net/idna"

	"locale/internal/web"
)

// How locale is reached.
//
// Three ways, chosen by the environment:
//
//   - plain HTTP on ADDR (":8080") — at home or in an office;
//   - behind a proxy that serves HTTPS, such as Caddy: PUBLIC_URL says the
//     address people open, ADDR is a local port only the proxy reaches, and
//     TRUSTED_PROXIES names the proxy, so that the clients' addresses are
//     known;
//   - HTTPS of its own: TLS_DOMAIN names the domain, and locale gets its
//     certificate from Let's Encrypt itself, serving HTTPS on HTTPS_ADDR
//     (":443") and, on HTTP_ADDR (":80"), the certificate checks and a
//     redirect to HTTPS.

type netConfig struct {
	addr                string // plain HTTP: the app's own port, or the one the proxy reaches
	domains             []string
	email               string // the contact of the Let's Encrypt account; may be empty
	httpsAddr, httpAddr string
	web                 web.Network
	notes               []string // what is worth a line in the log at start
}

func netConfigFrom(getenv func(string) string) (netConfig, error) {
	or := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}
	c := netConfig{
		addr:      or("ADDR", ":8080"),
		httpsAddr: or("HTTPS_ADDR", ":443"),
		httpAddr:  or("HTTP_ADDR", ":80"),
		email:     strings.TrimSpace(getenv("TLS_EMAIL")),
	}
	for _, d := range strings.FieldsFunc(getenv("TLS_DOMAIN"), func(r rune) bool { return r == ',' || r == ' ' }) {
		name, err := domainName(d)
		if err != nil {
			return c, fmt.Errorf("TLS_DOMAIN=%q: %w", d, err)
		}
		c.domains = append(c.domains, name)
	}
	proxies, err := web.ParseProxies(getenv("TRUSTED_PROXIES"))
	if err != nil {
		return c, fmt.Errorf("TRUSTED_PROXIES: %w", err)
	}
	c.web.TrustedProxies = proxies
	if raw := strings.TrimSpace(getenv("PUBLIC_URL")); raw != "" {
		origin, secure, err := web.ParsePublicURL(raw)
		if err != nil {
			return c, fmt.Errorf("PUBLIC_URL: %w", err)
		}
		c.web.PublicOrigin, c.web.Secure = origin, secure
	}

	if len(c.domains) > 0 {
		if c.web.PublicOrigin != "" && !c.web.Secure {
			return c, fmt.Errorf("PUBLIC_URL=%q: with TLS_DOMAIN locale is served over HTTPS, so the address starts with https://", c.web.PublicOrigin)
		}
		c.web.Secure = true
		if c.web.PublicOrigin == "" {
			c.web.PublicOrigin = "https://" + c.domains[0]
			// a port other than 443 is the one people use, unless a router
			// forwards 443 to it — then PUBLIC_URL says so
			if port := portOf(c.httpsAddr); port != "443" && port != "" {
				c.web.PublicOrigin += ":" + port
				c.notes = append(c.notes, fmt.Sprintf("HTTPS is on port %s, so plain HTTP sends people to %s; if a router forwards port 443 to it, set PUBLIC_URL=https://%s", port, c.web.PublicOrigin, c.domains[0]))
			}
		}
		if getenv("ADDR") != "" {
			c.notes = append(c.notes, "ADDR is not used with TLS_DOMAIN: HTTPS is served on HTTPS_ADDR, and HTTP (certificate checks, redirect) on HTTP_ADDR")
		}
		if portOf(c.httpsAddr) != "443" && (c.httpAddr == "off" || portOf(c.httpAddr) != "80") {
			c.notes = append(c.notes, "Let's Encrypt checks the domain on ports 443 and 80 only: unless a router forwards them to HTTPS_ADDR or HTTP_ADDR, no certificate can be issued")
		}
		return c, nil
	}

	local := loopback(c.addr)
	switch {
	case c.web.Secure && !local:
		c.notes = append(c.notes, fmt.Sprintf("plain HTTP on %s can be reached from outside, past the HTTPS proxy: set ADDR=127.0.0.1:8080 so that only the proxy reaches locale", c.addr))
	case !c.web.Secure && !local:
		c.notes = append(c.notes, fmt.Sprintf("serving plain HTTP on %s: fine on a home or office network; on the internet use HTTPS (README, «HTTPS»)", c.addr))
	}
	if c.web.Secure && len(proxies) == 0 {
		// every request would seem to come from the proxy: one failed-login
		// count for the whole internet, and nobody's address in the log
		return c, errors.New("PUBLIC_URL is https, so a proxy serves HTTPS in front of locale: set TRUSTED_PROXIES to its address (127.0.0.1,::1 for one on this machine), or every request will seem to come from it")
	}
	switch {
	case !c.web.Secure && len(proxies) > 0:
		c.notes = append(c.notes, "TRUSTED_PROXIES names a proxy, but PUBLIC_URL does not start with https://: if the proxy serves HTTPS, set PUBLIC_URL=https://…, or the login cookie is also sent over plain HTTP; if it passes a Host of its own, set PUBLIC_URL anyway, or forms will be refused as sent from another site")
	}
	return c, nil
}

// domainName checks a name to get a certificate for and returns it as DNS
// has it: Cyrillic names, for instance, in their xn-- form.
func domainName(raw string) (string, error) {
	d := strings.TrimSuffix(strings.TrimSpace(raw), ".")
	if strings.ContainsAny(d, ":/@*") {
		return "", errors.New("want a domain name such as locale.example.com, without https://, a port or *")
	}
	if _, err := netip.ParseAddr(d); err == nil {
		return "", errors.New("certificates are given for domain names, not IP addresses: point a domain at the server")
	}
	ascii, err := dnsNames.ToASCII(d)
	if err != nil || !strings.Contains(ascii, ".") {
		return "", errors.New("want a domain name such as locale.example.com")
	}
	return ascii, nil
}

// dnsNames converts and checks names as DNS has them: lower case, xn-- for
// letters outside ASCII, and no empty labels or labels over 63 characters.
var dnsNames = idna.New(idna.MapForLookup(), idna.BidiRule(), idna.VerifyDNSLength(true), idna.Transitional(false))

// loopback says whether addr is reachable from this machine only.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.IsLoopback()
}

// portOf is the port of addr as a number, also when it is written by name
// (":https"); "" when there is none to be had.
func portOf(addr string) string {
	_, p, err := net.SplitHostPort(addr)
	if err != nil {
		return ""
	}
	n, err := net.LookupPort("tcp", p)
	if err != nil {
		return p
	}
	return strconv.Itoa(n)
}

// listener is one of the servers locale runs.
type listener struct {
	name  string
	hs    *http.Server
	tls   bool                  // serve HTTPS with hs.TLSConfig
	ready func(context.Context) // what to start once every server has its port, until the context ends; or nil
}

// listeners are the servers that serve h as c says. Certificates from Let's
// Encrypt are kept in autocert/ of the data folder and renewed by themselves.
// logged puts a handler behind the access log (web.Server.LogRequests): h
// is there already, the plain HTTP server of TLS_DOMAIN goes there too.
func (c netConfig) listeners(h http.Handler, logged func(http.Handler) http.Handler, dataDir string) []listener {
	if len(c.domains) == 0 {
		return []listener{{name: "http", hs: web.HTTPServer(c.addr, h)}}
	}
	m := &autocert.Manager{
		Prompt: autocert.AcceptTOS,
		// certificates for these names only: anyone may point a name at this
		// server and ask for it
		HostPolicy: autocert.HostWhitelist(c.domains...),
		Cache:      autocert.DirCache(filepath.Join(dataDir, "autocert")),
		Email:      c.email,
	}
	https := web.HTTPServer(c.httpsAddr, h)
	https.TLSConfig = m.TLSConfig() // also answers Let's Encrypt's check on the HTTPS port itself
	// scanners open TLS connections all day without finishing them: a line
	// a minute about it is enough
	https.ErrorLog = log.New(&quietHandshakes{}, "", log.Flags())
	ls := []listener{{name: "https", hs: https, tls: true, ready: func(ctx context.Context) { c.watchCertificates(ctx, m) }}}
	if c.httpAddr != "off" { // HTTP_ADDR=off when port 80 is someone else's
		// answers Let's Encrypt, sends the rest to the public address
		plain := web.HTTPServer(c.httpAddr, logged(m.HTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "Use HTTPS: "+c.web.PublicOrigin, http.StatusBadRequest)
				return
			}
			// the path and the query only: a request line such as "GET a:.evil.com"
			// must not make the address another host
			target := r.URL.RequestURI()
			if r.URL.Opaque != "" || !strings.HasPrefix(target, "/") {
				target = "/"
			}
			http.Redirect(w, r, c.web.PublicOrigin+target, http.StatusFound)
		}))))
		ls = append(ls, listener{name: "http (certificate checks, redirect to https)", hs: plain})
	}
	return ls
}

// certificateCheck is how often the certificates are looked at, and
// renewalOverdue how close to its end a certificate may come before that
// means its renewal is failing: autocert renews 30 days ahead.
const (
	certificateCheck = 12 * time.Hour
	renewalOverdue   = 25 * 24 * time.Hour
)

// watchCertificates asks for the certificates right after start, while
// nobody waits for them — asked for inside a visitor's TLS handshake, the
// first one takes longer than the handshake is allowed, and that visit
// fails. Then it looks at them twice a day until ctx ends. autocert renews
// them on its own but says nothing when renewing fails, and Let's Encrypt no
// longer writes when a certificate is about to run out: a certificate this
// close to its end is said in the log, with the likely cause.
func (c netConfig) watchCertificates(ctx context.Context, m *autocert.Manager) {
	check := func(first bool) {
		for _, d := range c.domains {
			if ctx.Err() != nil {
				return
			}
			hello := &tls.ClientHelloInfo{
				ServerName:        d,
				SignatureSchemes:  []tls.SignatureScheme{tls.ECDSAWithP256AndSHA256},
				SupportedCurves:   []tls.CurveID{tls.CurveP256},
				CipherSuites:      []uint16{tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256},
				SupportedVersions: []uint16{tls.VersionTLS13, tls.VersionTLS12},
			}
			cert, err := m.GetCertificate(hello)
			if err != nil {
				log.Printf("certificate for %s: %v", d, err)
				continue
			}
			leaf := cert.Leaf
			if leaf == nil && len(cert.Certificate) > 0 {
				leaf, _ = x509.ParseCertificate(cert.Certificate[0])
			}
			switch {
			case leaf != nil && time.Until(leaf.NotAfter) < renewalOverdue:
				log.Printf("certificate for %s runs out on %s and has not been renewed: Let's Encrypt must reach this server on port 443 or 80", d, leaf.NotAfter.Format("2006-01-02"))
			case first:
				log.Printf("certificate for %s: ready", d)
			}
		}
	}
	check(true)
	tick := time.NewTicker(certificateCheck)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			check(false)
		}
	}
}

// quietHandshakes passes the HTTPS server's errors to the log, but of the
// failed TLS handshakes — every scanner that knocks and leaves is one — only
// one a minute, with a count of those left out.
type quietHandshakes struct {
	mu      sync.Mutex
	last    time.Time
	dropped int
}

func (q *quietHandshakes) Write(p []byte) (int, error) {
	n := len(p)
	if bytes.Contains(p, []byte("TLS handshake error")) {
		q.mu.Lock()
		now := time.Now()
		if now.Sub(q.last) < time.Minute {
			q.dropped++
			q.mu.Unlock()
			return n, nil
		}
		dropped := q.dropped
		q.last, q.dropped = now, 0
		q.mu.Unlock()
		if dropped > 0 {
			p = append(bytes.TrimRight(p, "\n"), fmt.Sprintf(" (and %d more since the last such line)\n", dropped)...)
		}
	}
	if _, err := log.Writer().Write(p); err != nil {
		return 0, err
	}
	return n, nil
}

// shutdownWait is how long requests under way get to finish once the server
// is told to stop; drainWait is how long handlers that outlived shutdownWait
// get to unwind after their request contexts are cancelled.
var (
	shutdownWait = 30 * time.Second
	drainWait    = 5 * time.Second
)

// serve takes the ports of all the servers first — a port that cannot be
// had is reported, every one of them, and nothing runs — then runs them
// until ctx is done and stops them in order: no new requests, those under
// way finish (for up to shutdownWait; any still running have their base
// context cancelled and get drainWait to unwind), the server's own work —
// backups, the model's runs — is stopped with closeWork, and serve returns,
// so that the database is closed after all of them. A server that fails while
// running stops the rest the same way, and its error is returned.
func serve(ctx context.Context, ls []listener, closeWork func()) error {
	bound := make([]net.Listener, len(ls))
	var errs []error
	for i, l := range ls {
		ln, err := net.Listen("tcp", l.hs.Addr)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s on %s: %w", l.name, l.hs.Addr, err))
			continue
		}
		bound[i] = ln
	}
	if len(errs) > 0 {
		for _, ln := range bound {
			if ln != nil {
				ln.Close()
			}
		}
		closeWork()
		return errors.Join(errs...)
	}

	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	for _, l := range ls {
		if l.hs.BaseContext == nil {
			l.hs.BaseContext = func(net.Listener) context.Context { return reqCtx }
		}
	}

	failed := make(chan error, len(ls))
	var running sync.WaitGroup
	for i, l := range ls {
		log.Printf("listening on %s (%s)", bound[i].Addr(), l.name)
		running.Add(1)
		go func() {
			defer running.Done()
			var err error
			if l.tls {
				err = l.hs.ServeTLS(bound[i], "", "")
			} else {
				err = l.hs.Serve(bound[i])
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				failed <- fmt.Errorf("%s on %s: %w", l.name, l.hs.Addr, err)
			}
		}()
	}
	readyCtx, endReady := context.WithCancel(context.Background())
	defer endReady()
	for _, l := range ls {
		if l.ready != nil {
			l := l
			running.Add(1)
			go func() {
				defer running.Done()
				l.ready(readyCtx)
			}()
		}
	}

	select {
	case err := <-failed:
		errs = append(errs, err)
	case <-ctx.Done():
		log.Printf("stopping: finishing requests under way (up to %s)", shutdownWait)
	}
	endReady()
	sctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
	defer cancel()
	var stuck []listener
	for _, l := range ls {
		if err := l.hs.Shutdown(sctx); err != nil {
			log.Printf("stopping %s: %v", l.name, err)
			stuck = append(stuck, l)
		}
	}
	cancelRequests()
	if len(stuck) > 0 {
		dctx, dcancel := context.WithTimeout(context.Background(), drainWait)
		defer dcancel()
		for _, l := range stuck {
			if err := l.hs.Shutdown(dctx); err != nil {
				log.Printf("force-stopping %s: %v", l.name, err)
				_ = l.hs.Close()
			}
		}
	}
	running.Wait()
	close(failed)
	for err := range failed {
		errs = append(errs, err)
	}
	closeWork()
	return errors.Join(errs...)
}
