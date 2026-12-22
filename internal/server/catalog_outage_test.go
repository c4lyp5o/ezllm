package server

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/store"
)

// A provider that answers without a single model (a maintenance page, say) has
// an outage. Its models, pins and test results stay.
func TestEmptyListingKeepsTheCatalog(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"message":"down for maintenance"}`)
	})
	ctx := context.Background()
	id := seededAccountID(t, h)
	if h.server.refreshCatalogsOnce(ctx) {
		t.Error("an empty listing counted as a successful refresh")
	}
	if ok, err := h.db.ModelExists(ctx, id, "gpt-6-luna"); err != nil || !ok {
		t.Fatalf("the model is gone (%v)", err)
	}
}

// One provider that accepts the call and never answers does not hold the
// refresh, which every provider and the price update share.
func TestHungProviderDoesNotHoldTheRefresh(t *testing.T) {
	defer func(d time.Duration) { catalogTimeout = d }(catalogTimeout)
	catalogTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	done := make(chan bool, 1)
	go func() { done <- h.server.refreshCatalogsOnce(context.Background()) }()
	select {
	case ok := <-done:
		if ok {
			t.Error("a listing that timed out counted as a success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh is still waiting")
	}
}

// Nor does a usage page that hangs hold the hourly check, which also runs the
// ledger's retention.
func TestHungUsagePageDoesNotHoldTheAlerts(t *testing.T) {
	defer func(d time.Duration) { quotaTimeout = d }(quotaTimeout)
	quotaTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) { <-release })
	defer close(release)
	accounts, err := h.db.ListAccounts(context.Background())
	if err != nil || len(accounts) == 0 {
		t.Fatal(accounts, err)
	}
	done := make(chan struct{})
	go func() { h.server.readQuotaForAlerts(context.Background(), accounts[0]); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the check is still waiting")
	}
}

// An import carries the context window, and a file from before it existed
// leaves the one here alone.
func TestImportCarriesTheContextWindow(t *testing.T) {
	h := newHarness(t, func(w http.ResponseWriter, r *http.Request) {})
	ctx := context.Background()
	id := seededAccountID(t, h)
	run := func(window int64) int64 {
		acc, err := h.db.GetAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		acc.MaxContextTokens, acc.Notes = window, "changed"
		plan, err := h.server.planImport(ctx, importDoc{Accounts: []store.AccountSummary{*acc}})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.server.applyImport(ctx, plan); err != nil {
			t.Fatal(err)
		}
		if acc, err = h.db.GetAccount(ctx, id); err != nil {
			t.Fatal(err)
		}
		return acc.MaxContextTokens
	}
	if got := run(128000); got != 128000 {
		t.Errorf("window = %d after the import, want 128000", got)
	}
	if got := run(0); got != 128000 {
		t.Errorf("window = %d after importing an older file, want it kept", got)
	}
}
