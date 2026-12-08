package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// Retailhero catalogue reports (#898): plans/issue-898-catalogue-reports.md.

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func reportProducer() (*catalogueProducer, *memLanes, *fakeClock) {
	p := testProducer()
	lanes := &memLanes{}
	clock := &fakeClock{now: time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)}
	p.lanes, p.clock, p.gapWait = lanes, clock.Now, defaultGapWait
	return p, lanes, clock
}

// The lane of the first report node in deliver's connection.
var testLane = laneKey{tenantID: "tenant-1", connectionID: "conn-1", nodeID: "n1"}

func deliverReportLine(t *testing.T, p *catalogueProducer, rh *retailheroStub, store, line string) error {
	t.Helper()
	env := envelope.New()
	env.Payload = []byte(line + "\n")
	return deliver(t, p, env, "[]", reportNodeJSON(rh.URL(), store))
}

func TestParseReport(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantSeq uint64
		wantErr string
	}{
		{"committed", committedLine(7, 41), 7, ""},
		{"till loaded", tillLoadedLine(8, "v7"), 8, ""},
		{"newline and spaces around", "  " + tillLoadedLine(9, "v7") + "\r\n", 9, ""},
		{"big seq", `{"seq":18446744073709551615}`, 18446744073709551615, ""},
		{"not JSON", `seq=1`, 0, "not a JSON object"},
		{"a list", `[{"seq":1}]`, 0, "not a JSON object"},
		{"truncated", `{"seq":1`, 0, "not a JSON object"},
		{"empty", ``, 0, "not a JSON object"},
		{"no seq", `{"kind":"till-loaded"}`, 0, `has no "seq"`},
		{"seq null", `{"seq":null}`, 0, "not a whole number"},
		{"seq string", `{"seq":"1"}`, 0, "not a whole number"},
		{"seq fraction", `{"seq":1.5}`, 0, "not a whole number"},
		{"seq exponent", `{"seq":1e3}`, 0, "not a whole number"},
		{"seq negative", `{"seq":-1}`, 0, "not a whole number"},
		{"seq zero", `{"seq":0}`, 0, "1 or more"},
		{"seq too large", `{"seq":18446744073709551616}`, 0, "too large"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			line, seq, err := parseReport([]byte(tc.payload))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if seq != tc.wantSeq {
				t.Errorf("seq = %d, want %d", seq, tc.wantSeq)
			}
			if string(line) != strings.TrimSpace(tc.payload) {
				t.Errorf("line = %q, want the payload trimmed", line)
			}
		})
	}
}

// The line reaches Retailhero byte for byte: spacing, key order, escapes and
// numbers as Bifrost wrote them.
func TestReportBody_CarriesTheLineVerbatim(t *testing.T) {
	line := committedLine(3, 12)
	body := reportBody(`D1-store-5 "x"`, []byte(line))
	var got struct {
		StoreID string          `json:"storeId"`
		Report  json.RawMessage `json:"report"`
	}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("body is not JSON: %v\n%s", err, body)
	}
	if got.StoreID != `D1-store-5 "x"` {
		t.Errorf("storeId = %q", got.StoreID)
	}
	if string(got.Report) != line {
		t.Errorf("report = %s\nwant      %s", got.Report, line)
	}
}

// Through Deliver: what each Retailhero answer does to the message and to the
// lane.
func TestDeliverReport_Answers(t *testing.T) {
	tests := []struct {
		name           string
		status         int // 0: the stub's own answer (201)
		wantErr        []string
		wantLane       uint64 // after report 1
		wantDelay      bool
		wantDeadLetter bool // to the DLQ on this attempt (#968)
	}{
		{name: "recorded", wantLane: 1},
		{name: "409 conflict", status: 409, wantErr: []string{"report 1 of store S-1", "409", "fault-409", "report log was lost or replaced"}, wantLane: 1, wantDeadLetter: true},
		{name: "400 invalid", status: 400, wantErr: []string{"report 1 of store S-1", "invalid with 400", "fault-400"}, wantLane: 1, wantDeadLetter: true},
		{name: "422 refused", status: 422, wantErr: []string{"refused it with 422"}, wantLane: 1},
		{name: "404 refused", status: 404, wantErr: []string{"refused it with 404"}, wantLane: 1},
		{name: "401 token", status: 401, wantErr: []string{"401", "check the node's token"}, wantLane: 0},
		// #904 held the lane on a 403. Retailhero's final contract makes it a
		// missing grant or a store this target doesn't serve: final, and the
		// same for every later report of the store, so the lane moves on.
		{name: "403 not granted", status: 403, wantErr: []string{"report 1 of store S-1", "403", "pos-publication.report", "serves store S-1"}, wantLane: 1, wantDeadLetter: true},
		{name: "429 throttled", status: 429, wantErr: []string{"429"}, wantLane: 0, wantDelay: true},
		{name: "503 down", status: 503, wantErr: []string{"answered 503"}, wantLane: 0},
		{name: "500", status: 500, wantErr: []string{"answered 500"}, wantLane: 0},
		{name: "408 timeout", status: 408, wantErr: []string{"answered 408"}, wantLane: 0},
		{name: "425 too early", status: 425, wantErr: []string{"answered 425"}, wantLane: 0},
		{name: "302 redirect", status: 302, wantErr: []string{"answered 302"}, wantLane: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rh := newRetailheroStub(t)
			if tc.status != 0 {
				rh.failNext(tc.status)
			}
			p, lanes, _ := reportProducer()
			err := deliverReportLine(t, p, rh, "S-1", tillLoadedLine(1, "v1"))
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
			} else {
				if err == nil {
					t.Fatal("acked; want a retry")
				}
				if sdk.IsPermanent(err) {
					t.Errorf("err is permanent (dropped); every failure must reach the DLQ: %v", err)
				}
				for _, w := range tc.wantErr {
					if !strings.Contains(err.Error(), w) {
						t.Errorf("err = %q, want %q in it", err, w)
					}
				}
				hasNoSecretOrAddress(t, err.Error(), rh.URL())
				if _, ok := sdk.RetryAfter(err); ok != tc.wantDelay {
					t.Errorf("retry delay present = %v, want %v", ok, tc.wantDelay)
				}
				if got := sdk.IsDeadLetter(err); got != tc.wantDeadLetter {
					t.Errorf("dead-lettered at once = %v, want %v: %v", got, tc.wantDeadLetter, err)
				}
			}
			if got := lanes.get(testLane); got.Seq != tc.wantLane || got.StoreID != "S-1" {
				t.Errorf("lane = %+v, want seq %d of S-1", got, tc.wantLane)
			}
			if a := rh.authHeaders(); len(a) != 1 || a[0] != "Bearer "+stubToken {
				t.Errorf("Authorization = %q", a)
			}
		})
	}
}

