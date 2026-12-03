package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/ValueRetail/vrsky/pkg/connectorurl"
	"github.com/ValueRetail/vrsky/pkg/envelope"
	"github.com/ValueRetail/vrsky/pkg/safeurl"
	"github.com/ValueRetail/vrsky/pkg/sdk"
)

// The Retailhero catalogue report destination (#898). Bifrost writes a
// report per committed import and per till that loaded a catalogue version,
// one JSON line each with a seq that counts the lines of one catalogue-api
// (ValueRetail/Bifrost#1238). Each message here is one such line. It goes to
// Retailhero verbatim, one per call, in seq order:
//
//	POST <url>   {"storeId": "<store_id>", "report": <the line>}
//
// Retailhero records it beside the publication it belongs to
// (ValueRetail/Retailhero#3946) and keys it on (store, seq). See
// plans/issue-898-catalogue-reports.md.
const (
	reportNodeType = "retailhero_catalogue_report"

	// reportRequestTimeout bounds one call to Retailhero. The lane is held
	// for the duration of the call.
	reportRequestTimeout = 30 * time.Second
	// defaultGapWait is how long a report waits for the one before it before
	// it is sent anyway, counted from the head's first failure (or the
	// gap's first sighting), on the wall clock of the pod that set it.
	//
	// A held report waits by being retried, so it waits out the backoff only
	// while it has one of the subscriber's delayed-NAK slots (4 per
	// connection, 8 per pod by default). With a slot, its last attempt
	// comes about 2 min 36 s after its first, past the gap wait, so it is
	// sent then rather than dead-lettered for waiting; the price is that a
	// head still on its last retry step can be overtaken by its successor
	// (Retailhero records by (store, seq), so only the arrival order
	// differs). Without a slot it is NAK'd at once and spends its 5 attempts
	// in milliseconds: every report held beyond the slots goes to the DLQ
	// almost at once. The reader (#905) keeps one report per lane in flight
	// so that queue does not form; TestRunner_HeldReportsOverTheDelayed-
	// SlotsAreDeadLetteredAtOnce pins the behaviour.
	defaultGapWait = 2 * time.Minute
	// maxReportAnswerBytes caps what is read of Retailhero's answer.
	maxReportAnswerBytes = 64 << 10
)

// ReportConfig is the per-node configuration (config.retailhero_catalogue_report).
// The token is stored as token_secret_id and resolved at delivery time.
type ReportConfig struct {
	// URL is Retailhero's report intake,
	// https://<host>/api/v1/pos-publication/catalogue-reports.
	URL string `json:"url"`
	// Token is the tenant workload bearer credential Retailhero issued for
	// its POS intake (the one the sales template sends).
	Token string `json:"token"`
	// StoreID is the Retailhero store the Bifrost catalogue serves.
	StoreID string `json:"store_id"`
}

// reportNode is a report destination node with its place in the pipeline.
type reportNode struct {
	id         string
	cfg        *ReportConfig
	rt         route
	plainToken bool
	badBlock   error
}

// reportOutcome is what Retailhero's answer means for the lane.
type reportOutcome int

const (
	// reportDelivered: recorded, or a repeat of what Retailhero has.
	reportDelivered reportOutcome = iota
	// reportRefused: this report will never be taken (409, other 4xx).
	reportRefused
	// reportNotYet: worth trying again (5xx, network, 429, 401/403).
	reportNotYet
)

// validateReport checks a report node's settings.
func (p *catalogueProducer) validateReport(c *ReportConfig) error {
	if strings.TrimSpace(c.Token) == "" {
		return errors.New("no token")
	}
	if err := connectorurl.RetailheroCatalogueReport(c.URL, p.allowPrivate); err != nil {
		return err
	}
	store := strings.TrimSpace(c.StoreID)
	if store == "" {
		return errors.New("no store_id")
	}
	if strings.IndexFunc(store, unicode.IsControl) >= 0 || len(store) > 255 {
		return errors.New("store_id is not a store id (control characters, or longer than 255 bytes)")
	}
	return nil
}

