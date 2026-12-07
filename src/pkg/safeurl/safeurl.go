// Package safeurl guards outbound HTTP to a URL a tenant supplied.
//
// A connector that builds a request URL from tenant config, and sends a
// credential with it, is an SSRF primitive unless the destination is checked:
// the tenant can aim it at the cluster network or the cloud metadata service.
// The check that matters is at dial time, on the address actually connected to,
// because a hostname can resolve to a private address (or change from a public
// to a private one between a config-time lookup and the connect, DNS
// rebinding). CheckBaseURL gives early, readable errors for the cases that can
// be seen from the string alone; NewClient is the enforcement.
//
// Dev escape hatch: ALLOW_PRIVATE_UPSTREAMS=true (set by the operator on the
// service, never by a tenant) allows http and private addresses, for a mock
// upstream in docker compose.
package safeurl

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// EnvAllowPrivate is the operator's switch for local development.
const EnvAllowPrivate = "ALLOW_PRIVATE_UPSTREAMS"

// AllowPrivateFromEnv reports whether the operator turned the dev escape hatch on.
func AllowPrivateFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvAllowPrivate))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// blocked lists the ranges a tenant-supplied URL must not reach. Most are also
// caught by the netip predicates in BlockedAddr; the list is explicit so the
// set is readable in one place, and for the ranges the predicates miss.
var blocked = mustPrefixes(
	"0.0.0.0/8",        // "this network"
	"10.0.0.0/8",       // RFC 1918
	"100.64.0.0/10",    // carrier-grade NAT
	"127.0.0.0/8",      // loopback
	"169.254.0.0/16",   // link-local, includes the metadata service 169.254.169.254
	"172.16.0.0/12",    // RFC 1918
	"192.0.0.0/24",     // IETF protocol assignments
	"192.168.0.0/16",   // RFC 1918
	"198.18.0.0/15",    // benchmarking
	"224.0.0.0/4",      // multicast
	"240.0.0.0/4",      // reserved, includes broadcast
	"168.63.129.16/32", // Azure wire server and platform DNS: a public address
	"::/128",           // unspecified
	"::1/128",          // loopback
	"fc00::/7",         // unique local, includes fd00:ec2::254
	"fe80::/10",        // link-local
	"ff00::/8",         // multicast
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, 0, len(ss))
	for _, s := range ss {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}

