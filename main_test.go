package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"locale/internal/db"
	"locale/internal/web"
)

// freeAddr finds a port nobody listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func plain(addr string, h http.Handler) []listener {
	return []listener{{name: "http", hs: web.HTTPServer(addr, h)}}
}

// Told to stop, the server lets a request under way finish, then stops its
// own work, and only then returns, so the database is closed last.
func TestServeStopsInOrder(t *testing.T) {
	addr := freeAddr(t)
	started := make(chan struct{})
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		time.Sleep(300 * time.Millisecond)
		io.WriteString(w, "done")
	})
	ctx, cancel := context.WithCancel(context.Background())
	var order []string
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, plain(addr, h), func() { order = append(order, "work stopped") })
	}()

	// wait for the server to listen, then send a slow request
	var resp *http.Response
	answered := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < 50; i++ {
			if resp, err = http.Get("http://" + addr + "/"); err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		answered <- err
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the request never reached the server")
	}
	cancel() // the stop arrives while the request is under way

	if err := <-answered; err != nil {
		t.Fatalf("the request under way was cut off: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "done" {
		t.Errorf("the request under way got %q", body)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	if len(order) != 1 {
		t.Errorf("the server's own work was stopped %d times", len(order))
	}
	if _, err := http.Get("http://" + addr + "/"); err == nil {
		t.Errorf("the server still answers after stopping")
	}
}

// serve waits for every listener's ready goroutine (such as watchCertificates)
// to finish before calling closeWork and returning.
func TestServeWaitsForReadyGoroutine(t *testing.T) {
	addr := freeAddr(t)
	readyStarted := make(chan struct{})
	var readyFinished atomic.Bool
	var readyBeforeCloseWork atomic.Bool

	ls := []listener{{
		name: "http",
		hs:   web.HTTPServer(addr, http.NotFoundHandler()),
		ready: func(ctx context.Context) {
			close(readyStarted)
			<-ctx.Done()
			time.Sleep(150 * time.Millisecond)
			readyFinished.Store(true)
		},
	}}

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, ls, func() {
			readyBeforeCloseWork.Store(readyFinished.Load())
		})
	}()

	select {
	case <-readyStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("ready goroutine never started")
	}
	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	if !readyFinished.Load() {
		t.Errorf("serve returned while the ready goroutine was still running")
	}
	if !readyBeforeCloseWork.Load() {
		t.Errorf("closeWork ran before the ready goroutine finished")
	}
}

// When a handler outlives shutdownWait, serve cancels its request context
// via BaseContext and gives it time to exit before calling closeWork and
// returning to main (where the database is closed).
func TestServeCancelsBaseContextAfterShutdownWait(t *testing.T) {
	wasShutdown, wasDrain := shutdownWait, drainWait
	shutdownWait = 100 * time.Millisecond
	drainWait = 2 * time.Second
	t.Cleanup(func() { shutdownWait, drainWait = wasShutdown, wasDrain })

	addr := freeAddr(t)
	started := make(chan struct{})
	var ctxCanceled atomic.Bool
	var handlerExited atomic.Bool
	var exitedBeforeCloseWork atomic.Bool

	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		ctxCanceled.Store(true)
		time.Sleep(40 * time.Millisecond)
		handlerExited.Store(true)
	})

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, plain(addr, h), func() {
			exitedBeforeCloseWork.Store(handlerExited.Load())
		})
	}()

	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		for i := 0; i < 50; i++ {
			resp, err := http.Get("http://" + addr + "/")
			if err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				return
			}
			select {
			case <-started:
				return
			default:
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}
	cancel()

	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return")
	}
	<-reqDone
	if !ctxCanceled.Load() {
		t.Errorf("request context was not cancelled after shutdownWait")
	}
	if !handlerExited.Load() || !exitedBeforeCloseWork.Load() {
		t.Errorf("serve called closeWork before the cancelled handler finished (exited=%v, beforeCloseWork=%v)",
			handlerExited.Load(), exitedBeforeCloseWork.Load())
	}
}