func TestDeliverReport_NetworkFailureIsRetriedWithoutAddress(t *testing.T) {
	rh := newRetailheroStub(t)
	url := rh.URL()
	rh.srv.Close()
	p, lanes, _ := reportProducer()
	env := envelope.New()
	env.Payload = []byte(tillLoadedLine(1, "v1"))
	err := deliver(t, p, env, "[]", reportNodeJSON(url, "S-1"))
	if err == nil || sdk.IsPermanent(err) || !strings.Contains(err.Error(), "report 1 of store S-1") {
		t.Fatalf("err = %v", err)
	}
	hasNoSecretOrAddress(t, err.Error(), url)
	if got := lanes.get(testLane); got.Seq != 0 || got.BlockedSince == 0 {
		t.Errorf("lane = %+v, want report 1 still the head, blocked", got)
	}
}

// A report or a node that can't be used is retried and kept in the DLQ, never
// sent and never dropped.
func TestDeliverReport_BadInputGoesToTheDLQ(t *testing.T) {
	tests := []struct {
		name, node, payload, wantErr string
	}{
		{"not a report", "", `{"kind":"till-loaded"}`, `no "seq"`},
		{"plaintext token", `{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"url":"%s","token":"t","store_id":"S-1"}}`, tillLoadedLine(1, "v1"), "plaintext"},
		{"no store", `{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"url":"%s","token_secret_id":"` + harness.TestSecretID + `"}}`, tillLoadedLine(1, "v1"), "no store_id"},
		{"no url", `{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"token_secret_id":"` + harness.TestSecretID + `","store_id":"S-1"}%.0s}`, tillLoadedLine(1, "v1"), "url is required"},
		{"url with a query", `{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"url":"%s?k=v","token_secret_id":"` + harness.TestSecretID + `","store_id":"S-1"}}`, tillLoadedLine(1, "v1"), "query string"},
		{"placeholder", `{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"url":"%s","token_secret_id":"` + harness.TestSecretID + `","store_id":"{secret:abc}"}}`, tillLoadedLine(1, "v1"), "placeholder"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rh := newRetailheroStub(t)
			p, _, _ := reportProducer()
			node := reportNodeJSON(rh.URL(), "S-1")
			if tc.node != "" {
				node = fmt.Sprintf(tc.node, rh.URL())
			}
			env := envelope.New()
			env.Payload = []byte(tc.payload)
			err := deliver(t, p, env, "[]", node)
			if err == nil || sdk.IsPermanent(err) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want a retriable error with %q", err, tc.wantErr)
			}
			if n := len(rh.requestBodies()); n != 0 {
				t.Errorf("Retailhero got %d calls", n)
			}
		})
	}
}

