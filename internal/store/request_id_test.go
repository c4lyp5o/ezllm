package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A v39 ledger gains the columns on open, keeps its rows, and round-trips ids.
func TestRequestIDMigrationAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old.sqlite")
	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	db.RecordCall(Call{TS: time.Now().UTC(), Client: "old", Account: "ns", Model: "m", Status: 200})
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, col := range []string{"upstream_request_id", "failed_request_ids"} {
		if _, err := db.w.ExecContext(ctx, "ALTER TABLE calls DROP COLUMN "+col); err != nil {
			t.Fatalf("drop %s: %v", col, err)
		}
	}
	if _, err := db.w.ExecContext(ctx, `UPDATE schema_version SET version = 39`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	migrated, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatalf("reopen/migrate: %v", err)
	}
	defer migrated.Close()
	if got := migrated.SchemaVersion(); got != schemaVersion {
		t.Fatalf("schema version = %d, want %d", got, schemaVersion)
	}
	call := Call{TS: time.Now().UTC(), Client: "new", Account: "ns", Model: "m", Status: 200,
		UpstreamRequestID: "req-1", FailedRequestIDs: "ns/m 503 req-0"}
	migrated.RecordCall(call)
	if err := migrated.Flush(); err != nil {
		t.Fatal(err)
	}
	rows, err := migrated.RecentCalls(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2", len(rows))
	}
	for _, r := range rows {
		wantID, wantFailed := "", ""
		if r.Client == "new" {
			wantID, wantFailed = call.UpstreamRequestID, call.FailedRequestIDs
		}
		if r.UpstreamRequestID != wantID || r.FailedRequestIDs != wantFailed {
			t.Errorf("%s: ids %q / %q", r.Client, r.UpstreamRequestID, r.FailedRequestIDs)
		}
	}
	if e := EventFromCall(call); e.UpstreamRequestID != "req-1" || e.FailedRequestIDs != call.FailedRequestIDs {
		t.Errorf("feed event ids = %q / %q", e.UpstreamRequestID, e.FailedRequestIDs)
	}
}
