package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// A node's route comes from every incoming edge, not the first one only
// (pkg/noderoute, #967): with the source and a converter both drawn into it,
// it takes the raw copy and the converted one.
func TestDBProducer_RouteFromEveryIncomingEdge(t *testing.T) {
	const nodes = `[{"id":"c1","type":"consumer","config":{}},{"id":"conv","type":"converter","config":{}},
		{"id":"p1","type":"producer","config":{"type":"database","database":{"host":"db.invalid"}}}]`
	cases := []struct{ name, edges, want string }{
		{"source straight in", `[{"source":"c1","target":"p1"}]`, "<source>"},
		{"converter in front", `[{"source":"c1","target":"conv"},{"source":"conv","target":"p1"}]`, "conv"},
		{"source and converter", `[{"source":"c1","target":"p1"},{"source":"c1","target":"conv"},{"source":"conv","target":"p1"}]`, "<source>,conv"},
		{"converter and source", `[{"source":"c1","target":"conv"},{"source":"conv","target":"p1"},{"source":"c1","target":"p1"}]`, "<source>,conv"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatalf("sqlmock: %v", err)
			}
			defer func() { _ = db.Close() }()
			mock.ExpectQuery(`FROM connections`).WillReturnRows(sqlmock.NewRows([]string{"nodes", "edges"}).
				AddRow([]byte(nodes), []byte(tc.edges)))
			p := &dbProducer{db: db, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), targetCache: map[string][]*TargetConnection{}, targetCacheTime: map[string]time.Time{}, targetCacheTTL: time.Minute}
			got, err := p.getTargetConnections(context.Background(), "conn-route", "tenant-x")
			if err != nil || len(got) != 1 {
				t.Fatalf("loaded %d nodes, %v; want one", len(got), err)
			}
			if r := got[0].Route.String(); r != tc.want {
				t.Errorf("route = %s, want %s", r, tc.want)
			}
		})
	}
}
