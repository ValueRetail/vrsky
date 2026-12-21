package fieldfilter

import (
	"errors"
	"strings"
	"testing"
)

func TestFilter(t *testing.T) {
	cases := []struct {
		name            string
		in              string
		allowed, denied []string
		want            string
	}{
		{name: "denied name in an object", in: `{"a":1,"city":"x"}`, denied: []string{"city"}, want: `{"a":1}`},
		{name: "unsafe pattern without any list", in: `{"a":1,"api_key":"x","unit_price":2}`, want: `{"a":1}`},
		{name: "every element of an array", in: ` [{"a":1,"city":"x"},{"city":"y","b":2}]`, denied: []string{"city"}, want: `[{"a":1},{"b":2}]`},
		{name: "an empty array", in: `[]`, denied: []string{"city"}, want: `[]`},
		{name: "denied name at every depth", in: `{"a":{"city":"x","b":[{"city":"y","c":3},[{"city":"z"}]]}}`, denied: []string{"city"}, want: `{"a":{"b":[{"c":3},[{}]]}}`},
		{name: "unsafe pattern at depth", in: `[{"a":{"b":{"password":"x","c":1}}}]`, want: `[{"a":{"b":{"c":1}}}]`},
		{name: "allowed names restrict the record's own fields", in: `[{"a":{"free":1},"b":2}]`, allowed: []string{"a"}, want: `[{"a":{"free":1}}]`},
		{name: "denied wins inside an allowed field", in: `{"a":{"city":"x","free":1},"b":2}`, allowed: []string{"a"}, denied: []string{"city"}, want: `{"a":{"free":1}}`},
		{name: "denied wins over allowed", in: `{"a":1,"city":"x"}`, allowed: []string{"a", "city"}, denied: []string{"city"}, want: `{"a":1}`},
		{name: "case does not matter, outside ASCII either", in: `{"CITY":1,"Område":2,"OMRÅDE":3,"områse":4}`, denied: []string{"city", "område"}, want: `{"områse":4}`},
		{name: "names encoding/json folds to a denied one", in: "{\"\u017fsn\":1,\"pa\u017fsword\":2,\"\u212aey\":3,\"a\":1}", denied: []string{"ssn", "key"}, want: `{"a":1}`},
		{name: "names encoding/json folds to an allowed one", in: "{\"\u212aind\":1,\"b\":2}", allowed: []string{"kind"}, want: "{\"\u212aind\":1}"},
		{name: "a repeated name", in: `{"city":1,"City":2,"a":1,"city":3}`, denied: []string{"city"}, want: `{"a":1}`},
		{name: "an escaped name", in: `{"city":1,"a":1}`, denied: []string{"city"}, want: `{"a":1}`},
		{name: "numbers keep their digits", in: `[{"a":12345678901234567890,"b":1.10}]`, denied: []string{"city"}, want: `[{"a":12345678901234567890,"b":1.10}]`},
		{name: "scalars in a field are kept", in: `{"a":[1,"x",null,true]}`, denied: []string{"city"}, want: `{"a":[1,"x",null,true]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Filter([]byte(tc.in), tc.allowed, tc.denied)
			if err != nil {
				t.Fatalf("Filter: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestFilter_RefusesWhatItCannotFilter(t *testing.T) {
	for name, in := range map[string]string{
		"empty":                    "",
		"blank":                    "  \n",
		"csv":                      "id,city\n1,canary\n",
		"xml":                      "<r><city>canary</city></r>",
		"binary":                   "\x89PNG\r\n\x1a\ncanary",
		"string":                   `"canary"`,
		"number":                   `42`,
		"null":                     `null`,
		"array of scalars":         `["canary"]`,
		"array of arrays":          `[["canary"]]`,
		"objects and one scalar":   `[{"a":1},"canary"]`,
		"array holding null":       `[null]`,
		"one object per line":      "{\"a\":1}\n{\"city\":\"canary\"}",
		"broken object":            `{"city":"canary"`,
		"broken array":             `[{"city":"canary"}`,
		"text after the document":  `{"a":1} canary`,
		"text after the array":     `[{"a":1}] canary`,
		"nested too deep":          `{"a":` + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + `}`,
		"trailing comma":           `[{"a":1},]`,
		"elements without a comma": `[{"a":1} {"city":"canary"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Filter([]byte(in), nil, []string{"city"})
			if !errors.Is(err, ErrNotFilterable) {
				t.Fatalf("err = %v, want ErrNotFilterable", err)
			}
			if got != nil {
				t.Errorf("returned %q with the error, want nothing", got)
			}
			if strings.Contains(err.Error(), "canary") {
				t.Errorf("the error carries content: %v", err)
			}
		})
	}
}
