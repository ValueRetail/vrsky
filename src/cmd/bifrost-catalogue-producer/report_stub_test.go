package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/sdk/harness"
)

// retailheroStub stands in for Retailhero's report intake as agreed for #898
// (ValueRetail/Retailhero#3946): POST {"storeId", "report"} with the tenant
// workload bearer. It records a report per (store, seq): the first one is
// 201, the same content again is 200 (a repeat), other content under the same
// seq is 409. A body it can't read is 400.
type retailheroStub struct {
	t   *testing.T
	srv *httptest.Server

	mu       sync.Mutex
	records  map[string]string // "<store>/<seq>" -> report as received
	arrivals []string          // "<store>/<seq> <status>", in arrival order
	bodies   []string          // raw request bodies, in arrival order
	auth     []string          // Authorization headers
	faults   []int             // status to answer instead, one per call, in order
	drop     []bool            // after recording, close the connection without an answer
}

func newRetailheroStub(t *testing.T) *retailheroStub {
	s := &retailheroStub{t: t, records: map[string]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *retailheroStub) URL() string { return s.srv.URL + "/api/v1/pos-publication/catalogue-reports" }

// failNext makes the next calls answer these statuses without recording.
func (s *retailheroStub) failNext(statuses ...int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.faults = append(s.faults, statuses...)
}

// loseNextAnswer records the next report and then drops the connection, as a
// Retailhero whose answer is lost on the way back.
func (s *retailheroStub) loseNextAnswer() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drop = append(s.drop, true)
}

func (s *retailheroStub) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.bodies = append(s.bodies, string(body))
	s.auth = append(s.auth, r.Header.Get("Authorization"))
	if r.Method != http.MethodPost || r.URL.Path != "/api/v1/pos-publication/catalogue-reports" {
		s.mu.Unlock()
		http.Error(w, `{"code":"not-found"}`, http.StatusNotFound)
		return
	}
	if len(s.faults) > 0 {
		st := s.faults[0]
		s.faults = s.faults[1:]
		s.arrivals = append(s.arrivals, fmt.Sprintf("fault %d", st))
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(st)
		_, _ = fmt.Fprintf(w, `{"code":"fault-%d"}`, st)
		return
	}
	var in struct {
		StoreID string          `json:"storeId"`
		Report  json.RawMessage `json:"report"`
	}
	var seq struct {
		Seq *uint64 `json:"seq"`
	}
	if json.Unmarshal(body, &in) != nil || in.StoreID == "" || json.Unmarshal(in.Report, &seq) != nil || seq.Seq == nil {
		s.mu.Unlock()
		http.Error(w, `{"code":"invalid-shape"}`, http.StatusBadRequest)
		return
	}
	key := fmt.Sprintf("%s/%d", in.StoreID, *seq.Seq)
	status := http.StatusCreated
	if prev, ok := s.records[key]; ok {
		status = http.StatusOK
		if prev != string(in.Report) {
			status = http.StatusConflict
		}
	} else {
		s.records[key] = string(in.Report)
	}
	s.arrivals = append(s.arrivals, fmt.Sprintf("%s %d", key, status))
	drop := len(s.drop) > 0
	if drop {
		s.drop = s.drop[1:]
	}
	s.mu.Unlock()
	if drop {
		hj, ok := w.(http.Hijacker)
		if !ok {
			s.t.Error("stub cannot hijack")
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status == http.StatusConflict {
		_, _ = io.WriteString(w, `{"code":"report-conflict","nextAction":"review-input"}`)
		return
	}
	_, _ = io.WriteString(w, `{"recorded":true}`)
}

func (s *retailheroStub) recorded() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]string, len(s.records))
	for k, v := range s.records {
		out[k] = v
	}
	return out
}

func (s *retailheroStub) arrivalLog() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.arrivals...)
}

func (s *retailheroStub) requestBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

func (s *retailheroStub) authHeaders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.auth...)
}

// reportSourceStub stands in for the Bifrost reader, which Bifrost#1238 has
// not settled yet (a poll of catalogue-api or a push like Basket's). Whichever
// it becomes, it ends in what this stub does: each line of reports.jsonl
// published into the pipeline as one message, in seq order.
type reportSourceStub struct {
	lines []string
}

// Two example lines in the shape Bifrost#1238 announced. The fields beyond
// seq are Bifrost's; VRsky reads none of them.
func committedLine(seq, sequence uint64) string {
	return fmt.Sprintf(`{"seq": %d, "kind": "import-committed", "at": "2026-12-02T14:%02d:00Z", "import_id": "imp_%d", "sequence": %d, "version": "v%d", "applied": 3, "rejected": 1, "refused": [{"article_no": "A-9", "reason": "vat_code « X » unknown"}]}`,
		seq, seq%60, seq, sequence, seq)
}

func tillLoadedLine(seq uint64, version string) string {
	return fmt.Sprintf(`{"seq":%d,"kind":"till-loaded","at":"2026-12-02T15:00:00Z","version":%q,"till_instance_id":"T07","register":"1","store_id":"D1-store-5"}`, seq, version)
}

// publish sends every line, in order, as the reader would.
func (s *reportSourceStub) publish(t *testing.T, h *harness.ProducerHarness) {
	t.Helper()
	for i, l := range s.lines {
		env := envelope.New()
		env.ID = fmt.Sprintf("report-%d", i+1)
		env.Payload = []byte(l + "\n") // a .jsonl line ends in a newline
		h.Publish(t, env)
	}
}

// reportNodeJSON is a report node's config pointing at url.
func reportNodeJSON(url, storeID string) string {
	return fmt.Sprintf(`{"type":"retailhero_catalogue_report","retailhero_catalogue_report":{"url":%q,"token_secret_id":%q,"store_id":%q}}`,
		url, harness.TestSecretID, storeID)
}

func hasNoSecretOrAddress(t *testing.T, text, url string) {
	t.Helper()
	if strings.Contains(text, stubToken) || strings.Contains(text, url) || strings.Contains(text, "127.0.0.1") {
		t.Errorf("text carries the token or an address: %q", text)
	}
}
