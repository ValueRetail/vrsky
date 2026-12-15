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
func TestCloudStorageProducer_RouteFromEveryIncomingEdge(t *testing.T) {
	const nodes = `[{"id":"c1","type":"consumer","config":{}},{"id":"conv","type":"converter","config":{}},
		{"id":"p1","type":"producer","config":{"type":"cloud_storage","cloud_storage":{}}}]`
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
			p := &cloudProducer{db: db, logger: slog.New(slog.NewTextHandler(io.Discard, nil)), cache: map[string][]*cloudTarget{}, cacheTime: map[string]time.Time{}, cacheTTL: time.Minute}
			targets, err := p.getTargets(context.Background(), "conn-route", "tenant-x")
			if err != nil || len(targets) != 1 {
				t.Fatalf("getTargets = %d targets, %v; want one", len(targets), err)
			}
			if got := targets[0].route.String(); got != tc.want {
				t.Errorf("route = %s, want %s", got, tc.want)
			}
		})
	}
}
