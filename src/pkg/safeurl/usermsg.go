package safeurl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"strings"
	"syscall"
)

// UserMessage maps the error of an outgoing HTTP request to a fixed text that
// is safe to show a tenant (the activity feed, a sample-data response, a
// dead-lettered message's X-Vrsky-Last-Error header). The raw text of a
// transport error names the resolver ("lookup x on 10.0.0.10:53"), the
// resolved address ("dial tcp 10.1.2.3:443") and the full request URL, which
// may carry a key in the query. It returns false for an error that is not a
// transport error (an HTTP status, a parse failure), which the caller words
// itself. Log the detail with Detail(err) before showing the text.
func UserMessage(err error) (text string, ok bool) {
	if err == nil {
		return "", false
	}
	// errors.As and errors.Is call Unwrap, which panics on a typed nil in
	// the chain (a nil *url.Error wrapped as an error).
	defer func() {
		if recover() != nil {
			text, ok = "request failed", true
		}
	}()
	var (
		dnsErr  *net.DNSError
		redir   *redirectError
		unknown x509.UnknownAuthorityError
		invalid x509.CertificateInvalidError
		host    x509.HostnameError
		verify  *tls.CertificateVerificationError
		netErr  net.Error
		opErr   *net.OpError
		urlErr  *url.Error
	)
	switch {
	case errors.Is(err, ErrBlockedAddress):
		return "target address not allowed", true
	case errors.As(err, &redir):
		return redir.msg, true
	case errors.As(err, &dnsErr):
		return "host name could not be resolved", true
	case errors.As(err, &unknown), errors.As(err, &invalid), errors.As(err, &host), errors.As(err, &verify):
		return "TLS certificate could not be verified", true
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "request timed out", true
	case errors.Is(err, context.Canceled):
		return "request cancelled", true
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused", true
	case errors.As(err, &opErr):
		return "connection failed", true
	case errors.As(err, &urlErr):
		return "request failed", true
	}
	return "", false
}

// TenantText returns err's text with what a tenant must not read taken out
// (#819). It is for any place an error reaches a tenant as text: a
// dead-lettered message's X-Vrsky-Last-Error header, an activity event, a
// test-connection or sample-data answer. Every transport error in the chain
// (*url.Error, *net.OpError, *net.DNSError, a TLS certificate error, a
// refused dial or redirect) is replaced by its UserMessage text, so the
// caller's own wording around it stays: "visma post invoice: connection
// refused". A *url.Error from parsing becomes "URL is not valid". If a
// wrapper reworded the cause so its text cannot be found, only the fixed
// texts are returned. What is left is scrubbed, for text that was flattened
// with %v before it got here: a URL keeps scheme, host and path (userinfo
// redacted, query and fragment dropped), and an IP address becomes
// "[address]". Log Detail(err) next to it.
func TenantText(err error) (out string) {
	if err == nil {
		return ""
	}
	// A chain holding a typed nil can panic in Error or Unwrap, and the
	// dead-letter path calls this outside the handler's recover: one bad
	// error would crash the worker on every redelivery.
	defer func() {
		if recover() != nil {
			out = "request failed"
		}
	}()
	msg := err.Error()
	var texts []string
	lost := false
	for _, n := range transportErrors(err) {
		text := transportText(n)
		texts = append(texts, text)
		raw := n.Error()
		if raw == "" {
			continue
		}
		if !strings.Contains(msg, raw) {
			lost = true
			continue
		}
		msg = strings.ReplaceAll(msg, raw, text)
	}
	if lost {
		msg = strings.Join(uniq(texts), "; ")
	}
	return scrubText(msg)
}

// TenantTextLogged logs Detail(err) as a warning under msg (when logger is
// not nil) and returns TenantText(err): the pair every test-connection,
// sample-data and discovery answer needs.
func TenantTextLogged(logger *slog.Logger, msg string, err error) (out string) {
	defer func() {
		if recover() != nil {
			out = "request failed"
		}
	}()
	if logger != nil && err != nil {
		logger.Warn(msg, "error", Detail(err))
	}
	return TenantText(err)
}

// transportErrors returns the outermost transport errors in err's tree: a
// branch is not followed past the first one, whose text holds its causes'.
func transportErrors(err error) []error {
	var out []error
	var walk func(error)
	walk = func(e error) {
		for e != nil && !isNilPointer(e) {
			if isTransportError(e) {
				out = append(out, e)
				return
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

func isTransportError(e error) bool {
	switch e.(type) {
	case *url.Error, *net.OpError, *net.DNSError, *net.AddrError,
		*tls.CertificateVerificationError, x509.UnknownAuthorityError,
		x509.CertificateInvalidError, x509.HostnameError,
		*blockedError, *redirectError:
		return true
	}
	return false
}

// transportText is the fixed text for one transport error.
func transportText(e error) string {
	if ue, ok := e.(*url.Error); ok && ue.Op == "parse" {
		return "URL is not valid"
	}
	// Its Err is a fixed library text ("missing port in address"); Addr is
	// what the tenant typed or what a name resolved to, so it is left out.
	if ae, ok := e.(*net.AddrError); ok {
		return "address is not valid: " + ae.Err
	}
	if text, ok := UserMessage(e); ok {
		return text
	}
	return "connection failed"
}

func uniq(ss []string) []string {
	seen := make(map[string]bool, len(ss))
	out := ss[:0:0]
	for _, s := range ss {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

var (
	// A URL as error texts quote it: up to white space or a quote.
	textURL = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.\-]*://[^\s"'<>` + "`" + `]+`)
	// An IPv4 address, with a port if one follows.
	textIPv4 = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}(?::\d+)?\b`)
	// An IPv6 address in brackets (as Go prints one with a port), a zone
	// included: at least two colons.
	textIPv6 = regexp.MustCompile(`\[[0-9A-Za-z.%_-]*:[0-9A-Za-z.%_-]*:[0-9A-Za-z:.%_-]*\](?::\d+)?`)
)

// scrubText drops what a flattened error text may still carry: a URL's
// userinfo, query and fragment, and IP addresses.
func scrubText(s string) string {
	s = textURL.ReplaceAllStringFunc(s, func(raw string) string {
		// "GET https://h/p?k=v: 500": the ":" belongs to the sentence.
		trimmed := strings.TrimRight(raw, ".,;:)")
		tail := raw[len(trimmed):]
		u, err := url.Parse(trimmed)
		if err != nil {
			return "[invalid URL]" + tail
		}
		return shownRequestURL(u) + tail
	})
	s = textIPv6.ReplaceAllString(s, "[address]")
	return textIPv4.ReplaceAllString(s, "[address]")
}