// Ports that are taken are reported, every one of them, and nothing runs:
// not the servers whose ports were free, not the server's own work.
func TestServeReportsPortsInUse(t *testing.T) {
	var taken []string
	for i := 0; i < 2; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		taken = append(taken, l.Addr().String())
	}
	free := freeAddr(t)
	ls := append(plain(free, http.NotFoundHandler()), plain(taken[0], http.NotFoundHandler())...)
	ls = append(ls, plain(taken[1], http.NotFoundHandler())...)
	stopped := false
	err := serve(context.Background(), ls, func() { stopped = true })
	if err == nil || !strings.Contains(err.Error(), taken[0]) || !strings.Contains(err.Error(), taken[1]) || !stopped {
		t.Errorf("serve on taken ports: %v, work stopped: %v", err, stopped)
	}
	if _, err := http.Get("http://" + free + "/"); err == nil {
		t.Errorf("the server with a free port runs")
	}
}

func env(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// The access log is off unless ACCESS_LOG=1; a value that means neither
// stops the server, rather than leaving the owner guessing.
func TestAccessLogSetting(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "1": true} {
		if on, err := accessLogFrom(env(map[string]string{"ACCESS_LOG": v})); err != nil || on != want {
			t.Errorf("ACCESS_LOG=%q: %v, %v", v, on, err)
		}
	}
	for _, v := range []string{"yes", "true", "on", " 1"} {
		if _, err := accessLogFrom(env(map[string]string{"ACCESS_LOG": v})); err == nil || !strings.Contains(err.Error(), "ACCESS_LOG") {
			t.Errorf("ACCESS_LOG=%q: %v", v, err)
		}
	}
}

