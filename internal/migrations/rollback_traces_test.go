package migrations_test

import (
	"context"
	"database/sql"
	"testing"

	"github.com/gorevds/litemlflow/internal/migrations"
)

// Rolling back 016 without force works on a database with traces and keeps
// every span; a parent that never arrived becomes NULL.
func TestRollbackTracesKeepsSpans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	rollbackTo(t, db, 16)
	if _, err := db.ExecContext(ctx, `INSERT INTO traces(id, trace_id, parent_id, name, start_time) VALUES
		('child', 't', 'root', 'c', 2), ('root', 't', NULL, 'r', 1), ('orphan', 't', 'lost', 'o', 3)`); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Rollback(ctx, db); err != nil {
		t.Fatalf("rollback without force: %v", err)
	}
	var total, linked int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(parent_id) FROM traces`).Scan(&total, &linked); err != nil {
		t.Fatal(err)
	}
	if total != 3 || linked != 1 {
		t.Errorf("spans = %d, with parent = %d; want 3 and 1", total, linked)
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply again: %v", err)
	}
}
