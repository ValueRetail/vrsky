package objectstore

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"google.golang.org/api/googleapi"
)

// Errors that leave the Azure and GCS stores carry no credential (#872). With a
// SAS connection string the query of every Azure request URL is the credential
// (sv, se, sp, sig), and the query of a GCS resumable upload holds upload_id,
// which is enough to write to that upload. Scheme, host and path stay.
//
// The query is not only in the URL. Go's HTTP client and the SDK quote a
// malformed answer in their error, and an answer may repeat the request: whole,
// in part, or encoded. No pattern finds it for sure, so text that may come from
// an answer is not searched but left out, and the type of the error is named
// instead.
//
// The error is rebuilt, not wrapped. A wrapper with a safe Error() would still
// hand out the original through errors.Unwrap and errors.As, and that one
// prints the query.

// CleanErr returns the error of an Azure storage request without anything the
// request's query could be in. Use it on every error an Azure client returns
// from a request, not on one from building the client: the SDK's own fixed
// texts are left out too, as they can't be told from an answer's. In the
// returned chain:
//
//   - *url.Error, *azcore.ResponseError and *net.OpError are of the same type,
//     so errors.As finds them, Timeout() and the status and error code included;
//   - an error that can't hold foreign text (see fixedText) is the original
//     value: the context errors, io.EOF, a syscall.Errno, a *net.DNSError;
//   - any other error is replaced by its type name, or by its causes' texts. It
//     still matches what errors.Is matched, but has lost its type.
func CleanErr(err error) error {
	out, _ := cleaner{strict: true}.tree(err)
	return out
}

// cleanPlain is for errors that can't quote an answer to an Azure request: the
// GCS client's, and the ones of a body a caller passed in. It keeps texts and
// drops the query of any URL in them. Below a *url.Error for an upload session
// it does what CleanErr does.
func cleanPlain(err error) error {
	out, _ := cleaner{}.tree(err)
	return out
}

type cleaner struct{ strict bool }

// tree cleans err and everything below it, and reports whether anything had to
// be rebuilt.
func (c cleaner) tree(err error) (error, bool) {
	if isNil(err) {
		return err, false
	}
	switch e := err.(type) {
	case *url.Error:
		return c.urlError(e), true
	case *azcore.ResponseError:
		return cleanResponseError(e), true
	case *googleapi.Error:
		return cleanGoogleError(e), true
	case *net.OpError:
		inner, changed := c.tree(e.Err)
		if !changed {
			return err, false
		}
		out := *e
		out.Err = inner
		return &out, true
	}
	if c.strict && fixedText(err) {
		return err, false
	}

	var causes []error
	switch w := err.(type) {
	case interface{ Unwrap() []error }:
		causes = w.Unwrap()
	case interface{ Unwrap() error }:
		causes = []error{w.Unwrap()}
	}
	causes = slices.DeleteFunc(slices.Clone(causes), isNil)
	if len(causes) == 0 {
		if c.strict {
			return c.replace(err, fmt.Sprintf("text left out, it may repeat the request (%T)", err), nil), true
		}
		text := err.Error()
		clean := dropQueries(text)
		if clean == text {
			return err, false
		}
		return c.replace(err, clean, nil), true
	}

	text := err.Error()
	own := text // the wrapper's own words
	kept, texts := make([]error, len(causes)), make([]string, len(causes))
	changed, reworded := false, c.strict
	for i, cause := range causes {
		raw := cause.Error()
		own = strings.ReplaceAll(own, raw, "")
		clean, ch := c.tree(cause)
		kept[i], texts[i] = clean, clean.Error()
		if !ch {
			continue
		}
		changed = true
		if strings.Contains(text, raw) {
			text = strings.ReplaceAll(text, raw, clean.Error())
		} else {
			reworded = true
		}
	}
	if !c.strict && !changed && dropQueries(own) == own {
		return err, false
	}
	if reworded {
		// The wrapper's own words can't be trusted: strict, or it says its
		// cause in other words, which may include the query.
		text = strings.Join(texts, "; ")
	}
	return c.replace(err, dropQueries(text), kept), true
}

func (c cleaner) replace(err error, text string, causes []error) error {
	t, ok := err.(interface{ Timeout() bool })
	return &cleanedError{text: text, causes: causes, match: matcher(err), timeout: ok && t.Timeout(), strict: c.strict}
}

// fixedText reports an error whose text is the library's own, or names only the
// host, an address or a certificate, all of which come before the request.
func fixedText(err error) bool {
	switch e := err.(type) {
	case *net.DNSError, *net.AddrError, *os.SyscallError,
		*tls.CertificateVerificationError, tls.RecordHeaderError,
		x509.UnknownAuthorityError, x509.HostnameError, x509.CertificateInvalidError:
		return true
	case *cleanedError:
		return e.strict
	}
	switch err {
	case io.EOF, io.ErrUnexpectedEOF, context.Canceled, http.ErrSchemeMismatch:
		return true
	}
	// A number (syscall.Errno, a TLS alert) or an empty struct (a deadline, a
	// closed connection) has no room for foreign text.
	t := reflect.TypeOf(err)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return true
	case reflect.Struct:
		return t.NumField() == 0
	}
	return false
}

// isNil reports nil, and a nil pointer held in an error: its Error and Unwrap
// panic.
func isNil(err error) bool {
	if err == nil {
		return true
	}
	v := reflect.ValueOf(err)
	return v.Kind() == reflect.Pointer && v.IsNil()
}