func TestNetworkSettings(t *testing.T) {
	// nothing set: plain HTTP on :8080, as at home
	c, err := netConfigFrom(env(nil))
	if err != nil || c.addr != ":8080" || c.web.Secure || len(c.domains) != 0 {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	if len(c.notes) != 1 || !strings.Contains(c.notes[0], "plain HTTP on :8080") {
		t.Errorf("notes for plain HTTP on every interface: %q", c.notes)
	}
	if c, _ := netConfigFrom(env(map[string]string{"ADDR": "127.0.0.1:8080"})); len(c.notes) != 0 {
		t.Errorf("notes for plain HTTP on this machine only: %q", c.notes)
	}

	// behind Caddy, as the README sets it up
	c, err = netConfigFrom(env(map[string]string{
		"ADDR": "127.0.0.1:8080", "PUBLIC_URL": "https://locale.example.com/", "TRUSTED_PROXIES": "127.0.0.1, ::1",
	}))
	if err != nil || !c.web.Secure || c.web.PublicOrigin != "https://locale.example.com" || len(c.web.TrustedProxies) != 2 || len(c.notes) != 0 {
		t.Errorf("behind a proxy: %+v, %v", c, err)
	}
	// ...and what is easy to forget there: without TRUSTED_PROXIES every
	// request would seem to come from the proxy, so locale does not start
	if _, err := netConfigFrom(env(map[string]string{"ADDR": "127.0.0.1:8080", "PUBLIC_URL": "https://locale.example.com"})); err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Errorf("an HTTPS proxy with no TRUSTED_PROXIES: %v", err)
	}
	c, _ = netConfigFrom(env(map[string]string{"PUBLIC_URL": "https://locale.example.com", "TRUSTED_PROXIES": "127.0.0.1"}))
	if len(c.notes) != 1 || !strings.Contains(c.notes[0], "ADDR=127.0.0.1:8080") {
		t.Errorf("notes for a half set up proxy: %q", c.notes)
	}
	for _, url := range []string{"", "http://locale.lan"} {
		c, _ = netConfigFrom(env(map[string]string{"ADDR": "127.0.0.1:8080", "TRUSTED_PROXIES": "127.0.0.1", "PUBLIC_URL": url}))
		if len(c.notes) != 1 || !strings.Contains(c.notes[0], "PUBLIC_URL does not start with https://") {
			t.Errorf("notes for a proxy with PUBLIC_URL %q: %q", url, c.notes)
		}
	}

	// HTTPS of its own
	c, err = netConfigFrom(env(map[string]string{"TLS_DOMAIN": "Locale.Example.com, www.locale.example.com", "TLS_EMAIL": "me@example.com"}))
	if err != nil || !c.web.Secure || c.web.PublicOrigin != "https://locale.example.com" || len(c.domains) != 2 ||
		c.domains[0] != "locale.example.com" || c.httpsAddr != ":443" || c.httpAddr != ":80" || c.email != "me@example.com" || len(c.notes) != 0 {
		t.Errorf("HTTPS of its own: %+v, %v", c, err)
	}
	// a Cyrillic domain, in the form DNS knows it
	if c, err := netConfigFrom(env(map[string]string{"TLS_DOMAIN": "перевод.рф"})); err != nil || len(c.domains) != 1 || !strings.HasPrefix(c.domains[0], "xn--") || !strings.HasSuffix(c.domains[0], ".xn--p1ai") {
		t.Errorf("a Cyrillic domain: %v, %v", c.domains, err)
	}
	// another port is the one people open, and ports Let's Encrypt cannot check are said to be
	c, _ = netConfigFrom(env(map[string]string{"TLS_DOMAIN": "locale.example.com", "HTTPS_ADDR": ":8443", "HTTP_ADDR": "off"}))
	if c.web.PublicOrigin != "https://locale.example.com:8443" || len(c.notes) != 2 ||
		!strings.Contains(c.notes[0], "set PUBLIC_URL=https://locale.example.com") || !strings.Contains(c.notes[1], "ports 443 and 80") {
		t.Errorf("HTTPS on 8443: %q, notes %q", c.web.PublicOrigin, c.notes)
	}
	// ...but a router forwarding 443 is told by PUBLIC_URL
	c, _ = netConfigFrom(env(map[string]string{"TLS_DOMAIN": "locale.example.com", "HTTPS_ADDR": ":8443", "PUBLIC_URL": "https://locale.example.com"}))
	if c.web.PublicOrigin != "https://locale.example.com" {
		t.Errorf("HTTPS forwarded to 8443: %q", c.web.PublicOrigin)
	}
	// ports may be written by name
	c, err = netConfigFrom(env(map[string]string{"TLS_DOMAIN": "locale.example.com", "HTTPS_ADDR": ":https", "HTTP_ADDR": ":http"}))
	if err != nil || c.web.PublicOrigin != "https://locale.example.com" || len(c.notes) != 0 {
		t.Errorf("ports by name: %q, notes %q, %v", c.web.PublicOrigin, c.notes, err)
	}

	for name, vars := range map[string]map[string]string{
		"a URL for a domain":        {"TLS_DOMAIN": "https://locale.example.com"},
		"a port in the domain":      {"TLS_DOMAIN": "locale.example.com:443"},
		"no dot":                    {"TLS_DOMAIN": "localhost"},
		"an IP address":             {"TLS_DOMAIN": "203.0.113.10"},
		"a wildcard":                {"TLS_DOMAIN": "*.example.com"},
		"an underscore":             {"TLS_DOMAIN": "my_site.example.com"},
		"a leading dot":             {"TLS_DOMAIN": ".example.com"},
		"an empty label":            {"TLS_DOMAIN": "locale..example.com"},
		"two dots at the end":       {"TLS_DOMAIN": "locale.example.com.."},
		"a label over 63":           {"TLS_DOMAIN": strings.Repeat("a", 64) + ".example.com"},
		"plain http with TLS":       {"TLS_DOMAIN": "locale.example.com", "PUBLIC_URL": "http://locale.example.com"},
		"a folder in PUBLIC_URL":    {"PUBLIC_URL": "https://example.com/locale"},
		"no scheme in PUBLIC_URL":   {"PUBLIC_URL": "locale.example.com"},
		"a word in TRUSTED_PROXIES": {"TRUSTED_PROXIES": "caddy"},
	} {
		if _, err := netConfigFrom(env(vars)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// cacheCertificate puts a self-signed certificate for name where autocert
// keeps the ones from Let's Encrypt, so HTTPS can be tried with no network.
func cacheCertificate(t *testing.T, dataDir, name string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	var pemData bytes.Buffer
	pem.Encode(&pemData, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pem.Encode(&pemData, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	dir := filepath.Join(dataDir, "autocert")
	os.MkdirAll(dir, 0o700)
	if err := os.WriteFile(filepath.Join(dir, name), pemData.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// With TLS_DOMAIN locale serves HTTPS with certificates for its names only,
// and plain HTTP that sends everyone to the HTTPS address.
func TestOwnHTTPS(t *testing.T) {
	dataDir := t.TempDir()
	cacheCertificate(t, dataDir, "locale.example.com")
	httpsAddr, httpAddr := freeAddr(t), freeAddr(t)
	_, httpsPort, _ := net.SplitHostPort(httpsAddr)
	c, err := netConfigFrom(env(map[string]string{"TLS_DOMAIN": "locale.example.com", "HTTPS_ADDR": httpsAddr, "HTTP_ADDR": httpAddr}))
	if err != nil {
		t.Fatal(err)
	}
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "locale over "+r.Proto) })
	var logged []string // what went through the access log besides app, which has its own
	accessLog := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			logged = append(logged, r.Method+" "+r.URL.Path)
			h.ServeHTTP(w, r)
		})
	}
	ls := c.listeners(app, accessLog, dataDir)
	if len(ls) != 2 || !ls[0].tls || ls[1].tls || ls[0].hs.Addr != httpsAddr || ls[1].hs.Addr != httpAddr {
		t.Fatalf("listeners: %+v", ls)
	}
	https, plain := ls[0].hs, ls[1].hs

	// a certificate is given for the names of TLS_DOMAIN, and for no other:
	// anyone can point a name at this server
	if _, err := https.TLSConfig.GetCertificate(&tls.ClientHelloInfo{ServerName: "evil.example.org"}); err == nil || !strings.Contains(err.Error(), "HostWhitelist") {
		t.Errorf("a certificate for a name not in TLS_DOMAIN: %v", err)
	}

	// run it, and open it as a browser would
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(ctx, ls, func() {}) }()
	defer func() { cancel(); <-served }()
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // self-signed above
			ForceAttemptHTTP2: true,
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, httpsAddr)
			},
		},
	}
	var resp *http.Response
	for i := 0; i < 50; i++ {
		if resp, err = client.Get("https://locale.example.com/"); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("HTTPS: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "locale over HTTP/2.0" || resp.TLS == nil || resp.TLS.PeerCertificates[0].Subject.CommonName != "locale.example.com" {
		t.Errorf("HTTPS answered %q", body)
	}
	// plain HTTP on that port is not served
	if resp, err := http.Get("http://" + httpsAddr + "/"); err == nil && resp.StatusCode == http.StatusOK {
		t.Errorf("plain HTTP is served on the HTTPS port")
	}

	// plain HTTP sends a browser to the HTTPS address, port and all, and
	// does not take a form over HTTP
	rec := httptest.NewRecorder()
	plain.Handler.ServeHTTP(rec, httptest.NewRequest("GET", "http://locale.example.com/Game/russian?q=1", nil))
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "https://locale.example.com:"+httpsPort+"/Game/russian?q=1" {
		t.Errorf("plain HTTP: %d to %q", rec.Code, loc)
	}
	rec = httptest.NewRecorder()
	plain.Handler.ServeHTTP(rec, httptest.NewRequest("POST", "http://evil.example.org/login", nil))
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Errorf("a form over plain HTTP: %d", rec.Code)
	}
	// a request line that is not a path does not turn the address into another host
	for _, target := range []string{"a:.evil.com", "a:@evil.com/x", "*"} {
		req := httptest.NewRequest("GET", "/", nil)
		req.RequestURI = target
		req.URL, _ = url.ParseRequestURI(target)
		rec = httptest.NewRecorder()
		plain.Handler.ServeHTTP(rec, req)
		if loc := rec.Header().Get("Location"); loc != "https://locale.example.com:"+httpsPort+"/" {
			t.Errorf("request line %q: to %q", target, loc)
		}
	}
	// what plain HTTP answers goes to the access log too: Let's Encrypt's
	// checks are seen there; HTTPS is not logged twice
	if want := "GET /Game/russian|POST /login|GET |GET |GET *"; strings.Join(logged, "|") != want {
		t.Errorf("access log: %q, want %q", strings.Join(logged, "|"), want)
	}

	// port 80 may be someone else's: HTTPS alone then
	c.httpAddr = "off"
	if ls := c.listeners(app, accessLog, t.TempDir()); len(ls) != 1 || ls[0].name != "https" {
		t.Errorf("with HTTP_ADDR=off: %+v", ls)
	}
}

