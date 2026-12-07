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

	"github.com/ValueRetail/vrsky/pkg/sdk"
	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// The start's "running" write must not overwrite the "error" a worker wrote
// for the same start (#822).

// seedStatusConn adds a tenant and a connection with the given status and
// last_error, and returns the repo and the ids. An "error" row gets the
// stopped_at a worker's error write left a minute ago: an error from an
// earlier run.
func seedStatusConn(t *testing.T, status string, lastError *string) (*sql.DB, *PostgresRepository, string, string) {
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
	if _, err := db.ExecContext(ctx, `INSERT INTO connections (id, tenant_id, name, description, nodes, edges, status, last_error, stopped_at, updated_at)
		VALUES ($1, $2, 'c', '', '[]', '[]', $3::text, $4,
		        CASE WHEN $3::text = 'error' THEN NOW() - interval '1 minute' END, NOW() - interval '1 minute')`,
		id, ten.ID, status, lastError); err != nil {
		t.Fatalf("seed connection: %v", err)
	}
	return db, repo, ten.ID, id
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
	if err := sdk.MarkStartRefused(context.Background(), db, tenantID, id, reason); err != nil {
		t.Fatal(err)
	}
}

func begin(t *testing.T, repo *PostgresRepository, tenantID, id string) time.Time {
	t.Helper()
	began, err := repo.BeginConnectionStart(context.Background(), tenantID, id)
	if err != nil {
		t.Fatal(err)
	}
	return began
}

func TestMarkConnectionRunning_KeepsAWorkersErrorForTheSameStart(t *testing.T) {
	old := "after_action=move requires move_prefix"
	cases := []struct {
		name      string
		status    string
		lastError *string
	}{
		{"from stopped", "stopped", nil},
		// The same reason as the earlier run's: a restart of a config that is
		// still wrong. Only the time of the write tells the two apart.
		{"from an earlier error with the same reason", "error", &old},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, repo, tenantID, id := seedStatusConn(t, tc.status, tc.lastError)
			began := begin(t, repo, tenantID, id)

			workerRefuses(t, db, tenantID, id, old)

			written, err := repo.MarkConnectionRunning(context.Background(), tenantID, id, began)
			if err != nil {
				t.Fatal(err)
			}
			if written {
				t.Error("the running write reported success over a worker's error")
			}
			status, lastError := rowStatus(t, db, id)
			if status != "error" || lastError == nil || *lastError != old {
				t.Errorf("row = %q / %v, want the worker's error and its reason", status, lastError)
			}
		})
	}
}

