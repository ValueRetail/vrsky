package objectstore

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"google.golang.org/api/googleapi"
)

// Errors that leave the Azure and GCS stores never carry a request URL's query
// string (#872). With a SAS connection string the query is the credential
// (sv, se, sp, sig), and the query of a GCS resumable upload holds upload_id,
// which is enough to write to that upload. Scheme, host and path stay.
//
// The error is rebuilt, not wrapped. A wrapper with a safe Error() would still
// hand out the original through errors.Unwrap and errors.As, and that one
// prints the query.

// cleanErr returns err without any request URL's query, at any depth. An error
// that carries none comes back unchanged. In a rebuilt chain:
//
//   - *url.Error and *azcore.ResponseError are copies of the same type, so
//     errors.As finds them, Timeout() and the status and error code included;
//   - what is below them without a query is the original value, so errors.Is
//     finds context.Canceled, context.DeadlineExceeded or a syscall.Errno;
//   - a wrapper around one of them keeps its words and what errors.Is matched,
//     but not its own type: the original holds the query.
func cleanErr(err error) error {
	out, _ := cleanTree(err)
	return out
}

// cleanTree is cleanErr, and reports whether anything had to be rebuilt.
func cleanTree(err error) (error, bool) {
	if isNil(err) {
		return err, false
	}
	switch e := err.(type) {
	case *url.Error:
		return cleanURLError(e), true
	case *azcore.ResponseError:
		return cleanResponseError(e), true
	case *googleapi.Error:
		// Google's own answer, not the request. Its text may hold a help link
		// whose query belongs there, and gcsCondErr looks for this type.
		return err, false
	}

	var causes []error
	switch w := err.(type) {
	case interface{ Unwrap() []error }:
		causes = w.Unwrap()
	case interface{ Unwrap() error }:
		if c := w.Unwrap(); c != nil {
			causes = []error{c}
		}
	}
	if len(causes) == 0 {
		// A leaf: the SDK may have put the URL in plain text.
		text := err.Error()
		clean := dropQueries(text)
		if clean == text {
			return err, false
		}
		return &cleanedError{text: clean, match: matcher(err)}, true
	}

	text := err.Error()
	own := text // the wrapper's own words
	var kept []error
	changed, reworded := false, false
	for _, c := range causes {
		if isNil(c) {
			continue
		}
		raw := c.Error()
		own = strings.ReplaceAll(own, raw, "")
		cc, ch := cleanTree(c)
		kept = append(kept, cc)
		if !ch {
			continue
		}
		changed = true
		if strings.Contains(text, raw) {
			text = strings.ReplaceAll(text, raw, cc.Error())
		} else {
			reworded = true
		}
	}
	if !changed && dropQueries(own) == own {
		return err, false
	}
	if reworded {
		// The wrapper says it in other words, which may include the query.
		texts := make([]string, len(kept))
		for i, c := range kept {
			texts[i] = c.Error()
		}
		text = strings.Join(texts, "; ")
	}
	return &cleanedError{text: dropQueries(text), causes: kept, match: matcher(err)}, true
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

// cleanedError stands in for a wrapper or a plain text error that quoted a
// query. It does not hold the original, only what errors.Is needs of it.
type cleanedError struct {
	text   string
	causes []error
	match  func(target error) bool
}

func (e *cleanedError) Error() string        { return e.text }
func (e *cleanedError) Unwrap() []error      { return e.causes }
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

func cleanURLError(e *url.Error) error {
	if e.Op == "parse" {
		return &url.Error{Op: e.Op, URL: hiddenURL, Err: errNotAURL}
	}
	inner, _ := cleanTree(e.Err)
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
	azureCode      = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)
	azureRequestID = regexp.MustCompile(`^[0-9A-Fa-f-]{1,64}$`)
)

// cleanResponseError copies a service error with the method, scheme, host,
// path, status, error code and request id. The body, the headers and the
// status line's own words are left out: the service, or a proxy in front of
// it, decides what is in them, and an authentication failure's body describes
// the signed request.
func cleanResponseError(e *azcore.ResponseError) error {
	out := &azcore.ResponseError{StatusCode: e.StatusCode}
	if azureCode.MatchString(e.ErrorCode) {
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

// textQuery is a URL's query or fragment as error texts quote it.
var textQuery = regexp.MustCompile("[a-zA-Z][a-zA-Z0-9+.-]*://[^\\s\"'<>`?#]*[?#][^\\s\"'<>`]*")

func dropQueries(s string) string {
	return textQuery.ReplaceAllStringFunc(s, func(raw string) string {
		// "GET https://h/p?k=v: refused": the ":" belongs to the sentence.
		tail := raw[len(strings.TrimRight(raw, ".,;:)")):]
		return raw[:strings.IndexAny(raw, "?#")] + tail
	})
}