// The lane: reports go in seq order, a redelivery is sent again without
// moving the lane or making a second record, a gap is held and then passed.
func TestReportLane(t *testing.T) {
	type step struct {
		seq      uint64
		version  string // the till-loaded version; another value is other content
		faults   []int
		advance  time.Duration // on the clock, before the step
		wantErr  string        // "" = acked
		wantLane uint64
		wantSent bool // Retailhero got a call in this step
	}
	tests := []struct {
		name        string
		steps       []step
		wantRecords int
	}{
		{"in order", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, wantLane: 2, wantSent: true},
			{seq: 3, wantLane: 3, wantSent: true},
		}, 3},
		{"a new lane starts at its first report", []step{
			{seq: 41, wantLane: 41, wantSent: true},
			{seq: 42, wantLane: 42, wantSent: true},
		}, 2},
		{"redelivery is sent again and does not move the lane", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, wantLane: 2, wantSent: true},
			{seq: 1, wantLane: 2, wantSent: true},
			{seq: 2, wantLane: 2, wantSent: true},
		}, 2},
		{"a redelivery Retailhero refuses still goes to the DLQ", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 1, version: "other", wantErr: "409", wantLane: 1, wantSent: true},
		}, 1},
		{"the next report waits for a head that is being retried", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, faults: []int{503}, wantErr: "answered 503", wantLane: 1, wantSent: true},
			{seq: 3, advance: 30 * time.Second, wantErr: "waits for report 2", wantLane: 1},
			{seq: 2, advance: 30 * time.Second, wantLane: 2, wantSent: true},
			{seq: 3, wantLane: 3, wantSent: true},
		}, 3},
		{"a gap is passed after the wait", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 3, wantErr: "waits for report 2", wantLane: 1},
			{seq: 3, advance: time.Minute, wantErr: "waits for report 2", wantLane: 1},
			{seq: 3, advance: time.Minute, wantLane: 3, wantSent: true},
			{seq: 2, wantLane: 3, wantSent: true}, // late, from the DLQ
			{seq: 4, wantLane: 4, wantSent: true},
		}, 4},
		{"a gap that clears in time is not passed", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 3, wantErr: "waits for report 2", wantLane: 1},
			{seq: 2, advance: 90 * time.Second, wantLane: 2, wantSent: true},
			{seq: 4, advance: 90 * time.Second, wantErr: "waits for report 3", wantLane: 2}, // a new gap waits its own time
		}, 2},
		{"a redelivery of the last report does not restart the gap's clock", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, faults: []int{503}, wantErr: "answered 503", wantLane: 1, wantSent: true},
			{seq: 1, advance: 90 * time.Second, wantLane: 1, wantSent: true},
			{seq: 3, advance: 30 * time.Second, wantLane: 3, wantSent: true},
		}, 2},
		{"a refused head moves the lane on", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, faults: []int{409}, wantErr: "409", wantLane: 2, wantSent: true},
			{seq: 3, wantLane: 3, wantSent: true},
		}, 2},
		{"a 403 moves the lane on: every later report of the store would get it too", []step{
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, faults: []int{403}, wantErr: "pos-publication.report", wantLane: 2, wantSent: true},
			{seq: 3, faults: []int{403}, wantErr: "pos-publication.report", wantLane: 3, wantSent: true},
			{seq: 2, wantLane: 3, wantSent: true}, // replayed once the grant is fixed
		}, 2},
		{"a 400 moves the lane on", []step{
			{seq: 1, faults: []int{400}, wantErr: "invalid with 400", wantLane: 1, wantSent: true},
			{seq: 2, wantLane: 2, wantSent: true},
		}, 1},
		{"a token error holds the lane", []step{
			{seq: 1, faults: []int{401}, wantErr: "401", wantLane: 0, wantSent: true},
			{seq: 2, wantErr: "waits for report 1", wantLane: 0},
			{seq: 1, wantLane: 1, wantSent: true},
			{seq: 2, wantLane: 2, wantSent: true},
		}, 2},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rh := newRetailheroStub(t)
			p, lanes, clock := reportProducer()
			for i, s := range tc.steps {
				clock.advance(s.advance)
				rh.failNext(s.faults...)
				before := len(rh.requestBodies())
				version := s.version
				if version == "" {
					version = fmt.Sprintf("v%d", s.seq)
				}
				err := deliverReportLine(t, p, rh, "S-1", tillLoadedLine(s.seq, version))
				switch {
				case s.wantErr == "" && err != nil:
					t.Fatalf("step %d (seq %d): err = %v", i+1, s.seq, err)
				case s.wantErr != "" && (err == nil || !strings.Contains(err.Error(), s.wantErr)):
					t.Fatalf("step %d (seq %d): err = %v, want %q", i+1, s.seq, err, s.wantErr)
				}
				if got := lanes.get(testLane).Seq; got != s.wantLane {
					t.Fatalf("step %d (seq %d): lane at %d, want %d", i+1, s.seq, got, s.wantLane)
				}
				if sent := len(rh.requestBodies()) > before; sent != s.wantSent {
					t.Fatalf("step %d (seq %d): sent = %v, want %v", i+1, s.seq, sent, s.wantSent)
				}
			}
			if got := len(rh.recorded()); got != tc.wantRecords {
				t.Errorf("Retailhero holds %d reports, want %d: %v", got, tc.wantRecords, rh.arrivalLog())
			}
		})
	}
}

// Each node has its own lane, and a node moved to another store starts a new
// one rather than holding that store's first report behind the old seq.
func TestReportLane_PerNodeAndStore(t *testing.T) {
	rh := newRetailheroStub(t)
	p, lanes, _ := reportProducer()
	for seq := uint64(10); seq <= 11; seq++ {
		if err := deliverReportLine(t, p, rh, "S-1", tillLoadedLine(seq, "v")); err != nil {
			t.Fatal(err)
		}
	}
	if err := deliverReportLine(t, p, rh, "S-2", tillLoadedLine(1, "v")); err != nil {
		t.Fatalf("a new store waited for the old lane: %v", err)
	}
	if got := lanes.get(testLane); got.StoreID != "S-2" || got.Seq != 1 {
		t.Errorf("lane = %+v", got)
	}
	other := testLane
	other.nodeID = "n2"
	if got := lanes.get(other); got.StoreID != "" {
		t.Errorf("another node's lane was touched: %+v", got)
	}
	rec := rh.recorded()
	if len(rec) != 3 || rec["S-2/1"] == "" || rec["S-1/11"] == "" {
		t.Errorf("records = %v", rec)
	}
}

// A message that reaches a catalogue node and a report node on one connection
// is a catalogue delivery: the import runs, Retailhero hears nothing, and the
// result is the import's alone.
func TestReportNeverDecidesTheCatalogueDelivery(t *testing.T) {
	bf := newBifrostStub(t)
	rh := newRetailheroStub(t)
	rh.failNext(503, 503, 503)
	p, _, _ := reportProducer()
	env := envelope.New()
	env.Payload = []byte(items(2))
	if err := deliver(t, p, env, "[]", nodeJSON(bf.URL(), `"mode":"delta"`), reportNodeJSON(rh.URL(), "S-1")); err != nil {
		t.Fatalf("catalogue delivery failed: %v", err)
	}
	if len(bf.liveSnapshot()) != 2 {
		t.Errorf("catalogue holds %d items", len(bf.liveSnapshot()))
	}
	if n := len(rh.requestBodies()); n != 0 {
		t.Errorf("Retailhero got %d calls", n)
	}
}

