package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/c4lyp5o/ezllm/internal/provider"
	"github.com/c4lyp5o/ezllm/internal/store"
)

// A row served by a subscription bridge (a loopback account) is marked, so the
// dashboard can say why it has no provider request id; a remote provider's
// row is not, and keeps its id.
func TestCallRowsMarkBridgeAccounts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "t.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	ids := map[string]int64{}
	for ns, base := range map[string]string{
		"claude-sub": "http://127.0.0.1:8790/v1",
		"remote":     "https://api.example.com/v1",
	} {
		id, err := db.UpsertAccount(ctx, provider.Account{Name: ns, Namespace: ns, Kind: provider.KindOpenAICompatible, BaseURL: base, Enabled: true})
		if err != nil {
			t.Fatal(err)
		}
		ids[ns] = id
	}
	db.RecordCall(store.Call{AccountID: ids["claude-sub"], Account: "claude-sub", Model: "m", Status: 200})
	db.RecordCall(store.Call{AccountID: ids["remote"], Account: "remote", Model: "m", Status: 200, UpstreamRequestID: "req-1"})
	db.RecordCall(store.Call{Account: "gone", Model: "m", Status: 502})
	if err := db.Flush(); err != nil {
		t.Fatal(err)
	}

	s := &Server{db: db}
	rows, err := s.queryCalls(ctx, "", nil, "ts", 10)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"claude-sub": true, "remote": false, "gone": false}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for _, r := range rows {
		acct, _ := r["account"].(string)
		if got, _ := r["bridge"].(bool); got != want[acct] {
			t.Errorf("%s: bridge = %v, want %v", acct, got, want[acct])
		}
		if acct == "remote" && r["upstream_request_id"] != "req-1" {
			t.Errorf("remote: upstream_request_id = %v, want req-1", r["upstream_request_id"])
		}
	}
}
