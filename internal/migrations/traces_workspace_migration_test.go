package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/gorevds/litemlflow/internal/migrations"
)

// 016 must keep every span, derive its workspace from the linked run, accept a
// child whose parent never arrived, and roll back cleanly even with such spans.
func TestMigration016Traces(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	rollbackTo(t, db, 15)
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO workspaces(id, name, creation_time, last_update_time) VALUES ('ws-b', 'b', 0, 0)`)
	exec(`INSERT INTO experiments(id, name, artifact_location, creation_time, last_update_time, workspace_id) VALUES (7, 'e', 'x', 0, 0, 'ws-b')`)
	exec(`INSERT INTO runs(id, experiment_id, start_time, artifact_uri) VALUES ('r', 7, 0, 'x')`)
	exec(`INSERT INTO traces(id, trace_id, run_id, name, start_time) VALUES ('root', 't1', 'r', 'root', 1)`)
	exec(`INSERT INTO traces(id, trace_id, parent_id, run_id, name, start_time) VALUES ('kid', 't1', 'root', 'r', 'kid', 2)`)
	exec(`INSERT INTO traces(id, trace_id, name, start_time) VALUES ('free', 't2', 'free', 3)`)

	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply 016: %v", err)
	}
	for id, want := range map[string]string{"root": "ws-b", "kid": "ws-b", "free": "default"} {
		var ws string
		if err := db.QueryRowContext(ctx, `SELECT workspace_id FROM traces WHERE id = ?`, id).Scan(&ws); err != nil || ws != want {
			t.Errorf("span %s: workspace %q (err %v), want %q", id, ws, err, want)
		}
	}
	exec(`INSERT INTO traces(id, trace_id, parent_id, name, start_time) VALUES ('early', 't3', 'not-here-yet', 'early', 4)`)

	rollbackTo(t, db, 15)
	var n, orphans int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), SUM(id = 'early' AND parent_id IS NOT NULL) FROM traces`).Scan(&n, &orphans); err != nil {
		t.Fatal(err)
	}
	if n != 4 || orphans != 0 {
		t.Errorf("after rollback: %d spans, %d dangling parents; want 4, 0", n, orphans)
	}
}