func TestMarkConnectionRunning_NormalStartEndsRunning(t *testing.T) {
	stale := "an older failure"
	cases := []struct {
		name      string
		status    string
		lastError *string
		between   string // a write between the start's begin and its running write
	}{
		{"from stopped", "stopped", nil, ""},
		{"from an error of an earlier run", "error", &stale, ""},
		{"from an error with no stopped_at", "error", &stale, `UPDATE connections SET stopped_at = NULL WHERE id = $1`},
		{"from an earlier error, placed meanwhile", "error", &stale,
			`UPDATE connections SET updated_at = NOW() + interval '1 second' WHERE id = $1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, repo, tenantID, id := seedStatusConn(t, tc.status, tc.lastError)
			began := begin(t, repo, tenantID, id)
			if tc.between != "" {
				if _, err := db.Exec(tc.between, id); err != nil {
					t.Fatal(err)
				}
			}
			written, err := repo.MarkConnectionRunning(context.Background(), tenantID, id, began)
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
	db, repo, tenantID, id := seedStatusConn(t, "stopped", nil)
	other := uuid.NewString()
	if _, err := repo.BeginConnectionStart(context.Background(), other, id); err == nil {
		t.Error("BeginConnectionStart answered for another tenant's connection")
	} else if _, ok := err.(*NotFoundError); !ok {
		t.Errorf("BeginConnectionStart err = %v, want NotFoundError", err)
	}
	written, err := repo.MarkConnectionRunning(context.Background(), other, id, begin(t, repo, tenantID, id))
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

// Through the handler, with the writes that happen while a start runs: its
// own NATS placement, a config save, a worker refusing the start. Only the
// worker's error survives the API's "running" write.
func TestStartConnection_RunningWriteKeepsOnlyAWorkersError(t *testing.T) {
	old := "invalid move_prefix"
	cases := []struct {
		name      string
		status    string  // the row before the start
		lastError *string // its last_error
		placed    bool    // the tenant has an active NATS instance; the start places the connection
		apiAhead  bool    // the last API write came from a pod whose clock runs a minute ahead
		save      bool    // a config save lands while the deploy runs
		refuse    bool    // a worker refuses the start while the deploy runs, with reason old
		want      string
	}{
		{name: "a normal start ends running", status: "stopped", want: "running"},
		{name: "a refused start stays error", status: "stopped", refuse: true, want: "error"},
		{name: "restart from an earlier error, placed on a NATS instance", status: "error", lastError: &old, placed: true, want: "running"},
		{name: "restart from an earlier error with a config save meanwhile", status: "error", lastError: &old, save: true, want: "running"},
		{name: "restart from an earlier error, refused again with the same reason", status: "error", lastError: &old, placed: true, refuse: true, want: "error"},
		{name: "refused after a stop written by an API pod whose clock runs ahead", status: "stopped", apiAhead: true, refuse: true, want: "error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, repo, tenantID, id := seedStatusConn(t, tc.status, tc.lastError)
			ctx := context.Background()
			nodes := `[{"id":"src","type":"consumer","config":{"type":"direct"},"enabled":true},
				{"id":"dst","type":"producer","config":{"type":"http","http":{"url":"https://example.test/intake"}},"enabled":true}]`
			edges := `[{"id":"e1","source":"src","target":"dst"}]`
			if _, err := db.Exec(`UPDATE connections SET nodes = $2::jsonb, edges = $3::jsonb WHERE id = $1`, id, nodes, edges); err != nil {
				t.Fatal(err)
			}
			if tc.apiAhead {
				if _, err := db.Exec(`UPDATE connections SET updated_at = NOW() + interval '1 minute' WHERE id = $1`, id); err != nil {
					t.Fatal(err)
				}
			}
			if tc.placed {
				inst, err := repo.RegisterNATSInstance(ctx, tenantID, 1, "nats-1.test")
				if err != nil {
					t.Fatal(err)
				}
				if err := repo.SetNATSInstanceStatus(ctx, inst.ID, "active"); err != nil {
					t.Fatal(err)
				}
			}

			h := NewHandler(repo, NewValidator())
			h.SetOrchestratorFactory(func(*Connection) PipelineOrchestrator {
				return &slowStart{during: func() {
					if tc.save {
						c, err := repo.GetConnection(ctx, id)
						if err != nil {
							t.Fatal(err)
						}
						c.Description = "edited while starting"
						if err := repo.UpdateConnection(ctx, c); err != nil {
							t.Fatal(err)
						}
					}
					if tc.refuse {
						workerRefuses(t, db, tenantID, id, old)
					}
				}}
			})

			r := httptest.NewRequest("POST", "/api/v1/connections/"+id+"/start", nil)
			r = r.WithContext(ContextWithTenantID(ctx, tenantID))
			r.SetPathValue("id", id)
			w := httptest.NewRecorder()
			h.StartConnection(w, r)
			if w.Code != http.StatusOK {
				t.Fatalf("start = %d %s", w.Code, w.Body.String())
			}

			if tc.placed {
				if _, err := repo.GetConnectionInstance(ctx, tenantID, id); err != nil {
					t.Fatalf("the start did not place the connection: %v", err)
				}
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
			if status != tc.want || body.Data.Status != tc.want {
				t.Fatalf("row = %q, response = %q, want %q", status, body.Data.Status, tc.want)
			}
			if tc.want == "error" {
				if lastError == nil || *lastError != old {
					t.Errorf("last_error = %v, want the worker's reason", lastError)
				}
				if body.Data.LastError == nil || *body.Data.LastError != old {
					t.Errorf("response last_error = %v, want the worker's reason", body.Data.LastError)
				}
			} else if lastError != nil {
				t.Errorf("last_error = %q, want it cleared", *lastError)
			}
		})
	}
}