// A report node whose secret can't be read holds only reports: the
// connection's catalogue messages still import, and a report is retried
// (then the DLQ), not acked.
func TestReportNodeSecretNeverHoldsTheCatalogue(t *testing.T) {
	bf := newBifrostStub(t)
	rh := newRetailheroStub(t)
	const reportSecret = "00000000-0000-0000-0000-0000000000bb"
	reportNode := strings.Replace(reportNodeJSON(rh.URL(), "S-1"), harness.TestSecretID, reportSecret, 1)
	nodes := `[{"id":"n1","type":"producer","config":` + nodeJSON(bf.URL(), `"mode":"delta"`) + `},` +
		`{"id":"n2","type":"producer","config":` + reportNode + `}]`
	edges := `[{"source":"src","target":"n1"},{"source":"conv","target":"n2"}]`

	run := func(t *testing.T, payload, lastBy string) error {
		t.Helper()
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		ct := secretCiphertext(t)
		mock.ExpectQuery("SELECT nodes, edges FROM connections").WithArgs("conn-1", "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte(nodes), []byte(edges)))
		mock.ExpectQuery(`FROM secrets`).WithArgs(harness.TestSecretID, "tenant-1").
			WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow(ct))
		mock.ExpectQuery(`FROM secrets`).WithArgs(reportSecret, "tenant-1").
			WillReturnError(errors.New("secret store unreachable"))
		p, _, _ := reportProducer()
		p.db = db
		env := envelope.New()
		env.TenantID, env.IntegrationID, env.ID = "tenant-1", "conn-1", "env-1"
		env.Payload = []byte(payload)
		env.Metadata = map[string]any{"_last_processed_by": lastBy}
		return p.Deliver(context.Background(), env)
	}

	if err := run(t, items(2), "src"); err != nil {
		t.Fatalf("catalogue delivery held by the report node's secret: %v", err)
	}
	if len(bf.liveSnapshot()) != 2 {
		t.Errorf("catalogue holds %d items, want 2", len(bf.liveSnapshot()))
	}
	err := run(t, tillLoadedLine(1, "v1"), "conv")
	if err == nil || sdk.IsPermanent(err) || !strings.Contains(err.Error(), "resolve token_secret_id") {
		t.Errorf("report with an unreadable secret: err = %v, want a retriable error naming the secret read", err)
	}
	if n := len(rh.requestBodies()); n != 0 {
		t.Errorf("Retailhero got %d calls", n)
	}
}

// Bifrost's reason is its "error" member, or the whole body: the other
// members Retailhero uses are not read for Bifrost.
func TestCleanReason(t *testing.T) {
	tests := []struct {
		body string
		keys []string
		want string
	}{
		{`{"error":"shrink guard"}`, []string{"error"}, "shrink guard"},
		{`{"code":"x"}`, []string{"error"}, `{"code":"x"}`},
		{`{"code":"report-conflict","nextAction":"review-input"}`, []string{"error", "code", "message"}, "report-conflict"},
		{`{"error":"  ","message":"later"}`, []string{"error", "code", "message"}, "later"},
		{`{"error":7}`, []string{"error"}, `{"error":7}`},
		{"bad\ntoken " + stubToken, []string{"error"}, "bad token [redacted]"},
		{"", []string{"error"}, "no reason given"},
	}
	for _, tc := range tests {
		if got := cleanReason([]byte(tc.body), stubToken, tc.keys...); got != tc.want {
			t.Errorf("cleanReason(%q, %v) = %q, want %q", tc.body, tc.keys, got, tc.want)
		}
	}
}

// Retailhero's refusals are D48 error.response bodies: the code, the JSON
// pointers of a 400 and the correlation id make the reason. Anything else
// falls back to cleanReason.
func TestRetailheroReason(t *testing.T) {
	long := strings.Repeat("/report/refused/1/error, ", 30)
	tests := []struct {
		name, body, want string
	}{
		{"409", d48Error(409, "intent-conflict", "recover-original"), "intent-conflict; correlation id corr-409"},
		{"400 with pointers", d48Error(400, "request-invalid", "review-input", "/report/kind", "/report/refused/3/error"),
			"request-invalid at /report/kind, /report/refused/3/error; correlation id corr-400"},
		{"403", d48Error(403, "action-not-granted", "authenticate"), "action-not-granted; correlation id corr-403"},
		{"no correlation id", `{"issue":{"code":"body-too-large"}}`, "body-too-large"},
		{"not D48", `{"code":"fault-503"}`, "fault-503"},
		{"issue without a code", `{"issue":{"fieldPaths":["/x"]},"message":"m"}`, "m"},
		{"plain text", "gateway timeout\n", "gateway timeout"},
		{"token echoed", `{"issue":{"code":"x ` + stubToken + `"}}`, "x [redacted]"},
		{"control characters", "{\"issue\":{\"code\":\"a\\u0000b\\nc\"}}", "a b c"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := retailheroReason([]byte(tc.body), stubToken); got != tc.want {
				t.Errorf("retailheroReason(%s) = %q, want %q", tc.body, got, tc.want)
			}
		})
	}
	got := retailheroReason([]byte(`{"issue":{"code":"request-invalid","fieldPaths":["`+strings.TrimSuffix(strings.ReplaceAll(long, ", ", `","`), `","`)+`"]}}`), stubToken)
	if n := len([]rune(got)); n > maxReasonRunes+1 || !strings.HasSuffix(got, "…") {
		t.Errorf("long reason is %d runes, want capped at %d: %q", n, maxReasonRunes, got)
	}
}

// --- Through the SDK runner, on embedded JetStream ---------------------------

// runReports starts the producer under the real runner with one report node
// pointing at rh. The lane is in memory; the Postgres lane has its own test.
// backoff replaces the redelivery schedule (fastBackoff when not given).
func runReports(t *testing.T, rh *retailheroStub, store string, backoff ...time.Duration) (*harness.ProducerHarness, chan string, *memLanes) {
	t.Helper()
	return runReportNodes(t, `[{"id":"r1","type":"producer","config":`+reportNodeJSON(rh.URL(), store)+`}]`, backoff...)
}