// cleanedError stands in for a wrapper or a plain text error. It does not hand
// out the original, only answers for it what errors.Is and url.Error.Timeout
// ask.
type cleanedError struct {
	text    string
	causes  []error
	match   func(target error) bool
	timeout bool
	strict  bool // made by CleanErr, which leaves it alone the second time
}

func (e *cleanedError) Error() string        { return e.text }
func (e *cleanedError) Unwrap() []error      { return e.causes }
func (e *cleanedError) Timeout() bool        { return e.timeout }
func (e *cleanedError) Is(target error) bool { return e.match(target) }

// matcher answers errors.Is as err itself does, without its causes.
func matcher(err error) func(error) bool {
	return func(target error) bool {
		if target != nil && reflect.TypeOf(target).Comparable() && err == target {
			return true
		}
		is, ok := err.(interface{ Is(error) bool })
		return ok && is.Is(target)
	}
}

// errNotAURL replaces the reason of a URL parse error. The library's own
// reason may quote a part of the input: `invalid port ":..." after host`.
var errNotAURL = errors.New("the endpoint and the bucket or container name do not make a valid URL")

// hiddenURL stands for a URL that does not parse. It has no characters that a
// second pass, or safeurl.Detail, would escape.
const hiddenURL = "invalid-URL"

func (c cleaner) urlError(e *url.Error) error {
	if e.Op == "parse" {
		return &url.Error{Op: e.Op, URL: hiddenURL, Err: errNotAURL}
	}
	if strings.Contains(e.URL, "upload_id=") {
		c.strict = true
	}
	inner, _ := c.tree(e.Err)
	return &url.Error{Op: e.Op, URL: shownURL(e.URL), Err: inner}
}

// shownURL is raw as scheme, host and path. safeurl.LogURL does the same for a
// URL a tenant typed, and shows nothing when the path holds an "@", which may
// be a misplaced password there. Here it is an object key.
func shownURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return hiddenURL
	}
	if u.User != nil {
		u.User = url.User("xxxxx")
	}
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	return u.String()
}

var (
	// Error codes and reasons are single words: BlobNotFound, InvalidMd5.
	codeWord = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]{0,63}$`)
	// A request id is a UUID.
	azureRequestID = regexp.MustCompile(`^[0-9A-Fa-f]{8}(-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}$`)
)

// cleanResponseError copies a service error with the method, scheme, host,
// path, status, error code and request id. The body, the headers and the
// status line's own words are left out: the service, or a proxy in front of
// it, decides what is in them, and an authentication failure's body describes
// the signed request.
func cleanResponseError(e *azcore.ResponseError) error {
	out := &azcore.ResponseError{StatusCode: e.StatusCode}
	if codeWord.MatchString(e.ErrorCode) {
		out.ErrorCode = e.ErrorCode
	}
	if e.RawResponse == nil {
		return out
	}
	const codeHeader, idHeader = "X-Ms-Error-Code", "X-Ms-Request-Id"
	resp := &http.Response{
		StatusCode: e.RawResponse.StatusCode,
		Status:     strings.TrimSpace(strconv.Itoa(e.RawResponse.StatusCode) + " " + http.StatusText(e.RawResponse.StatusCode)),
		Header:     http.Header{},
	}
	if out.ErrorCode != "" {
		resp.Header.Set(codeHeader, out.ErrorCode)
	}
	note := "Response body left out"
	if id := e.RawResponse.Header.Get(idHeader); azureRequestID.MatchString(id) {
		resp.Header.Set(idHeader, id)
		note += " (request id " + id + ")"
	}
	if r := e.RawResponse.Request; r != nil {
		resp.Request = &http.Request{Method: r.Method, URL: &url.URL{}, Header: http.Header{}}
		if r.URL != nil {
			resp.Request.URL = &url.URL{Scheme: r.URL.Scheme, Host: r.URL.Host, Path: r.URL.Path}
		}
	}
	resp.Body = io.NopCloser(strings.NewReader(note))
	out.RawResponse = resp
	return out
}

// cleanGoogleError copies a Google answer with the status and the reasons
// ("forbidden", "notFound"). Like cleanResponseError it leaves out what the
// answer says in free text, and the headers, where X-Guploader-Uploadid is the
// upload session's id.
func cleanGoogleError(e *googleapi.Error) error {
	out := &googleapi.Error{Code: e.Code, Message: http.StatusText(e.Code), Header: http.Header{}}
	if out.Message == "" {
		out.Message = "unknown status"
	}
	for _, item := range e.Errors {
		if codeWord.MatchString(item.Reason) {
			out.Errors = append(out.Errors, googleapi.ErrorItem{Reason: item.Reason, Message: out.Message})
		}
	}
	return out
}

// textQuery is a URL's query or fragment as error texts quote it, or the query
// of a path alone.
var textQuery = regexp.MustCompile("[a-zA-Z][a-zA-Z0-9+.-]*://[^\\s\"'<>`?#]*[?#][^\\s\"'<>`]*" +
	"|/[^\\s\"'<>`?#]*\\?[^\\s\"'<>`]*=[^\\s\"'<>`]*")

func dropQueries(s string) string {
	return textQuery.ReplaceAllStringFunc(s, func(raw string) string {
		// "GET https://h/p?k=v: refused": the ":" belongs to the sentence.
		tail := raw[len(strings.TrimRight(raw, ".,;:)")):]
		return raw[:strings.IndexAny(raw, "?#")] + tail
	})
}
