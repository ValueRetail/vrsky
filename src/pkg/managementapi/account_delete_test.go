package managementapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// deleteStub answers the session lookups with a live session and DeleteUser
// with err, and keeps the security-log rows (#912).
type deleteStub struct {
	*sessionStub
	err    error
	events []*AuthAuditLog
}

func (s *deleteStub) DeleteUser(context.Context, string) error { return s.err }

func (s *deleteStub) CreateAuthAuditLog(_ context.Context, l *AuthAuditLog) error {
	s.events = append(s.events, l)
	return nil
}

func TestDeleteAccount_RepositoryErrors(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantCode   string
		wantEvent  string // status of the account_deleted row, "" for none
	}{
		{"deleted", nil, http.StatusOK, "", "success"},
		{"last owner of a workspace", ErrLastOwner, http.StatusConflict, "LastOwner", "failed"},
		{"database error", errors.New("pq: connection refused"), http.StatusInternalServerError, "DatabaseError", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			captureLog(t)
			repo := &deleteStub{
				sessionStub: &sessionStub{validate: func(int) (*Session, *User, error) {
					return liveSession(), activeUser(), nil
				}},
				err: c.err,
			}
			mux := http.NewServeMux()
			NewHandler(repo, NewValidator()).RegisterAuthRoutes(mux)
			req := httptest.NewRequest(http.MethodDelete, "/api/v1/auth/me", nil)
			req.Header.Set("Authorization", "Bearer tok")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != c.wantStatus {
				t.Fatalf("status = %d, want %d: %s", rec.Code, c.wantStatus, rec.Body.String())
			}
			if c.wantCode != "" {
				var body struct {
					Error string `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body.Error != c.wantCode {
					t.Fatalf("error code = %q, want %q: %s", body.Error, c.wantCode, rec.Body.String())
				}
			}
			assertNoLeak(t, rec.Body.String())
			var got string
			for _, e := range repo.events {
				if e.EventType == "account_deleted" {
					got = e.Status
				}
			}
			if got != c.wantEvent {
				t.Fatalf("account_deleted event = %q, want %q", got, c.wantEvent)
			}
		})
	}
}