// runReportNodes is runReports for a connection holding these nodes.
func runReportNodes(t *testing.T, nodes string, backoff ...time.Duration) (*harness.ProducerHarness, chan string, *memLanes) {
	t.Helper()
	const connID = "report-conn"
	t.Setenv("ALLOW_PRIVATE_UPSTREAMS", "true")
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mock.MatchExpectationsInOrder(false)
	ct := secretCiphertext(t)
	for i := 0; i < 200; i++ { // ServesConnection and Deliver read on every attempt
		mock.ExpectQuery("FROM connections WHERE id").
			WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).AddRow([]byte(nodes), []byte(`[]`)))
		mock.ExpectQuery(`FROM secrets`).WithArgs(harness.TestSecretID, "tenant-x").
			WillReturnRows(sqlmock.NewRows([]string{"ciphertext"}).AddRow(ct))
	}
	p := testProducer()
	p.logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	lanes := &memLanes{}
	p.lanes = lanes
	if len(backoff) == 0 {
		backoff = fastBackoff
	}
	h := harness.NewProducerHarness(t, p, harness.Options{
		Name: "bifrost-catalogue-producer", DB: db, Tenant: "tenant-x", Connection: connID, Backoff: backoff,
	})
	return h, dlqLastError(t, h.NATS()), lanes
}

func TestRunner_ReportsReachRetailheroInOrder(t *testing.T) {
	rh := newRetailheroStub(t)
	h, _, _ := runReports(t, rh, "D1-store-5")
	src := &reportSourceStub{lines: []string{committedLine(1, 41), tillLoadedLine(2, "v1"), committedLine(3, 42)}}
	src.publish(t, h)
	harness.Eventually(t, 10*time.Second, "three reports recorded", func() bool { return len(rh.recorded()) == 3 })
	h.ExpectNoDLQ(t, 300*time.Millisecond)

	want := []string{"D1-store-5/1 201", "D1-store-5/2 201", "D1-store-5/3 201"}
	if got := rh.arrivalLog(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("arrivals = %v, want %v", got, want)
	}
	for i, body := range rh.requestBodies() {
		wantBody := string(reportBody("D1-store-5", []byte(src.lines[i])))
		if body != wantBody {
			t.Errorf("call %d body = %s\nwant %s", i+1, body, wantBody)
		}
	}
}

// A redelivered report (the source sends it again, or Retailhero's answer is
// lost) makes no second record: it is the same body, answered as a repeat.
func TestRunner_RedeliveryDoesNotDuplicate(t *testing.T) {
	rh := newRetailheroStub(t)
	rh.loseNextAnswer()
	h, _, lanes := runReports(t, rh, "S-1")
	src := &reportSourceStub{lines: []string{committedLine(1, 7), committedLine(1, 7), tillLoadedLine(2, "v1")}}
	src.publish(t, h)
	harness.Eventually(t, 10*time.Second, "both reports recorded", func() bool {
		return len(rh.recorded()) == 2 && lanes.get(laneKey{"tenant-x", "report-conn", "r1"}).Seq == 2
	})
	h.ExpectNoDLQ(t, 300*time.Millisecond)
	log := rh.arrivalLog()
	if strings.Count(strings.Join(log, ","), "S-1/1 201") != 1 {
		t.Errorf("report 1 recorded more than once: %v", log)
	}
	if !strings.Contains(strings.Join(log, ","), "S-1/1 200") {
		t.Errorf("no repeat of report 1 reached Retailhero: %v", log)
	}
}

// Retailhero down: the report is retried on the platform's schedule, then
// dead-lettered with a text that names it and carries no address or token.
func TestRunner_RetailheroOutageEndsInTheDLQ(t *testing.T) {
	rh := newRetailheroStub(t)
	rh.failNext(503, 503, 503, 503, 503)
	h, lastErr, _ := runReports(t, rh, "S-1")
	(&reportSourceStub{lines: []string{tillLoadedLine(1, "v1")}}).publish(t, h)
	got := h.ExpectDLQ(t, 15*time.Second)
	if strings.TrimSpace(string(got.Payload)) != tillLoadedLine(1, "v1") {
		t.Errorf("DLQ payload = %q, want the report line", got.Payload)
	}
	select {
	case e := <-lastErr:
		if !strings.Contains(e, "report 1 of store S-1") || !strings.Contains(e, "503") {
			t.Errorf("X-Vrsky-Last-Error = %q", e)
		}
		hasNoSecretOrAddress(t, e, rh.URL())
	case <-time.After(2 * time.Second):
		t.Error("no X-Vrsky-Last-Error")
	}
	if n := strings.Count(strings.Join(rh.arrivalLog(), ","), "fault 503"); n != 5 {
		t.Errorf("Retailhero got %d attempts, want 5: %v", n, rh.arrivalLog())
	}
	// Replayed from the DLQ once Retailhero is back, it is recorded. A replay
	// is a new message (RetryDLQ publishes it again), so it gets a new id.
	got.ID = "replay-1"
	h.Publish(t, got)
	harness.Eventually(t, 10*time.Second, "replay recorded", func() bool { return len(rh.recorded()) == 1 })
}

