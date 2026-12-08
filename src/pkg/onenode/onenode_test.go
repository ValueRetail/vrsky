package onenode

import (
	"errors"
	"sort"
	"strings"
	"testing"
)

func TestSeveral(t *testing.T) {
	tests := []struct {
		name  string
		kind  string
		ids   []string
		err   bool
		wants []string // in the error text
	}{
		{name: "no node", kind: "sitoo"},
		{name: "one node", kind: "sitoo", ids: []string{"p1"}},
		{name: "two nodes", kind: "sitoo", ids: []string{"p1", "p2"}, err: true,
			wants: []string{"2 Sitoo destination nodes", "p1, p2", "retry the message from the DLQ"}},
		{name: "three nodes", kind: "sap_s4hana", ids: []string{"a", "b", "c"}, err: true,
			wants: []string{"3 SAP S/4HANA destination nodes", "a, b, c"}},
		{name: "unknown kind keeps its own name", kind: "other", ids: []string{"a", "b"}, err: true,
			wants: []string{"2 other destination nodes"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Several(tc.kind, tc.ids)
			if (err != nil) != tc.err {
				t.Fatalf("Several = %v, want error %v", err, tc.err)
			}
			if err == nil {
				return
			}
			if !errors.Is(err, ErrSeveral) {
				t.Errorf("error %v does not wrap ErrSeveral", err)
			}
			for _, w := range tc.wants {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error %q does not contain %q", err, w)
				}
			}
		})
	}
}

func TestOnlyAndKinds(t *testing.T) {
	want := []string{"brightpearl", "business_central", "front_systems", "sap_s4hana", "sitoo", "visma"}
	got := Kinds()
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("Kinds = %v, want %v", got, want)
	}
	for _, k := range want {
		if !Only(k) {
			t.Errorf("Only(%q) = false", k)
		}
	}
	for _, k := range []string{"http", "kafka", "sftp", "salesforce", ""} {
		if Only(k) {
			t.Errorf("Only(%q) = true; that destination fans out", k)
		}
	}
}
