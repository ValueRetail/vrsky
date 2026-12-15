package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ValueRetail/vrsky/pkg/testdb"
)

// The bridge's own statements on a real Postgres.

type agPG struct {
	t  *testing.T
	db *sql.DB
	c  *tenantConsumer
}

func newAgPG(t *testing.T) *agPG {
	t.Helper()
	db, err := sql.Open("postgres", testdb.Fresh(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &agPG{t: t, db: db, c: &tenantConsumer{db: db}}
}

func (e *agPG) id(q string, args ...any) string {
	e.t.Helper()
	var id string
	if err := e.db.QueryRow(q, args...).Scan(&id); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return id
}

func (e *agPG) tenant() string {
	e.t.Helper()
	owner := e.id(`INSERT INTO users (email, password_hash, status) VALUES (gen_random_uuid()||'@example.com', 'x', 'active') RETURNING id`)
	return e.id(`INSERT INTO tenants (name, slug, owner_id) VALUES ('Shop', 'shop-'||gen_random_uuid(), $1) RETURNING id`, owner)
}

func (e *agPG) agree(requester, target, permission, status string, shared []string, age time.Duration) string {
	e.t.Helper()
	list, _ := json.Marshal(shared)
	req := e.id(`INSERT INTO tenant_connection_requests (requester_tenant_id, target_tenant_id, permission_type, status)
		VALUES ($1, $2, $3, 'approved') RETURNING id`, requester, target, permission)
	return e.id(`INSERT INTO tenant_data_connections (request_id, requester_tenant_id, target_tenant_id, permission_type, status, allowed_fields, denied_fields, shared_connection_ids, created_at)
		VALUES ($1, $2, $3, $4, $5, '["id"]', NULL, $6, NOW() - $7 * interval '1 second') RETURNING id`,
		req, requester, target, permission, status, list, age.Seconds())
}

func TestAgreementPG_WhichOneCounts(t *testing.T) {
	e := newAgPG(t)
	receiver, source, third := e.tenant(), e.tenant(), e.tenant()
	pipe, newer := uuid.NewString(), uuid.NewString()

	// None of these lets receiver read from source.
	e.agree(receiver, source, "send", "active", []string{pipe}, 0)
	e.agree(receiver, source, "both", "revoked", []string{pipe}, 0)
	e.agree(receiver, source, "both", "paused", []string{pipe}, 0)
	e.agree(source, receiver, "both", "active", []string{pipe}, 0)
	e.agree(receiver, third, "both", "active", []string{pipe}, 0)
	if a, err := e.c.readAgreement(receiver, source, "", pipe); !errors.Is(err, errNoAgreement) {
		t.Fatalf("readAgreement = %+v, %v; want errNoAgreement", a, err)
	}

	old := e.agree(receiver, source, "receive", "active", []string{pipe}, 2*time.Hour)
	last := e.agree(receiver, source, "both", "active", []string{newer}, time.Hour)
	for name, tc := range map[string]struct{ agreement, pipeline, want string }{
		"the one that shares the pipeline": {"", pipe, old},
		"the newest, none shares it":       {"", uuid.NewString(), last},
		"the newest, no pipeline named":    {"", "", last},
		"the one the node names":           {old, newer, old},
	} {
		a, err := e.c.readAgreement(receiver, source, tc.agreement, tc.pipeline)
		if err != nil || a.ID != tc.want {
			t.Errorf("%s: %+v, %v; want %s", name, a, err, tc.want)
		}
	}
	if _, err := e.c.readAgreement(receiver, source, "not-an-id", pipe); !errors.Is(err, errNoAgreement) {
		t.Errorf("an agreement id that is not one: %v, want errNoAgreement", err)
	}

	a, err := e.c.readAgreement(receiver, source, old, pipe)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.AllowedFields, []string{"id"}) || a.DeniedFields != nil || !slices.Equal(a.SharedConnectionIDs, []string{pipe}) || a.PermissionType != "receive" {
		t.Errorf("read %+v", a)
	}
}

// A list in another shape is an error: an unread rule is not "no rule".
func TestAgreementPG_UnreadableListIsAnError(t *testing.T) {
	for _, column := range []string{"allowed_fields", "denied_fields", "shared_connection_ids"} {
		t.Run(column, func(t *testing.T) {
			e := newAgPG(t)
			receiver, source := e.tenant(), e.tenant()
			id := e.agree(receiver, source, "receive", "active", []string{"p"}, 0)
			if _, err := e.db.Exec(fmt.Sprintf(`UPDATE tenant_data_connections SET %s = '{"a":1}' WHERE id = $1`, column), id); err != nil {
				t.Fatal(err)
			}
			if a, err := e.c.readAgreement(receiver, source, "", ""); err == nil || errors.Is(err, errNoAgreement) {
				t.Errorf("readAgreement = %+v, %v; want an error", a, err)
			}
		})
	}
}

func TestAgreementPG_EndWritesStatusAndReason(t *testing.T) {
	e := newAgPG(t)
	tenant := e.tenant()
	id := e.id(`INSERT INTO connections (id, tenant_id, name, description, nodes, edges, status)
		VALUES (gen_random_uuid(), $1, 'c', '', '[]', '[]', 'running') RETURNING id`, tenant)
	read := func() string {
		return e.id(`SELECT status||'|'||COALESCE(last_error, '')||'|'||(stopped_at IS NOT NULL) FROM connections WHERE id = $1`, id)
	}
	if err := e.c.writeBridgeEnd(id, e.tenant(), "stopped", "x"); err != nil {
		t.Fatal(err)
	}
	if got := read(); got != "running||false" {
		t.Errorf("another tenant's write landed: %s", got)
	}
	if err := e.c.writeBridgeEnd(id, tenant, "stopped", errAgreementEnded.Error()); err != nil {
		t.Fatal(err)
	}
	if got, want := read(), "stopped|"+errAgreementEnded.Error()+"|true"; got != want {
		t.Errorf("row = %s, want %s", got, want)
	}
}