// A 409 is final for Retailhero and not dropped here: it goes to the DLQ on
// its first attempt (#968) with Retailhero's code, and the lane goes on to the
// next report.
func TestRunner_ConflictIsDeadLetteredAndVisible(t *testing.T) {
	rh := newRetailheroStub(t)
	h, lastErr, _ := runReports(t, rh, "S-1")
	(&reportSourceStub{lines: []string{tillLoadedLine(1, "v1"), tillLoadedLine(1, "v-other"), tillLoadedLine(2, "v2")}}).publish(t, h)
	h.ExpectDLQOnAttempt(t, 15*time.Second, 1)
	select {
	case e := <-lastErr:
		if !strings.Contains(e, "409") || !strings.Contains(e, "intent-conflict") || !strings.Contains(e, "report 1 of store S-1") {
			t.Errorf("X-Vrsky-Last-Error = %q", e)
		}
	case <-time.After(2 * time.Second):
		t.Error("no X-Vrsky-Last-Error")
	}
	harness.Eventually(t, 10*time.Second, "report 2 recorded", func() bool { return rh.recorded()["S-1/2"] != "" })
	if got := rh.recorded()["S-1/1"]; got != tillLoadedLine(1, "v1") {
		t.Errorf("record 1 = %s, want the first one", got)
	}
}

// Held reports beyond the subscriber's delayed-NAK slots are dead-lettered at
// once (#904 review). A held report is a retriable error, so it waits out the
// backoff only while it has a delayed slot: 4 per connection by default
// (messaging.SubscriberOpts.MaxDelayedPerConnection, 8 per pod). The failing
// head takes one and three held reports the rest; every report after them is
// NAK'd without a delay and spends its 5 attempts in milliseconds. The reader
// (#905) keeps one report in flight per lane so this queue never forms; until
// then the docs say to replay the DLQ oldest first.
//
// This pins the numbers: if the delayed-NAK budget changes, the split below
// changes and this test fails, so the docs and the reader are revisited.
func TestRunner_HeldReportsOverTheDelayedSlotsAreDeadLetteredAtOnce(t *testing.T) {
	rh := newRetailheroStub(t)
	rh.failNext(503, 503) // Retailhero recovers on report 1's third attempt
	// A 1 s step: a report with a delayed slot cannot use its 5 attempts in
	// under 4 s, so anything dead-lettered before report 1 is recorded went
	// without waiting.
	step := time.Second
	h, _, lanes := runReports(t, rh, "S-1", step, step, step, step)
	var lines []string
	for seq := uint64(1); seq <= 12; seq++ {
		lines = append(lines, tillLoadedLine(seq, fmt.Sprintf("v%d", seq)))
	}
	(&reportSourceStub{lines: lines}).publish(t, h)

	const slotsPerConnection = 4 // the head plus three held reports
	dead := map[uint64]bool{}
	for range len(lines) - slotsPerConnection {
		env := h.ExpectDLQ(t, 3*time.Second)
		_, seq, err := parseReport(env.Payload)
		if err != nil {
			t.Fatalf("DLQ payload is not a report: %v", err)
		}
		dead[seq] = true
	}
	// All of them went while Retailhero had seen only report 1's first try.
	if got := rh.arrivalLog(); len(got) != 1 || got[0] != "fault 503" {
		t.Errorf("Retailhero calls before the held reports were dead-lettered = %v, want only report 1's first 503", got)
	}
	for seq := uint64(slotsPerConnection + 1); seq <= 12; seq++ {
		if !dead[seq] {
			t.Errorf("report %d not dead-lettered; dead-lettered: %v", seq, dead)
		}
	}

	harness.Eventually(t, 15*time.Second, "reports 1-4 recorded", func() bool {
		return len(rh.recorded()) == slotsPerConnection && lanes.get(laneKey{"tenant-x", "report-conn", "r1"}).Seq == slotsPerConnection
	})
	h.ExpectNoDLQ(t, 500*time.Millisecond)
	for seq := 1; seq <= slotsPerConnection; seq++ {
		if rh.recorded()[fmt.Sprintf("S-1/%d", seq)] == "" {
			t.Errorf("report %d not recorded: %v", seq, rh.arrivalLog())
		}
	}
	// Replayed oldest first, the dead-lettered ones are recorded in order.
	for seq := uint64(slotsPerConnection + 1); seq <= 12; seq++ {
		env := envelope.New()
		env.ID = fmt.Sprintf("replay-%d", seq)
		env.Payload = []byte(lines[seq-1])
		h.Publish(t, env)
	}
	harness.Eventually(t, 15*time.Second, "all 12 recorded", func() bool { return len(rh.recorded()) == 12 })
	h.ExpectNoDLQ(t, 300*time.Millisecond)
	var order, want []string
	for _, a := range rh.arrivalLog() {
		if strings.HasSuffix(a, " 201") {
			order = append(order, a)
		}
	}
	for seq := 1; seq <= 12; seq++ {
		want = append(want, fmt.Sprintf("S-1/%d 201", seq))
	}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Errorf("records arrived as %v, want %v", order, want)
	}
}

// --- Retailhero's final answers (#968) ---------------------------------------

// slowBackoff is a redelivery schedule under which a retried message needs
// over 4 s to reach the DLQ, so a DLQ copy within 2 s on attempt 1 can only
// be a DeadLetter.
var slowBackoff = []time.Duration{time.Second, time.Second, time.Second, time.Second}

// conflictsCounted is the 409 counter's value now.
func conflictsCounted() float64 {
	return testutil.ToFloat64(reportConflicts.WithLabelValues(workerName))
}

