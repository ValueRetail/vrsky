// Package fieldfilter applies a data-sharing agreement's field rules to a
// payload.
//
// The payload must be JSON: one object (a record) or an array of objects. In
// every record, denied names and names matching UnsafeFieldPatterns are
// removed at any depth. Allowed names restrict the record's own fields only:
// an allowed field keeps everything below it that is not denied. Names are
// compared without regard to case.
//
// Anything else (CSV, XML, binary, a bare value, an array holding anything
// but objects) is refused with ErrNotFilterable, never passed through.
package fieldfilter

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
)

// UnsafeFieldPatterns are removed from every payload Filter is applied to:
// a field whose name contains one of them, whatever the explicit lists say.
var UnsafeFieldPatterns = []string{
	"password", "secret", "token", "key", "price", "credential", "private",
}

// ErrNotFilterable means field rules cannot be applied to the payload. Its
// text holds nothing from the payload, so it can be shown to either workspace.
var ErrNotFilterable = errors.New("field rules can only be applied to a JSON object or an array of JSON objects")

// maxDepth is how deep a payload may nest, the limit encoding/json has when it
// decodes a whole value.
const maxDepth = 10000

// Filter returns data with the field rules applied. The error is always
// ErrNotFilterable, and then nothing is returned.
//
// It copies the document token by token, so it needs room for the result and
// not for a decoded copy of the payload.
func Filter(data []byte, allowed, denied []string) (json.RawMessage, error) {
	f := filter{allowed: nameSet(allowed), denied: nameSet(denied), dec: json.NewDecoder(bytes.NewReader(data))}
	f.dec.UseNumber() // a number keeps its digits
	f.out.Grow(len(data))
	f.enc = json.NewEncoder(&f.out)
	f.enc.SetEscapeHTML(false)
	if err := f.document(); err != nil {
		return nil, ErrNotFilterable
	}
	return f.out.Bytes(), nil
}

// MatchesUnsafePattern checks if a lowercase field name contains any unsafe pattern.
func MatchesUnsafePattern(fieldLower string) bool {
	for _, pattern := range UnsafeFieldPatterns {
		if strings.Contains(fieldLower, pattern) {
			return true
		}
	}
	return false
}

type filter struct {
	allowed, denied map[string]bool
	dec             *json.Decoder
	out             bytes.Buffer
	enc             *json.Encoder // writes to out
}

var errNotRecords = errors.New("not a record or an array of records")

// document copies the one JSON document in the input.
func (f *filter) document() error {
	tok, err := f.dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		err = f.object(true, 1)
	case json.Delim('['):
		err = f.array(1, func() error {
			tok, err := f.dec.Token()
			if err != nil {
				return err
			}
			if tok != json.Delim('{') {
				return errNotRecords
			}
			return f.object(true, 2)
		})
	default:
		return errNotRecords
	}
	if err != nil {
		return err
	}
	// A second value after the first (one object per line, say) is not one
	// JSON document.
	if _, err := f.dec.Token(); !errors.Is(err, io.EOF) {
		return errNotRecords
	}
	return nil
}

// object copies an object whose opening brace has been read. record is true
// for a record, whose own fields the allowed names restrict.
func (f *filter) object(record bool, depth int) error {
	f.out.WriteByte('{')
	first := true
	for f.dec.More() {
		tok, err := f.dec.Token()
		if err != nil {
			return err
		}
		name, ok := tok.(string)
		if !ok {
			return errNotRecords
		}
		if f.drops(name, record) {
			var skipped json.RawMessage
			if err := f.dec.Decode(&skipped); err != nil {
				return err
			}
			continue
		}
		if !first {
			f.out.WriteByte(',')
		}
		first = false
		if err := f.scalar(name); err != nil {
			return err
		}
		f.out.WriteByte(':')
		if err := f.value(depth); err != nil {
			return err
		}
	}
	if _, err := f.dec.Token(); err != nil { // the closing brace
		return err
	}
	f.out.WriteByte('}')
	return nil
}

// array copies an array whose opening bracket has been read, each element
// through element.
func (f *filter) array(depth int, element func() error) error {
	if depth > maxDepth {
		return errNotRecords
	}
	f.out.WriteByte('[')
	for first := true; f.dec.More(); first = false {
		if !first {
			f.out.WriteByte(',')
		}
		if err := element(); err != nil {
			return err
		}
	}
	if _, err := f.dec.Token(); err != nil { // the closing bracket
		return err
	}
	f.out.WriteByte(']')
	return nil
}

// value copies the next value of a field or of an array inside one.
func (f *filter) value(depth int) error {
	tok, err := f.dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		if depth >= maxDepth {
			return errNotRecords
		}
		return f.object(false, depth+1)
	case json.Delim('['):
		return f.array(depth+1, func() error { return f.value(depth + 1) })
	}
	return f.scalar(tok)
}

func (f *filter) scalar(v any) error {
	if err := f.enc.Encode(v); err != nil {
		return err
	}
	f.out.Truncate(f.out.Len() - 1) // the newline Encode adds
	return nil
}

// drops reports whether the rules remove a field of this name. The allowed
// names only count in a record's own fields.
func (f *filter) drops(name string, record bool) bool {
	lower := fold(name)
	if f.denied[lower] || MatchesUnsafePattern(lower) {
		return true
	}
	return record && len(f.allowed) > 0 && !f.allowed[lower]
}

func nameSet(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[fold(n)] = true
	}
	return set
}

// fold maps a name to the form both sides are compared in. Upper case first,
// then lower: encoding/json matches ſ (U+017F) to s and the Kelvin sign
// (U+212A) to k, and strings.ToLower alone leaves ſ as it is, so a receiver
// decoding into a struct would fill a field the rules removed.
func fold(name string) string {
	return strings.ToLower(strings.ToUpper(name))
}
