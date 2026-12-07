package main

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/ValueRetail/vrsky/pkg/safeurl/safeurltest"
)

// #819: a failed poll is logged, not shown to the tenant, but the server log
// holds no key either. The endpoint's query (here the key) is dropped from
// the URL the log names and from the error's detail; the detail keeps what
// an operator needs (the resolver, the address).
func TestPoll_FailureLogHoldsNoKey(t *testing.T) {
	for _, tc := range safeurltest.Cases() {
		t.Run(tc.Name, func(t *testing.T) {
			var logs strings.Builder
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			s := &apiConsumer{logger: logger}
			cfg := &APIConsumerConfig{BaseURL: "https://api.example.com",
				Endpoints: []APIEndpoint{{Path: "/v1/items", Params: "api_key=" + safeurltest.Secret}}}
			client := &http.Client{Transport: safeurltest.FailingTransport{Err: tc.Err}}
			s.pollAllEndpoints(context.Background(), client, "conn-1", "tenant-1", cfg, logger)

			out := logs.String()
			if !strings.Contains(out, "Failed to poll endpoint") {
				t.Fatalf("no failure logged: %s", out)
			}
			if strings.Contains(out, safeurltest.Secret) {
				t.Errorf("log leaks the key: %s", out)
			}
			if !strings.Contains(out, "https://api.example.com/v1/items") {
				t.Errorf("log should still name the endpoint: %s", out)
			}
			if tc.LogWants != "" && !strings.Contains(out, tc.LogWants) {
				t.Errorf("log should hold %q for the operator: %s", tc.LogWants, out)
			}
		})
	}
}