// Through the runner, per Retailhero answer: where the message ends, on which
// attempt, how often Retailhero was called, and where the lane stands. The
// fake Retailhero answers in the contract's own shape (d48Error).
func TestRunner_Answers(t *testing.T) {
	type fault struct {
		status int
		body   string
	}
	d48 := func(status int, code, next string, paths ...string) fault {
		return fault{status, d48Error(status, code, next, paths...)}
	}
	times := func(n int, f fault) []fault {
		out := make([]fault, n)
		for i := range out {
			out[i] = f
		}
		return out
	}
	tests := []struct {
		name       string
		faults     []fault
		backoff    []time.Duration
		dlqAttempt int      // 0: acked, never dead-lettered
		wantErr    []string // in X-Vrsky-Last-Error
		wantCalls  int
		recorded   bool // Retailhero holds the report
		wantLane   uint64
		conflicts  float64 // added to vrsky_retailhero_report_conflicts_total
	}{
		{name: "201 recorded", wantCalls: 1, recorded: true, wantLane: 1},
		{name: "200 repeat", faults: []fault{{200, `{"repeated":true}`}}, wantCalls: 1, wantLane: 1},
		{name: "409 intent-conflict", faults: []fault{d48(409, "intent-conflict", "recover-original")}, backoff: slowBackoff,
			dlqAttempt: 1, wantCalls: 1, wantLane: 1, conflicts: 1,
			wantErr: []string{"report 1 of store S-1", "409", "intent-conflict", "corr-409", "report log was lost or replaced"}},
		{name: "400 request-invalid", faults: []fault{d48(400, "request-invalid", "review-input", "/report/kind")}, backoff: slowBackoff,
			dlqAttempt: 1, wantCalls: 1, wantLane: 1,
			wantErr: []string{"report 1 of store S-1", "400", "request-invalid at /report/kind", "corr-400"}},
		{name: "400 body-too-large", faults: []fault{d48(400, "body-too-large", "review-input")}, backoff: slowBackoff,
			dlqAttempt: 1, wantCalls: 1, wantLane: 1, wantErr: []string{"report 1 of store S-1", "body-too-large"}},
		{name: "403 action-not-granted", faults: []fault{d48(403, "action-not-granted", "authenticate")}, backoff: slowBackoff,
			dlqAttempt: 1, wantCalls: 1, wantLane: 1,
			wantErr: []string{"report 1 of store S-1", "403", "action-not-granted", "pos-publication.report", "serves store S-1"}},
		{name: "401 throughout, as before", faults: times(5, d48(401, "authentication-required", "authenticate")),
			dlqAttempt: 5, wantCalls: 5, wantLane: 0, wantErr: []string{"report 1 of store S-1", "401", "check the node's token"}},
		{name: "503 then recorded", faults: []fault{d48(503, "owner-unavailable", "wait")}, wantCalls: 2, recorded: true, wantLane: 1},
		{name: "500 then recorded", faults: []fault{{500, `{"code":"boom"}`}}, wantCalls: 2, recorded: true, wantLane: 1},
		{name: "502 then recorded", faults: []fault{{502, "bad gateway"}}, wantCalls: 2, recorded: true, wantLane: 1},
		{name: "429 then recorded", faults: []fault{{429, `{"code":"slow-down"}`}}, wantCalls: 2, recorded: true, wantLane: 1},
		{name: "408 then recorded", faults: []fault{{408, ""}}, wantCalls: 2, recorded: true, wantLane: 1},
		{name: "503 throughout", faults: times(5, d48(503, "admission-limited", "wait")),
			dlqAttempt: 5, wantCalls: 5, wantLane: 0, wantErr: []string{"report 1 of store S-1", "503", "admission-limited"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rh := newRetailheroStub(t)
			for _, f := range tc.faults {
				rh.failNextWith(f.status, f.body)
			}
			before := conflictsCounted()
			h, lastErr, lanes := runReports(t, rh, "S-1", tc.backoff...)
			line := tillLoadedLine(1, "v1")
			(&reportSourceStub{lines: []string{line}}).publish(t, h)
			lane := laneKey{"tenant-x", "report-conn", "r1"}

			if tc.dlqAttempt == 0 {
				harness.Eventually(t, 10*time.Second, "report acked", func() bool {
					return len(rh.requestBodies()) == tc.wantCalls && lanes.get(lane).Seq == tc.wantLane
				})
				h.ExpectNoDLQ(t, 300*time.Millisecond)
			} else {
				wait := 10 * time.Second
				if tc.dlqAttempt == 1 {
					wait = 2 * time.Second // well under the 4 s a retried message needs
				}
				got := h.ExpectDLQOnAttempt(t, wait, tc.dlqAttempt)
				if strings.TrimSpace(string(got.Payload)) != line {
					t.Errorf("DLQ payload = %q, want the report line", got.Payload)
				}
				select {
				case e := <-lastErr:
					for _, w := range tc.wantErr {
						if !strings.Contains(e, w) {
							t.Errorf("X-Vrsky-Last-Error = %q, want %q in it", e, w)
						}
					}
					hasNoSecretOrAddress(t, e, rh.URL())
				case <-time.After(2 * time.Second):
					t.Error("no X-Vrsky-Last-Error")
				}
			}
			if n := len(rh.requestBodies()); n != tc.wantCalls {
				t.Errorf("Retailhero got %d calls, want %d: %v", n, tc.wantCalls, rh.arrivalLog())
			}
			if got := rh.recorded()["S-1/1"] != ""; got != tc.recorded {
				t.Errorf("recorded = %v, want %v: %v", got, tc.recorded, rh.arrivalLog())
			}
			if got := lanes.get(lane).Seq; got != tc.wantLane {
				t.Errorf("lane at %d, want %d", got, tc.wantLane)
			}
			if got := conflictsCounted() - before; got != tc.conflicts {
				t.Errorf("conflicts counted %v, want %v", got, tc.conflicts)
			}
		})
	}
}