// Scanners knock on HTTPS all day and leave: one line a minute about it.
func TestFailedHandshakesLogQuietly(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	q := &quietHandshakes{}
	l := log.New(q, "", 0)
	for i := 0; i < 5; i++ {
		l.Printf("http: TLS handshake error from 198.51.100.%d:5000: EOF", i)
	}
	l.Printf("http: Accept error: too many open files")
	if got := strings.Count(out.String(), "TLS handshake error"); got != 1 || !strings.Contains(out.String(), "Accept error") {
		t.Errorf("logged:\n%s", out.String())
	}
	q.last = time.Now().Add(-2 * time.Minute) // a minute later
	l.Printf("http: TLS handshake error from 198.51.100.9:5000: EOF")
	if !strings.Contains(out.String(), "(and 4 more since the last such line)") {
		t.Errorf("logged:\n%s", out.String())
	}
}

// The first admin is made on the server, and a lost password is replaced
// there too.
func TestAccountCommands(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data", "locale.db")
	run := func(input string, args ...string) (string, error) {
		var out bytes.Buffer
		handled, err := command(args, dbPath, strings.NewReader(input), &out)
		if !handled {
			t.Fatalf("%v is not a command", args)
		}
		return out.String(), err
	}

	// the first account is an admin: without one nobody manages the site
	if out, err := run("long-enough\n", "adduser", "bob"); err == nil || !strings.Contains(err.Error(), "нет админа") || !strings.Contains(out, "создана новая") {
		t.Fatalf("a translator first: %v\n%s", err, out)
	}
	// -admin before the name or after it
	out, err := run("long-enough\n", "adduser", "ann", "-admin")
	if err != nil || !strings.Contains(out, "Создан пользователь ann (админ)") || !strings.Contains(out, "locale.db") || strings.Contains(out, "создана новая") {
		t.Fatalf("adduser -admin: %v\n%s", err, out)
	}
	if _, err := run("other-pass\n", "adduser", "bob"); err != nil {
		t.Fatalf("adduser: %v", err)
	}
	d, err := db.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	ann, _ := d.UserByName("ann")
	bob, _ := d.UserByName("bob")
	if ann.Role != "admin" || bob.Role != "translator" || bcrypt.CompareHashAndPassword([]byte(ann.PassHash), []byte("long-enough")) != nil {
		t.Errorf("made: %+v %+v", ann, bob)
	}
	if err := d.OpenSession("ann-session", ann.ID, ann.PassHash, "", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	d.Close()

	for _, c := range []struct {
		input string
		args  []string
		want  string
	}{
		{"long-enough\n", []string{"adduser", "ann"}, "уже есть"},
		{"short\n", []string{"adduser", "carol"}, "не короче 8"},
		{"carol-pass\n", []string{"adduser", "carol pass"}, "латинские буквы"},
		{"Carol\n", []string{"adduser", "-admin"}, "укажите одно имя"},
		{"carol-pass\n", []string{"adduser", "carol", "dave"}, "укажите одно имя"},
		{"carol-pass\n", []string{"adduser", "-root", "carol"}, "неизвестный флаг"},
		// bytes that are not text: the input was mangled on the way
		{"\xd0\xbf\xd0\xb0\xff\xfe\xd1\x8c12345\n", []string{"adduser", "carol"}, "искажённым"},
		{"new-pass-1\n", []string{"passwd", "nobody"}, "нет"},
		{"", []string{"frobnicate"}, "неизвестная команда"},
	} {
		if _, err := run(c.input, c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v", c.args, err)
		}
	}

	// Windows PowerShell 5.1 pipes letters it has no code for as "?"
	if runtime.GOOS == "windows" {
		if _, err := run("??????123\r\n", "passwd", "ann"); err == nil || !strings.Contains(err.Error(), "«?»") {
			t.Errorf("a password of question marks from a pipe on Windows: %v", err)
		}
	}
	// a name that begins with "-" comes after "--"
	if _, err := run("dash-pass-1\n", "adduser", "--", "-dash"); err != nil {
		t.Errorf("adduser -- -dash: %v", err)
	}
	if _, err := run("dash-pass-2\n", "passwd", "--", "-dash"); err != nil {
		t.Errorf("passwd -- -dash: %v", err)
	}
	// a new password, and the old sessions end; the byte order marks
	// PowerShell puts before piped text are not part of it
	if out, err := run("\uFEFF\uFEFFnew-pass-1\r\n", "passwd", "ANN"); err != nil || !strings.Contains(out, "Пароль пользователя ann изменён") {
		t.Fatalf("passwd: %v\n%s", err, out)
	}
	d, _ = db.Open(dbPath)
	defer d.Close()
	ann, _ = d.UserByName("ann")
	if bcrypt.CompareHashAndPassword([]byte(ann.PassHash), []byte("new-pass-1")) != nil {
		t.Errorf("the new password does not work")
	}
	if _, err := d.UserBySession("ann-session"); err == nil {
		t.Errorf("a session outlived the new password")
	}

	// no arguments: the server
	if handled, _ := command(nil, dbPath, strings.NewReader(""), io.Discard); handled {
		t.Errorf("no arguments is a command")
	}

	// the command the server's log gives for the first admin names this
	// program and the database by their full paths
	abs, _ := filepath.Abs(filepath.Join("data", "locale.db"))
	cmd := adminCommand(filepath.Join("data", "locale.db"))
	if !strings.Contains(cmd, "adduser -admin NAME") || !strings.Contains(cmd, abs) {
		t.Errorf("the command for the first admin: %s", cmd)
	}
	if runtime.GOOS == "windows" && (!strings.Contains(cmd, "PowerShell: ") || !strings.Contains(cmd, `cmd.exe:    set "DB=`+abs+`"`)) {
		t.Errorf("the command on Windows, for both shells: %s", cmd)
	}
	// a service of systemd with a user of its own (deploy/linux) gets the
	// command as that user, so that what it writes stays the server's; what
	// tells a service is its stderr being the journal (journal_linux_test.go),
	// not systemd's variables, which a desktop's terminal may have inherited
	t.Setenv("JOURNAL_STREAM", "")
	t.Setenv("INVOCATION_ID", "8f2c0e1d")
	if u := serviceUser(); u != "" {
		t.Errorf("not a service, but the user %q", u)
	}
	if runtime.GOOS != "windows" {
		was := serviceUser
		serviceUser = func() string { return "locale" }
		cmd := adminCommand(filepath.Join("data", "locale.db"))
		serviceUser = was
		exe, _ := os.Executable()
		if want := "sudo -u locale env DB=" + shQuote(abs) + " " + shQuote(exe) + " adduser -admin NAME"; cmd != want {
			t.Errorf("the command for a service:\n%s\nwant\n%s", cmd, want)
		}
	}
	// every quote PowerShell knows is doubled in a quoted path
	if q := psQuote(`C:\O’Brien's ‘dir’`); q != `'C:\O’’Brien''s ‘‘dir’’'` {
		t.Errorf("quoted for PowerShell: %s", q)
	}
	if q := shQuote("/opt/it's here"); q != `'/opt/it'\''s here'` {
		t.Errorf("quoted for a shell: %s", q)
	}
}

// "totp-off" takes codes from an account whose phone is lost, with its
// recovery codes, and ends its sessions; an admin is told codes come back
// at the next login over HTTPS.
func TestTOTPOffCommand(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "data", "locale.db")
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		_, err := command(args, dbPath, strings.NewReader("long-enough\n"), &out)
		return out.String(), err
	}
	if _, err := run("adduser", "-admin", "ann"); err != nil {
		t.Fatal(err)
	}
	d, _, err := openData(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	ann, _ := d.UserByName("ann")
	d.SetTOTP(ann.ID, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP", 1, []string{"h1", "h2"})
	if err := d.OpenSession("ann-session", ann.ID, ann.PassHash, "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP", time.Hour, true); err != nil {
		t.Fatal(err)
	}
	d.Close()

	if out, err := run("totp-off", "ann"); err != nil || !strings.Contains(out, "Вход с кодом для ann выключен") || !strings.Contains(out, "Админу") {
		t.Fatalf("totp-off: %v\n%s", err, out)
	}
	d, _, err = openData(dbPath, false)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if u, _ := d.UserByName("ann"); u.TOTP {
		t.Errorf("codes still on")
	}
	if n, _ := d.RecoveryCodesLeft(ann.ID); n != 0 {
		t.Errorf("recovery codes left: %d", n)
	}
	if _, err := d.UserBySession("ann-session"); err == nil {
		t.Errorf("a session outlived totp-off")
	}
	if out, err := run("totp-off", "ann"); err != nil || !strings.Contains(out, "и так выключен") {
		t.Errorf("totp-off twice: %v\n%s", err, out)
	}
	if _, err := run("totp-off", "nobody"); err == nil || !strings.Contains(err.Error(), "пользователя nobody нет") {
		t.Errorf("totp-off for nobody: %v", err)
	}
	if _, err := run("totp-off"); err == nil || !strings.Contains(err.Error(), "totp-off ИМЯ") {
		t.Errorf("totp-off without a name: %v", err)
	}
}
