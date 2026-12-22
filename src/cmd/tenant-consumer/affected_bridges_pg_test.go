package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// affectedBridgesQuery finds the bridges whose shared pipeline has a converter
// or filter: since #984 they deliver that node's copies instead of the raw
// ones. Only bridges an active agreement lets read the pipeline: the one the
// node names, or any between the two workspaces when it names none. Read-only, for operators; it crosses workspaces on purpose. The PR of
// #984 quotes it.
const affectedBridgesQuery = `
SELECT r.tenant_id AS receiving_workspace,
       r.id        AS receiving_pipeline,
       r.name      AS receiving_pipeline_name,
       r.status    AS receiving_status,
       s.tenant_id AS source_workspace,
       s.id        AS shared_pipeline,
       s.name      AS shared_pipeline_name
FROM connections r
CROSS JOIN LATERAL jsonb_array_elements(
       CASE WHEN jsonb_typeof(r.nodes) = 'array' THEN r.nodes ELSE '[]'::jsonb END) AS n
JOIN connections s
  ON s.tenant_id = n->'config'->'tenant'->>'source_tenant_id'
WHERE n->>'type' = 'consumer'
  AND n->'config'->>'type' = 'tenant'
  AND (s.id::text = n->'config'->'tenant'->>'source_connection_id'
       OR COALESCE(n->'config'->'tenant'->>'source_connection_id', '') = '')
  AND EXISTS (SELECT 1 FROM tenant_data_connections a
              WHERE a.requester_tenant_id::text = r.tenant_id
                AND a.target_tenant_id::text = s.tenant_id
                AND a.status = 'active'
                AND a.permission_type IN ('receive', 'both')
                AND (COALESCE(n->'config'->'tenant'->>'connection_id', '') = ''
                     OR a.id::text = n->'config'->'tenant'->>'connection_id')
                AND a.shared_connection_ids ? s.id::text)
  AND EXISTS (SELECT 1 FROM jsonb_array_elements(
                CASE WHEN jsonb_typeof(s.nodes) = 'array' THEN s.nodes ELSE '[]'::jsonb END) AS m
              WHERE m->>'type' IN ('converter', 'filter'))
ORDER BY r.tenant_id, r.id, s.id`

func (e *agPG) pipeline(tenant, name, nodes, edges string) string {
	e.t.Helper()
	return e.id(`INSERT INTO connections (id, tenant_id, name, description, nodes, edges, status)
		VALUES (gen_random_uuid(), $1, $2, '', $3, $4, 'running') RETURNING id`, tenant, name, nodes, edges)
}

// bridgeNodes is a receiving pipeline: a tenant source reading pipeline ("" for
// every shared one) into an HTTP destination.
func bridgeNodes(agreementID, source, pipeline string) string {
	return fmt.Sprintf(`[{"id":"c1","type":"consumer","config":{"type":"tenant","tenant":{"connection_id":%q,"source_tenant_id":%q,"source_connection_id":%q}}},{"id":"h1","type":"producer","config":{"type":"http"}}]`,
		agreementID, source, pipeline)
}

func TestAgreementPG_AffectedBridgesQuery(t *testing.T) {
	e := newAgPG(t)
	receiver, source, other := e.tenant(), e.tenant(), e.tenant()
	conv := e.pipeline(source, "converts", converterGraph[0], converterGraph[1])
	flt := e.pipeline(source, "filters", filterGraph[0], filterGraph[1])
	plain := e.pipeline(source, "plain", plainGraph[0], plainGraph[1])
	e.pipeline(source, "converts, not shared", converterGraph[0], converterGraph[1])
	ag := e.agree(receiver, source, "receive", "active", []string{conv, flt, plain}, 0)
	revoked := e.agree(other, source, "receive", "revoked", []string{conv}, 0)
	narrow := e.agree(receiver, source, "receive", "active", []string{plain}, 0)

	named := e.pipeline(receiver, "named converter", bridgeNodes(ag, source, conv), `[{"source":"c1","target":"h1"}]`)
	e.pipeline(receiver, "named plain", bridgeNodes(ag, source, plain), `[{"source":"c1","target":"h1"}]`)
	all := e.pipeline(receiver, "all shared", bridgeNodes(ag, source, ""), `[{"source":"c1","target":"h1"}]`)
	e.pipeline(other, "revoked, all shared", bridgeNodes("", source, ""), `[]`)
	e.pipeline(other, "revoked, named", bridgeNodes(revoked, source, conv), `[]`)
	e.pipeline(receiver, "named, its agreement doesn't share it", bridgeNodes(narrow, source, conv), `[]`)
	e.pipeline(receiver, "named, the agreement doesn't exist", bridgeNodes("00000000-0000-0000-0000-000000000000", source, conv), `[]`)
	e.pipeline(receiver, "not a bridge", converterGraph[0], converterGraph[1])
	e.pipeline(receiver, "nodes not a list", `{"a":1}`, `[]`)

	rows, err := e.db.Query(affectedBridgesQuery)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var rt, rid, rname, rstatus, st, sid, sname string
		if err := rows.Scan(&rt, &rid, &rname, &rstatus, &st, &sid, &sname); err != nil {
			t.Fatal(err)
		}
		if rt != receiver || st != source {
			t.Errorf("row for workspaces %s <- %s", rt, st)
		}
		got = append(got, rid+" <- "+sid)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []string{named + " <- " + conv, all + " <- " + conv, all + " <- " + flt}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("affected bridges:\n got %q\nwant %q", got, want)
	}
}

// The bridge's read of a shared pipeline on Postgres: scoped to the source
// workspace, a pipeline that is gone gives nothing, and the stored status.
func TestAgreementPG_ReadShared(t *testing.T) {
	e := newAgPG(t)
	source, other := e.tenant(), e.tenant()
	conv := e.pipeline(source, "converts", converterGraph[0], converterGraph[1])
	stopped := e.pipeline(source, "stopped", plainGraph[0], plainGraph[1])
	if _, err := e.db.Exec(`UPDATE connections SET status = 'stopped' WHERE id = $1`, stopped); err != nil {
		t.Fatal(err)
	}
	foreign := e.pipeline(other, "plain", plainGraph[0], plainGraph[1])
	b := &bridge{s: e.c, sourceTenantID: source, watch: &agreementWatch{maxAge: time.Minute},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)), ctx: context.Background()}
	for _, tc := range []struct {
		name, pipeline string
		carried        []string
		running        bool
	}{
		{"the source workspace's pipeline", conv, []string{"conv"}, true},
		{"a stopped pipeline", stopped, []string{""}, false},
		{"another workspace's pipeline", foreign, nil, false},
		{"not an id", "pipe-a", nil, false},
	} {
		sp, err := b.readShared(tc.pipeline)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if sp.running != tc.running {
			t.Errorf("%s: running = %v, want %v", tc.name, sp.running, tc.running)
		}
		for _, v := range []string{"", "conv"} {
			if want := slices.Contains(tc.carried, v); sp.route.takes(v) != want {
				t.Errorf("%s: carries %q = %v, want %v", tc.name, v, !want, want)
			}
		}
	}
}
