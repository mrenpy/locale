package web

import (
	"fmt"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// Serving on the internet.
//
// At home or in an office locale is served over plain HTTP and needs to know
// nothing about the network. On the internet it is served over HTTPS: by a
// reverse proxy such as Caddy in front of it, or by itself (main.go). Then it
// must know that it is, so that the session cookie is only ever sent over
// HTTPS and browsers are told never to come over plain HTTP again; and it
// must know which proxy it may believe about who the client is.

// Network is how the server is reached.
type Network struct {
	// Secure says the server is reached over HTTPS: by its own TLS, or through
	// a proxy that terminates it. Cookies are then sent over HTTPS only and
	// HSTS is on.
	Secure bool
	// PublicOrigin is the address people open, "https://locale.example.com",
	// or "". Requests from a page of it are trusted by the cross-site check
	// even when a proxy passes another Host.
	PublicOrigin string
	// TrustedProxies are the addresses of proxies whose X-Forwarded-For is
	// believed. Empty: none is, and the client is the one connected.
	TrustedProxies []netip.Prefix
}

// SetNetwork tells the server how it is reached. Call it before Handler.
//
// Served over HTTPS, it ends the sessions opened over plain HTTP. Their
// tokens went where anyone on the way could read them, and the browser that
// holds one may never come back to have it ended — so they end here, all of
// them, the first time the server starts over HTTPS. Their owners log in
// again; nobody else can use them.
func (s *Server) SetNetwork(n Network) error {
	if n.PublicOrigin != "" {
		if err := s.crossOrigin.AddTrustedOrigin(n.PublicOrigin); err != nil {
			return fmt.Errorf("public URL %q: %w", n.PublicOrigin, err)
		}
	}
	if n.Secure {
		ended, err := s.db.EndPlainSessions()
		if err != nil {
			return fmt.Errorf("ending sessions opened over plain HTTP: %w", err)
		}
		if ended > 0 {
			log.Printf("HTTPS: %d logins made over plain HTTP ended; those users log in again", ended)
		}
	}
	s.secure = n.Secure
	s.publicOrigin = n.PublicOrigin
	s.trustedProxies = n.TrustedProxies
	return nil
}

// ParsePublicURL checks the address people open locale at and returns its
// origin: scheme, host and port. locale is served from the root of a host,
// not from a folder of one.
func ParsePublicURL(raw string) (origin string, secure bool, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false, err
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", false, fmt.Errorf("%q: want an address starting with https:// (or http://)", raw)
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", false, fmt.Errorf("%q: want just the address, such as https://locale.example.com", raw)
	}
	if u.Path != "" && u.Path != "/" {
		return "", false, fmt.Errorf("%q: locale is served from the root of its address, not from %s", raw, u.Path)
	}
	return u.Scheme + "://" + u.Host, u.Scheme == "https", nil
}

// ParseProxies reads a list of proxy addresses: IPs or CIDR ranges,
// separated by commas or spaces.
func ParseProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if p, err := netip.ParsePrefix(item); err == nil {
			out = append(out, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(item)
		if err != nil {
			return nil, fmt.Errorf("%q: want an IP address or a range such as 10.0.0.0/8", item)
		}
		a = a.Unmap()
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}
	return out, nil
}

func (s *Server) trusted(a netip.Addr) bool {
	for _, p := range s.trustedProxies {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// clientIP is the address of whoever sent the request. Behind a trusted
// proxy it is taken from X-Forwarded-For, read from the right: each proxy
// appends the address it was connected from, so the first address that is
// not a trusted proxy is the client's. Anything to the left of it could have
// been written by the client itself, and is not believed.
func (s *Server) clientIP(r *http.Request) netip.Addr {
	ap, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}
	}
	ip := ap.Addr().Unmap()
	if !s.trusted(ip) {
		return ip
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		hops = append(hops, strings.Split(v, ",")...)
	}
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		a, err := netip.ParseAddr(hop)
		if err != nil {
			ap, perr := netip.ParseAddrPort(hop) // some proxies add the port
			if perr != nil {
				return ip // what the proxy wrote cannot be read: the proxy is the client
			}
			a = ap.Addr()
		}
		// an IPv6 zone may be any text, spaces and quotes too: it would make
		// ip= in a log line look like more fields
		a = a.Unmap().WithZone("")
		if !s.trusted(a) {
			return a
		}
		ip = a
	}
	return ip
}

// Cookies. Over HTTPS they are marked Secure and named with the __Host-
// prefix: the browser then keeps them for this host alone, sends them over
// HTTPS only, and lets no other site under the same domain set them.

func (s *Server) sessionCookie() string {
	if s.secure {
		return "__Host-sid"
	}
	return "sid"
}

func (s *Server) flashCookie() string {
	if s.secure {
		return "__Host-flash"
	}
	return "flash"
}

// cookie is a cookie of this site with the attributes every one of them has.
func (s *Server) cookie(name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode}
}

// contentPolicy lets pages load only this site's own scripts, styles and
// images, send forms only here, and be shown in no other site's frame.
// Inline styles are allowed: progress bars set their widths in style
// attributes, and htmx adds a small stylesheet of its own.
const contentPolicy = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; " +
	"img-src 'self'; connect-src 'self'; font-src 'self'; form-action 'self'; " +
	"frame-ancestors 'none'; base-uri 'none'; object-src 'none'"

// protect wraps the server's routes with what every response and every
// request goes through: security headers, and the check that a form was
// sent from a page of this site.
func (s *Server) protect(next http.Handler) http.Handler {
	checked := s.crossOrigin.Handler(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		if s.secure {
			// a year: the browser comes over HTTPS only, even when sent to http://
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		checked.ServeHTTP(w, r)
	})
}

// crossSiteDenied answers a form sent to this site from a page of another:
// what a forged request looks like.
func (s *Server) crossSiteDenied(w http.ResponseWriter, r *http.Request) {
	s.fail(w, r, http.StatusForbidden, "Запрос отправлен с чужого сайта и отклонён. Откройте страницу locale заново и повторите.")
}