// parseReport reads the payload as one Bifrost report line: a JSON object
// with a whole-number "seq" from 1. It returns the line with the whitespace
// around it trimmed (a line from a .jsonl file ends in a newline), otherwise
// untouched, and its seq.
func parseReport(payload []byte) ([]byte, uint64, error) {
	line := bytes.TrimSpace(payload)
	if len(line) == 0 || line[0] != '{' || !json.Valid(line) {
		return nil, 0, errors.New("payload is not a JSON object (one line of Bifrost's reports.jsonl)")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(line, &obj); err != nil {
		return nil, 0, errors.New("payload is not a JSON object (one line of Bifrost's reports.jsonl)")
	}
	raw := bytes.TrimSpace(obj["seq"])
	if len(raw) == 0 {
		return nil, 0, errors.New(`report has no "seq"`)
	}
	for _, b := range raw {
		if b < '0' || b > '9' {
			return nil, 0, errors.New(`report "seq" is not a whole number`)
		}
	}
	seq, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return nil, 0, errors.New(`report "seq" is too large`)
	}
	if seq < 1 {
		return nil, 0, errors.New(`report "seq" must be 1 or more`)
	}
	return line, seq, nil
}

// reportBody is what Retailhero takes: the store and the line as it came.
func reportBody(storeID string, line []byte) []byte {
	store, _ := json.Marshal(storeID) // a string always encodes
	var b bytes.Buffer
	b.Grow(len(line) + len(store) + 24)
	b.WriteString(`{"storeId":`)
	b.Write(store)
	b.WriteString(`,"report":`)
	b.Write(line)
	b.WriteByte('}')
	return b.Bytes()
}

// deliverReports sends the message to every eligible report node. A node
// that fails makes the message retried; the nodes that took it get it again,
// which Retailhero answers as a repeat.
func (p *catalogueProducer) deliverReports(ctx context.Context, env *envelope.Envelope, nodes []reportNode) error {
	var failed []error
	for _, n := range nodes {
		err := n.badBlock
		switch {
		case err != nil:
		case n.plainToken:
			err = errors.New("token is stored in plaintext on the node; store it as a secret (token_secret_id)")
		default:
			err = p.validateReport(n.cfg)
		}
		if err != nil {
			// Node config: retried and kept in the DLQ for a replay once fixed (#734).
			failed = append(failed, fmt.Errorf("retailhero report node %s of connection %s: %w", n.id, env.IntegrationID, err))
			continue
		}
		line, seq, perr := parseReport(env.Payload)
		if perr != nil {
			// Not a report Retailhero could take. Kept in the DLQ as evidence
			// rather than dropped: a report is not to be lost silently.
			p.logger.Error("Bifrost catalogue report cannot be read; it goes to the DLQ",
				"tenant_id", env.TenantID, "connection_id", env.IntegrationID, "envelope_id", env.ID, "node_id", n.id, "error", perr)
			failed = append(failed, fmt.Errorf("retailhero report node %s: %w", n.id, perr))
			continue
		}
		if err := p.deliverReport(ctx, env, n, line, seq); err != nil {
			failed = append(failed, fmt.Errorf("retailhero report node %s: %w", n.id, err))
		}
	}
	if len(failed) == 0 {
		return nil
	}
	// Every failure here is retried and then dead-lettered: Retailhero's
	// refusals too, so they stay visible in the DLQ instead of being dropped.
	// A 429's wait survives the wrapping (the SDK reads the whole tree).
	return sdk.Retriable(errors.Join(failed...))
}

// deliverReport runs one report through its node's lane (see
// plans/issue-898-catalogue-reports.md, "The lane"). L is the highest seq the
// lane is done with:
//
//   - a new lane starts at this report (L = seq-1);
//   - seq <= L: a redelivery or a replay, sent again (Retailhero answers a
//     repeat with 200); L stays;
//   - seq = L+1: sent; delivered or refused for good moves L to seq;
//   - seq > L+1: the report before it is not done. It is held (retried
//     without being sent) until the lane has waited gapWait, then sent.
func (p *catalogueProducer) deliverReport(ctx context.Context, env *envelope.Envelope, n reportNode, line []byte, seq uint64) error {
	store := strings.TrimSpace(n.cfg.StoreID)
	logger := p.logger.With("tenant_id", env.TenantID, "connection_id", env.IntegrationID, "envelope_id", env.ID,
		"node_id", n.id, "store_id", store, "seq", seq)
	key := laneKey{tenantID: env.TenantID, connectionID: env.IntegrationID, nodeID: n.id}
	body := reportBody(store, line)

	err := p.lanes.with(ctx, key, func(st laneState) (laneState, error) {
		if st.StoreID != store {
			// A new lane, or the node now serves another store.
			st = laneState{StoreID: store, Seq: seq - 1}
		}
		now := p.clock()
		gap := false
		switch {
		case seq <= st.Seq:
			_, err := p.postReport(ctx, n, body, store, seq, logger)
			return st, err
		case seq > st.Seq+1:
			if st.BlockedSince == 0 {
				st.BlockedSince = now.UnixMilli()
			}
			if now.Sub(time.UnixMilli(st.BlockedSince)) < p.gapWait {
				return st, fmt.Errorf("report %d of store %s waits for report %d", seq, store, st.Seq+1)
			}
			gap = true
		}
		outcome, err := p.postReport(ctx, n, body, store, seq, logger)
		switch outcome {
		case reportDelivered:
			if gap {
				logger.Warn("Sent a catalogue report past a gap: the reports before it had not reached Retailhero in time and arrive after it, if at all",
					"missing_from", st.Seq+1, "missing_to", seq-1)
			}
			return laneState{StoreID: store, Seq: seq}, nil
		case reportRefused:
			logger.Error("Retailhero refused a catalogue report; it goes to the DLQ and the next report goes ahead", "error", err)
			return laneState{StoreID: store, Seq: seq}, err
		default:
			if st.BlockedSince == 0 {
				st.BlockedSince = now.UnixMilli()
			}
			return st, err
		}
	})
	return err
}