// A report Retailhero refuses for good doesn't stop the store's next one: it
// goes to the DLQ on its first attempt and the next seq is sent at once,
// without the 2-minute gap wait a held lane would take.
func TestRunner_RefusedReportDoesNotStopTheNext(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   string
	}{
		{"409", 409, "intent-conflict"},
		{"400", 400, "request-invalid"},
		{"403", 403, "action-not-granted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rh := newRetailheroStub(t)
			h, lastErr, lanes := runReports(t, rh, "S-1", slowBackoff...)
			lane := laneKey{"tenant-x", "report-conn", "r1"}
			(&reportSourceStub{lines: []string{tillLoadedLine(1, "v1")}}).publish(t, h)
			harness.Eventually(t, 5*time.Second, "report 1 recorded", func() bool { return lanes.get(lane).Seq == 1 })

			rh.failNextWith(tc.status, d48Error(tc.status, tc.code, "review-input"))
			for i, l := range []string{tillLoadedLine(2, "v2"), committedLine(3, 43)} {
				env := envelope.New()
				env.ID = fmt.Sprintf("line-%d", i+2) // the publish above used report-1
				env.Payload = []byte(l + "\n")
				h.Publish(t, env)
			}
			got := h.ExpectDLQOnAttempt(t, 2*time.Second, 1)
			if _, seq, err := parseReport(got.Payload); err != nil || seq != 2 {
				t.Fatalf("dead-lettered seq %d (%v), want 2", seq, err)
			}
			if e := <-lastErr; !strings.Contains(e, "report 2 of store S-1") || !strings.Contains(e, tc.code) {
				t.Errorf("X-Vrsky-Last-Error = %q", e)
			}
			harness.Eventually(t, 2*time.Second, "report 3 recorded", func() bool { return rh.recorded()["S-1/3"] != "" })
			h.ExpectNoDLQ(t, 300*time.Millisecond)
			if got := lanes.get(lane); got.Seq != 3 || got.BlockedSince != 0 {
				t.Errorf("lane = %+v, want at 3, not waiting", got)
			}
			want := []string{"S-1/1 201", fmt.Sprintf("fault %d", tc.status), "S-1/3 201"}
			if got := rh.arrivalLog(); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Errorf("arrivals = %v, want %v", got, want)
			}

			// Replayed from the DLQ once the cause is fixed, report 2 is sent
			// again (the lane has passed it) and recorded.
			got.ID = "replay-2"
			h.Publish(t, got)
			harness.Eventually(t, 5*time.Second, "report 2 recorded", func() bool { return rh.recorded()["S-1/2"] != "" })
			h.ExpectNoDLQ(t, 300*time.Millisecond)
		})
	}
}

// Two report nodes on one message: one refuses it for good (409), the other
// is only retried (503). The join asks for the DLQ now only if every branch
// does, so the message is retried for the second node; the refusing node
// sends its report again as a repeat (its lane has passed it) and refuses
// again. Once the second node has it, the message goes to the DLQ with the
// 409 alone. If the second node never gets it, the message goes there on the
// last attempt with both reasons. Either way the second node records it
// once, and the 409 is never lost.
func TestRunner_DeadLetterNextToARetriedNode(t *testing.T) {
	step := 300 * time.Millisecond
	for _, tc := range []struct {
		name       string
		bFaults    int // 503s from node B's Retailhero before it records
		dlqAttempt int
		bRecorded  bool
		wantErr    []string
		notErr     []string
	}{
		{name: "the other node recovers", bFaults: 1, dlqAttempt: 2, bRecorded: true,
			wantErr: []string{"node r1", "report 1 of store S-A", "409"}, notErr: []string{"503", "node r2"}},
		{name: "the other node never recovers", bFaults: 5, dlqAttempt: 5,
			wantErr: []string{"node r1", "409", "node r2", "report 1 of store S-B", "503"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rhA, rhB := newRetailheroStub(t), newRetailheroStub(t)
			for range 5 {
				rhA.failNextWith(409, d48Error(409, "intent-conflict", "recover-original"))
			}
			for range tc.bFaults {
				rhB.failNextWith(503, d48Error(503, "owner-unavailable", "wait"))
			}
			nodes := `[{"id":"r1","type":"producer","config":` + reportNodeJSON(rhA.URL(), "S-A") + `},` +
				`{"id":"r2","type":"producer","config":` + reportNodeJSON(rhB.URL(), "S-B") + `}]`
			h, lastErr, lanes := runReportNodes(t, nodes, step, step, step, step)
			(&reportSourceStub{lines: []string{tillLoadedLine(1, "v1")}}).publish(t, h)

			h.ExpectDLQOnAttempt(t, 10*time.Second, tc.dlqAttempt)
			select {
			case e := <-lastErr:
				for _, w := range tc.wantErr {
					if !strings.Contains(e, w) {
						t.Errorf("X-Vrsky-Last-Error = %q, want %q in it", e, w)
					}
				}
				for _, w := range tc.notErr {
					if strings.Contains(e, w) {
						t.Errorf("X-Vrsky-Last-Error = %q, want no %q in it", e, w)
					}
				}
			case <-time.After(2 * time.Second):
				t.Error("no X-Vrsky-Last-Error")
			}
			h.ExpectNoDLQ(t, 2*step)

			if n := len(rhA.requestBodies()); n != tc.dlqAttempt {
				t.Errorf("node A's Retailhero got %d calls, want one per attempt (%d): %v", n, tc.dlqAttempt, rhA.arrivalLog())
			}
			if len(rhA.recorded()) != 0 {
				t.Errorf("node A's Retailhero recorded %v", rhA.recorded())
			}
			if got := lanes.get(laneKey{"tenant-x", "report-conn", "r1"}).Seq; got != 1 {
				t.Errorf("node A's lane at %d, want 1 (moved on past the 409)", got)
			}
			log := strings.Join(rhB.arrivalLog(), ",")
			if n := strings.Count(log, "S-B/1 201"); (n == 1) != tc.bRecorded || n > 1 {
				t.Errorf("node B recorded the report %d times: %v", n, log)
			}
		})
	}
}
