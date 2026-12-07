package managementapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// The start's "running" write must not overwrite the "error" a worker wrote
// for the same start (#822).

// seedStatusConn adds a tenant and a connection with the given status and
// last_error, and returns the repo, the ids and the row's updated_at.
func seedStatusConn(t *testing.T, status string, lastError *string) (*sql.DB, *PostgresRepository, string, string, time.Time) {
	t.Helper()
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	ctx := context.Background()
	repo := NewPostgresRepository(db)

	var owner string
	if err := db.QueryRowContext(ctx, `INSERT INTO users (email, password_hash, status)
		VALUES ('start-'||gen_random_uuid()||'@example.com', 'x', 'active') RETURNING id`).Scan(&owner); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	ten, err := repo.CreateTenant(ctx, owner, "Shop", "shop-"+uuid.NewString()[:8])
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.NewString()
	var updatedAt time.Time
	if err := db.QueryRowContext(ctx, `INSERT INTO connections (id, tenant_id, name, description, nodes, edges, status, last_error)
		VALUES ($1, $2, 'c', '', '[]', '[]', $3, $4) RETURNING updated_at`, id, ten.ID, status, lastError).Scan(&updatedAt); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return db, repo, ten.ID, id, updatedAt
}

func rowStatus(t *testing.T, db *sql.DB, id string) (string, *string) {
	t.Helper()
	var status string
	var lastError *string
	if err := db.QueryRow(`SELECT status, last_error FROM connections WHERE id = $1`, id).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	return status, lastError
}

// workerRefuses is what a consumer's refused start writes.
func workerRefuses(t *testing.T, db *sql.DB, tenantID, id, reason string) {
	t.Helper()
	if _, err := db.Exec(`UPDATE connections SET status = 'error', last_error = $1, updated_at = NOW()
		WHERE id = $2 AND tenant_id = $3`, reason, id, tenantID); err != nil {
		t.Fatal(err)
	}
}

func TestMarkConnectionRunning_KeepsAWorkersErrorForTheSameStart(t *testing.T) {
	db, repo, tenantID, id, readAt := seedStatusConn(t, "stopped", nil)
	ctx := context.Background()

	workerRefuses(t, db, tenantID, id, "after_action=move requires move_prefix")

	written, err := repo.MarkConnectionRunning(ctx, tenantID, id, readAt)
	if err != nil {
		t.Fatal(err)
	}
	if written {
		t.Error("the running write reported success over a worker's error")
	}
	status, lastError := rowStatus(t, db, id)
	if status != "error" || lastError == nil || *lastError != "after_action=move requires move_prefix" {
		t.Errorf("row = %q / %v, want the worker's error and its reason", status, lastError)
	}
}

func TestMarkConnectionRunning_NormalStartEndsRunning(t *testing.T) {
	stale := "an older failure"
	cases := []struct {
		name      string
		status    string
		lastError *string
	}{
		{"from stopped", "stopped", nil},
		{"from an error of an earlier run", "error", &stale},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, repo, tenantID, id, readAt := seedStatusConn(t, tc.status, tc.lastError)
			written, err := repo.MarkConnectionRunning(context.Background(), tenantID, id, readAt)
			if err != nil || !written {
				t.Fatalf("written=%v err=%v, want a write", written, err)
			}
			status, lastError := rowStatus(t, db, id)
			if status != "running" || lastError != nil {
				t.Errorf("row = %q / %v, want running with no error", status, lastError)
			}
		})
	}
}

func TestMarkConnectionRunning_OtherTenantsRowIsNotTouched(t *testing.T) {
	db, repo, _, id, readAt := seedStatusConn(t, "stopped", nil)
	written, err := repo.MarkConnectionRunning(context.Background(), uuid.NewString(), id, readAt)
	if _, ok := err.(*NotFoundError); !ok || written {
		t.Fatalf("written=%v err=%v, want NotFoundError", written, err)
	}
	if status, _ := rowStatus(t, db, id); status != "stopped" {
		t.Errorf("status = %q, want it untouched", status)
	}
}

// slowStart is an orchestrator whose deploy takes long enough for a worker to
// refuse the start first.
type slowStart struct {
	fakeOrchestrator
	during func()
}

func (s *slowStart) StartPipeline(context.Context, *Connection) error {
	s.during()
	return nil
}

// Through the handler: a worker refuses while the deploy runs, the API's
// write comes after, and the connection stays in error with the reason.
func TestStartConnection_APIRunningDoesNotOverwriteAWorkersRefusal(t *testing.T) {
	for _, refuse := range []bool{true, false} {
		name := "a normal start ends running"
		if refuse {
			name = "a refused start stays error"
		}
		t.Run(name, func(t *testing.T) {
			db, repo, tenantID, id, _ := seedStatusConn(t, "stopped", nil)
			nodes := `[{"id":"src","type":"consumer","config":{"type":"direct"},"enabled":true},
				{"id":"dst","type":"producer","config":{"type":"http","http":{"url":"https://example.test/intake"}},"enabled":true}]`
			edges := `[{"id":"e1","source":"src","target":"dst"}]`
			if _, err := db.Exec(`UPDATE connections SET nodes = $2::jsonb, edges = $3::jsonb, updated_at = NOW() - interval '1 minute' WHERE id = $1`, id, nodes, edges); err != nil {
				t.Fatal(err)
			}

			h := NewHandler(repo, NewValidator())
			h.SetOrchestratorFactory(func(*Connection) PipelineOrchestrator {
				return &slowStart{during: func() {
					if refuse {
						workerRefuses(t, db, tenantID, id, "invalid move_prefix")
					}
				}}
			})

			r := httptest.NewRequest("POST", "/api/v1/connections/"+id+"/start", nil)
			r = r.WithContext(ContextWithTenantID(context.Background(), tenantID))
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			h.StartConnection(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("start = %d %s", w.Code, w.Body.String())
			}

			status, lastError := rowStatus(t, db, id)
			var body struct {
				Data struct {
					Status    string  `json:"status"`
					LastError *string `json:"last_error"`
				} `json:"data"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if refuse {
				if status != "error" || lastError == nil || *lastError != "invalid move_prefix" {
					t.Errorf("row = %q / %v, want the worker's error and reason", status, lastError)
				}
				if body.Data.Status != "error" {
					t.Errorf("response status = %q, want error", body.Data.Status)
				}
				return
			}
			if status != "running" || body.Data.Status != "running" {
				t.Errorf("row = %q, response = %q, want running", status, body.Data.Status)
			}
		})
	}
}