// nat64 is the well-known NAT64 prefix; its low 32 bits are an IPv4 address.
var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// BlockedAddr reports whether a connection to addr is refused.
func BlockedAddr(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return true
	}
	if nat64.Contains(addr) {
		b := addr.As16()
		return BlockedAddr(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
	}
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	for _, p := range blocked {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// CheckBaseURL checks a configured base URL from the string alone: https (http
// with allowPrivate), a host, no userinfo, query or fragment, and not a
// literal blocked IP. It cannot see where a hostname resolves; NewClient does.
// Its errors name the field "base_url"; CheckURL takes another name.
func CheckBaseURL(raw string, allowPrivate bool) error {
	return CheckURL("base_url", raw, allowPrivate)
}

// CheckURL is CheckBaseURL for a URL the config calls field (token_url, say),
// so the error names the setting the tenant has to fix. Errors never quote
// userinfo, a query or a fragment: they reach logs, activity events and the
// DLQ header.
func CheckURL(field, raw string, allowPrivate bool) error {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%s %q is not an absolute URL", field, shownBaseURL(raw, u))
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && allowPrivate:
	default:
		return fmt.Errorf("%s %q must use https", field, shownBaseURL(raw, u))
	}
	if u.User != nil {
		return fmt.Errorf("%s must not carry a user name or password", field)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return fmt.Errorf("%s must not carry a query string or fragment", field)
	}
	if addr, perr := netip.ParseAddr(u.Hostname()); perr == nil && !allowPrivate && BlockedAddr(addr) {
		return fmt.Errorf("%s %q points at a private, loopback or link-local address", field, shownBaseURL(raw, u))
	}
	return nil
}

// shownBaseURL is how CheckURL names the URL in an error: scheme, host and
// path only, through RedactURL. A query or fragment is dropped, since it may
// hold a key. It is stricter than RedactURL about "@": a base URL has no
// business holding one outside userinfo, so when url.Parse did not put it in
// u.User it is taken as a password with "?", "#" or "/" in it and nothing is
// shown. RedactURL keeps "@" in a query, since a request URL may well carry an
// email address there.
func shownBaseURL(raw string, u *url.URL) string {
	if strings.Contains(raw, "@") && (u == nil || u.User == nil) {
		return "[invalid URL]"
	}
	if u != nil {
		c := *u
		c.RawQuery, c.ForceQuery, c.Fragment, c.RawFragment = "", false, "", ""
		raw = c.String()
	}
	return RedactURL(raw)
}

// RedactURL returns raw in a form that is safe to log, show in the activity
// feed or put in an error: a user name or password is replaced with "xxxxx"
// (a user name is often the API key, so Redacted() alone, which keeps it, is
// not enough). A string that does not parse becomes a fixed placeholder, as
// parse errors quote the input. So does one where userinfo may have landed
// somewhere other than u.User: without "//", url.Parse reads
// "user:secret@host/x" as scheme "user" with an opaque rest, and
// "http://user:123/secret@host" as host "user" with "@" in the path. An "@" in
// a real path costs only the display. Same for "@" in the fragment:
// "http://apikey:1234#secret@host" is host "apikey", port 1234 and the rest of
// the password as the fragment, and "http://apikey:1234?secret@host" puts it
// in the query (see below). The request itself keeps using the real URL.
func RedactURL(raw string) string {
	const invalid = "[invalid URL]"
	u, err := url.Parse(raw)
	if err != nil {
		return invalid
	}
	// "http://apikey:1234?secret@host" is host "apikey", port 1234 and query
	// "secret@host". With no path between the authority and the "?" a password
	// holding "?" can only parse this way, so "@" in the query shows nothing;
	// with a path ("/x?email=a@b") it is a plain query and stays.
	if u.Opaque != "" || strings.Contains(u.Path, "@") || strings.Contains(u.Fragment, "@") ||
		(u.Path == "" && u.User == nil && strings.Contains(u.RawQuery, "@")) ||
		(u.Host == "" && u.User == nil && strings.Contains(raw, "@")) {
		return invalid
	}
	if u.User != nil {
		u.User = url.User("xxxxx")
	}
	return u.Redacted()
}

// CheckRequestURL checks a complete request URL for a connector whose target is
// free-form (the API consumer): http or https, a host, and not a literal
// blocked IP. Unlike CheckBaseURL it allows http, a query string and userinfo,
// none of which changes which address is reached; the dial in NewClient is the
// check on that. allowPrivate is the operator's dev switch.
func CheckRequestURL(raw string, allowPrivate bool) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("url %s is not an absolute URL", RedactURL(raw))
	}
	return checkParsedRequestURL(u, RedactURL(raw), allowPrivate)
}

// checkParsedRequestURL is CheckRequestURL on a parsed URL; its errors name
// the URL as shown.
func checkParsedRequestURL(u *url.URL, shown string, allowPrivate bool) error {
	if u.Hostname() == "" {
		return fmt.Errorf("url %s is not an absolute URL", shown)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url %s must use http or https", shown)
	}
	if addr, perr := netip.ParseAddr(u.Hostname()); perr == nil && !allowPrivate && BlockedAddr(addr) {
		return fmt.Errorf("url %s points at a private, loopback or link-local address", shown)
	}
	return nil
}

// EndpointURL builds the URL an endpoint of the API consumer calls: path is
// used as it is when it is already a full http(s) URL, otherwise it is
// appended to base_url; params is added as the query string. The consumer and
// the management API both use it, so what is checked is what is called.
func EndpointURL(baseURL, path, params string) string {
	var u string
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		u = path
	} else {
		u = strings.TrimSuffix(baseURL, "/") + path
	}
	if params != "" {
		if strings.Contains(u, "?") {
			u += "&" + params
		} else {
			u += "?" + params
		}
	}
	return u
}

// ErrBlockedAddress is returned (wrapped) when a connection is refused.
var ErrBlockedAddress = errors.New("connection to a private, loopback or link-local address refused")

