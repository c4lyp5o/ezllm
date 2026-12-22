package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
)

// v40 -> v41 adds calls.call_id and calls.app; older rows read ”.
func TestMigrateV40ToV41AddsCallIDAndApp(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v41.sqlite")
	db, err := Open(ctx, Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	db.RecordCall(Call{Account: "a", Model: "m", Status: 200})
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_calls_call_id`,
		`ALTER TABLE calls DROP COLUMN call_id`,
		`ALTER TABLE calls DROP COLUMN app`,
		`UPDATE schema_version SET version = 40`,
	} {
		if _, err := db.w.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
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
	var callID, app string
	if err := migrated.r.QueryRowContext(ctx, `SELECT call_id, app FROM calls`).Scan(&callID, &app); err != nil {
		t.Fatal(err)
	}
	if callID != "" || app != "" {
		t.Fatalf("old row = (%q, %q), want empty", callID, app)
	}
	migrated.RecordCall(Call{Account: "a", Model: "m", Status: 200, CallID: "c_1", App: "ezharness/1.0"})
	if err := migrated.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := migrated.r.QueryRowContext(ctx, `SELECT call_id, app FROM calls WHERE call_id = 'c_1'`).Scan(&callID, &app); err != nil {
		t.Fatal(err)
	}
	if app != "ezharness/1.0" {
		t.Fatalf("app = %q", app)
	}
}

// Looking up one call goes through its index, not every row of the client.
func TestClientCallRowsUseTheIndex(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "t.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rs, err := db.r.QueryContext(ctx, "EXPLAIN QUERY PLAN "+clientCallQuery, "c_x", "me")
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var plan strings.Builder
	for rs.Next() {
		var id, parent, unused int
		var detail string
		if err := rs.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	if err := rs.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "idx_calls_call_id") {
		t.Fatalf("the call id index is not used:\n%s", plan.String())
	}
}

// A call's rows are priced per row the way the cost report prices them, and
// another client's call reads as nothing.
func TestClientCallRowsArePricedAndScoped(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, Options{Path: filepath.Join(t.TempDir(), "t.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.UpsertAccount(ctx, provider.Account{Name: "up", Namespace: "up", Kind: provider.KindOpenAICompatible, BaseURL: "https://api.example.com", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetPrice(ctx, Price{AccountID: id, ModelID: "m", EffectiveFrom: "2020-01-01", Currency: "USD", PriceIn: 1, PriceOut: 2}); err != nil {
		t.Fatal(err)
	}
	db.RecordCall(Call{Client: "me", AccountID: id, Account: "up", Model: "m", Status: 503, TokensIn: 1000, CallID: "c_x", SessionID: "s1"})
	db.RecordCall(Call{Client: "me", AccountID: id, Account: "up", Model: "m", Status: 200, TokensIn: 1000, TokensOut: 500, CallID: "c_x", SessionID: "s1"})
	db.RecordCall(Call{Client: "me", Account: "other", Model: "unpriced", Status: 200, TokensIn: 10, CallID: "c_y", SessionID: "s1"})
	db.RecordCall(Call{Client: "you", AccountID: id, Account: "up", Model: "m", Status: 200, TokensIn: 10, CallID: "c_z", SessionID: "s1"})
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}

	rows, err := db.ClientCallRows(ctx, "me", "c_x")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[1].Status != 200 {
		t.Fatalf("rows = %+v, want the failed attempt then the answer", rows)
	}
	// 1000 in at $1/M = 0.001; then 1000 in + 500 out at $1/$2 per M = 0.002.
	if rows[0].USD == nil || *rows[0].USD != 0.001 || rows[1].USD == nil || *rows[1].USD != 0.002 {
		t.Fatalf("costs = %v, %v", rows[0].USD, rows[1].USD)
	}
	if rows, _ := db.ClientCallRows(ctx, "you", "c_x"); len(rows) != 0 {
		t.Fatalf("another client read %d rows of the call", len(rows))
	}
	sess, truncated, err := db.ClientSessionRows(ctx, "me", "s1")
	if err != nil {
		t.Fatal(err)
	}
	if len(sess) != 3 || truncated {
		t.Fatalf("session rows = %d (truncated %v), want 3 of this client only", len(sess), truncated)
	}
	if sess[2].USD != nil {
		t.Fatalf("unpriced row has a cost: %v", *sess[2].USD)
	}
}