// postReport sends one report and says what the answer means. Error texts
// name the store, the seq and Retailhero's own code; never the URL or the
// token.
func (p *catalogueProducer) postReport(ctx context.Context, n reportNode, body []byte, store string, seq uint64, logger *slog.Logger) (reportOutcome, error) {
	ctx, cancel := context.WithTimeout(ctx, reportRequestTimeout)
	defer cancel()
	what := fmt.Sprintf("retailhero report %d of store %s", seq, store)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(n.cfg.URL), bytes.NewReader(body))
	if err != nil {
		return reportNotYet, errors.New(what + ": the request cannot be built; check url")
	}
	req.Header.Set("Authorization", "Bearer "+n.cfg.Token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.httpClient.Do(req)
	if err != nil {
		logger.Warn("retailhero report request failed", "error", safeurl.Detail(err))
		text, ok := safeurl.UserMessage(err)
		if !ok {
			text = "request failed"
		}
		return reportNotYet, &userError{msg: what + ": " + text, cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, maxReportAnswerBytes))
	reason := cleanReason(answer, n.cfg.Token, "error", "code", "message")

	switch status := resp.StatusCode; {
	case status == http.StatusOK || status == http.StatusCreated:
		return reportDelivered, nil
	case status == http.StatusConflict:
		return reportRefused, fmt.Errorf("%s: Retailhero answered 409, it already has this seq for the store with other content (%s)", what, reason)
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return reportNotYet, fmt.Errorf("%s: Retailhero answered %d (%s); check the node's token, then retry the message from the DLQ", what, status, reason)
	case status == http.StatusTooManyRequests:
		return reportNotYet, sdk.RateLimited(fmt.Errorf("%s: Retailhero answered 429 (%s)", what, reason), retryAfter(resp.Header))
	case status == http.StatusRequestTimeout || status == http.StatusTooEarly:
		// Not about the report: worth the same report again.
		return reportNotYet, fmt.Errorf("%s: Retailhero answered %d (%s)", what, status, reason)
	case status >= 400 && status < 500:
		return reportRefused, fmt.Errorf("%s: Retailhero refused it with %d (%s)", what, status, reason)
	default:
		return reportNotYet, fmt.Errorf("%s: Retailhero answered %d (%s)", what, status, reason)
	}
}

// cleanReason is the other side's own explanation for an answer: the first
// of the members keys of a JSON body that is a non-blank string, or the body
// as text. The token is cut out in case something echoes the Authorization
// header, control characters are dropped and the length is capped
// (maxReasonRunes): the text reaches the activity feed and the DLQ header.
func cleanReason(body []byte, token string, keys ...string) string {
	text := strings.TrimSpace(string(body))
	var j map[string]json.RawMessage
	if json.Unmarshal(body, &j) == nil {
		for _, k := range keys {
			var s string
			if json.Unmarshal(j[k], &s) == nil && strings.TrimSpace(s) != "" {
				text = s
				break
			}
		}
	}
	if token != "" {
		text = strings.ReplaceAll(text, token, "[redacted]")
	}
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, text)
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "no reason given"
	}
	if r := []rune(text); len(r) > maxReasonRunes {
		text = string(r[:maxReasonRunes]) + "…"
	}
	return text
}