// blockedError is what the dial check returns. Its text is ErrBlockedAddress
// alone: which address a name resolved to would let a tenant map in-cluster
// names to pod and service IPs, and the text reaches the activity feed and a
// dead-lettered message's X-Vrsky-Last-Error header. The address stays in the
// value for Detail and in the server log.
type blockedError struct{ addr string }

func (e *blockedError) Error() string        { return ErrBlockedAddress.Error() }
func (e *blockedError) Is(target error) bool { return target == ErrBlockedAddress }

// Detail returns err's text for the server log: err.Error(), plus the address
// a refused dial resolved to, which Error() leaves out. The URL of every
// *url.Error in the chain is shown as scheme, host and path (userinfo
// redacted, query and fragment dropped), since a key in the query does not
// belong in the log either. Never show it to a tenant; UserMessage is the text
// for that.
func Detail(err error) (out string) {
	if err == nil {
		return ""
	}
	// A chain holding a typed nil (a nil *url.Error wrapped as an error) can
	// panic in Error or Unwrap. This runs in the subscriber's dispatch
	// loop, outside the handler's recover, so it must not panic (#819).
	defer func() {
		if recover() != nil {
			out = fmt.Sprintf("error text could not be read (%T)", err)
		}
	}()
	msg := err.Error()
	ues := urlErrors(err)
	// Longest first, so a URL that extends another is replaced whole.
	sort.SliceStable(ues, func(i, j int) bool { return len(ues[i].URL) > len(ues[j].URL) })
	for _, ue := range ues {
		if ue.URL == "" {
			continue
		}
		shown := "[invalid URL]"
		if u, perr := url.Parse(ue.URL); perr == nil {
			shown = shownRequestURL(u)
		}
		// url.Error quotes its URL (%q); a caller may also have formatted it
		// with %s.
		msg = strings.ReplaceAll(msg, strconv.Quote(ue.URL), strconv.Quote(shown))
		msg = strings.ReplaceAll(msg, ue.URL, shown)
	}
	var be *blockedError
	if errors.As(err, &be) && be.addr != "" {
		return fmt.Sprintf("%s (address %s)", msg, be.addr)
	}
	return msg
}

// LogURL returns raw as a server log may show it: scheme, host and path, with
// userinfo redacted and the query and fragment dropped, as Detail shows the
// URL of a *url.Error (#819). A key may sit in the query.
func LogURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL]"
	}
	return shownRequestURL(u)
}

// isNilPointer reports whether e is a typed nil pointer: a nil *url.Error
// held in a non-nil error. Calling Error or Unwrap on one panics.
func isNilPointer(e error) bool {
	v := reflect.ValueOf(e)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// urlErrors returns every *url.Error in err's tree, skipping typed nils.
func urlErrors(err error) []*url.Error {
	var out []*url.Error
	var walk func(error)
	walk = func(e error) {
		for e != nil && !isNilPointer(e) {
			if ue, ok := e.(*url.Error); ok {
				out = append(out, ue)
			}
			switch w := e.(type) {
			case interface{ Unwrap() []error }:
				for _, inner := range w.Unwrap() {
					walk(inner)
				}
				return
			case interface{ Unwrap() error }:
				e = w.Unwrap()
			default:
				return
			}
		}
	}
	walk(err)
	return out
}

// dialControl runs after name resolution, on each address about to be dialled.
func dialControl(allowPrivate bool) func(network, address string, c syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		if allowPrivate {
			return nil
		}
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			slog.Warn("safeurl: dial refused, address not parseable", "address", address)
			return &blockedError{addr: address}
		}
		if BlockedAddr(ap.Addr()) {
			slog.Warn("safeurl: dial refused", "address", ap.Addr().String())
			return &blockedError{addr: ap.Addr().String()}
		}
		return nil
	}
}

// NewDialer returns a TCP dialer that refuses blocked destinations, for a
// client that is not HTTP (the NATS consumer's connection to an external
// server, say). The check runs on each address after name resolution, the
// same one NewClient's transport uses; the error wraps ErrBlockedAddress.
func NewDialer(timeout time.Duration, allowPrivate bool) *net.Dialer {
	return &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second, Control: dialControl(allowPrivate)}
}

// NewClient returns an HTTP client that refuses blocked destinations at dial
// time. It ignores proxy environment variables (a proxy would turn the check
// into one on the proxy) and does not follow redirects, so a credential is
// never forwarded to a host the configured URL did not name.
func NewClient(timeout time.Duration, allowPrivate bool) *http.Client {
	return NewClientWith(timeout, Options{AllowPrivate: allowPrivate})
}

// maxRedirects bounds a same-host redirect chain.
const maxRedirects = 5

// Options tune NewClientWith.
type Options struct {
	// AllowPrivate is the operator's dev switch (see AllowPrivateFromEnv).
	AllowPrivate bool
	// SameHostRedirects follows up to five redirects that stay on the host
	// the request started on (an http to https upgrade on the default ports
	// counts as the same host), never https to http. Any other redirect is an
	// error. Without it no redirect is followed and the 3xx is returned.
	SameHostRedirects bool
	// TLSConfig, when set, is the transport's client TLS configuration (a
	// client certificate and a pinned CA, for mTLS). The dial check is
	// unchanged: it sits below TLS, on the TCP connect.
	TLSConfig *tls.Config
}

// NewClientWith is NewClient with options. The dial check applies on every
// hop whatever the options.
func NewClientWith(timeout time.Duration, o Options) *http.Client {
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: dialControl(o.AllowPrivate)}
	check := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if o.SameHostRedirects {
		check = sameHostRedirect(o.AllowPrivate)
	}
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				conn, err := d.DialContext(ctx, network, addr)
				// net wraps the refusal in an OpError whose text says
				// "dial tcp [addr]:port: ...". Hand back the refusal alone.
				var be *blockedError
				if err != nil && errors.As(err, &be) {
					return nil, be
				}
				return conn, err
			},
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       90 * time.Second,
			TLSClientConfig:       o.TLSConfig,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: time.Second,
		},
		CheckRedirect: check,
	}
}

// sameHostRedirect is the CheckRedirect for Options.SameHostRedirects. Every
// hop is checked as a request URL again; the dial check covers the address.
func sameHostRedirect(allowPrivate bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > maxRedirects {
			return &redirectError{fmt.Sprintf("stopped after %d redirects", maxRedirects)}
		}
		shown := shownRequestURL(req.URL)
		if err := checkParsedRequestURL(req.URL, shown, allowPrivate); err != nil {
			return &redirectError{"redirect refused: " + err.Error()}
		}
		first, prev := via[0].URL, via[len(via)-1].URL
		if prev.Scheme == "https" && req.URL.Scheme == "http" {
			return &redirectError{fmt.Sprintf("redirect from https to http refused (%s)", shown)}
		}
		sameHost := strings.EqualFold(first.Hostname(), req.URL.Hostname())
		samePort := effectivePort(prev) == effectivePort(req.URL) || isHTTPUpgrade(prev, req.URL)
		if !sameHost || !samePort {
			return &redirectError{fmt.Sprintf("redirect to another host refused (%s to %s)", first.Host, req.URL.Host)}
		}
		return nil
	}
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

// isHTTPUpgrade reports an http to https hop between the default ports.
func isHTTPUpgrade(from, to *url.URL) bool {
	return from.Scheme == "http" && to.Scheme == "https" &&
		effectivePort(from) == "80" && effectivePort(to) == "443"
}

// shownRequestURL is how a refused redirect, and Detail, name a request URL:
// scheme, host and path, with userinfo redacted. The query and fragment are
// dropped, since the Location may carry a key there (and a relative one
// inherits the userinfo of the request). A URL RedactURL will not show stays
// hidden.
func shownRequestURL(u *url.URL) string {
	const invalid = "[invalid URL]"
	if RedactURL(u.String()) == invalid {
		return invalid
	}
	c := *u
	c.RawQuery, c.ForceQuery, c.Fragment, c.RawFragment = "", false, "", ""
	return RedactURL(c.String())
}

// redirectError is a refused redirect. Its text names hosts (no userinfo) and
// URLs through shownRequestURL only, so no query or credential: UserMessage
// may show it as it is.
type redirectError struct{ msg string }

func (e *redirectError) Error() string { return e.msg }
