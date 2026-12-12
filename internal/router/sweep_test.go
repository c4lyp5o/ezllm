package router

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/store"
)

// Strategy-state maps must not grow forever: entries for deleted combos and
// accounts, and cold/stale scores, are swept opportunistically so a
// recreated same-name combo does not inherit a dead combo's state.
func TestSweepStrategyStateEvictsDeadEntries(t *testing.T) {
	now := time.Now()
	fake := newFake()
	fake.combos = map[string]*store.Combo{
		"alive": {ID: 7, Name: "alive", Enabled: true},
	}
	r := New(fake)

	// lastGood: stale (>24h) evicted, fresh kept.
	lastGood.Store("alive", lastGoodEntry{accountID: 1, model: "m", at: now})
	lastGood.Store("gone", lastGoodEntry{accountID: 1, model: "m", at: now.Add(-48 * time.Hour)})
	defer lastGood.Delete("alive")
	defer lastGood.Delete("gone")

	// hopUse: decayed-to-zero evicted, hot kept.
	hot := &useEntry{score: 10, at: now}
	hopUse.Store(useKey("alive", 1, "m"), hot)
	cold := &useEntry{score: 1, at: now.Add(-30 * useHalfLife)} // ~0 after decay
	hopUse.Store(useKey("gone", 1, "m"), cold)
	defer hopUse.Delete(useKey("alive", 1, "m"))
	defer hopUse.Delete(useKey("gone", 1, "m"))

	// blockCursors: deleted combo evicted (+ its lastGood), live combo kept.
	aliveBlk := &blockEntry{combo: "alive", accountID: 1, remaining: 3}
	goneBlk := &blockEntry{combo: "gone", accountID: 1, remaining: 3}
	blockCursors.Store(int64(7), aliveBlk)
	blockCursors.Store(int64(99), goneBlk)
	defer blockCursors.Delete(int64(7))
	defer blockCursors.Delete(int64(99))
	// A fresh lastGood for "gone" must also go when its block cursor evicts.
	lastGood.Store("gone", lastGoodEntry{accountID: 1, model: "m", at: now})

	// keyTurns: deleted account (id 4242 absent) evicted, live kept.
	keyTurns.Store(int64(1), new(atomic.Uint64))
	keyTurns.Store(int64(4242), new(atomic.Uint64))
	defer keyTurns.Delete(int64(1))
	defer keyTurns.Delete(int64(4242))

	r.sweepStrategyState(context.Background(), now)

	if _, ok := lastGood.Load("alive"); !ok {
		t.Error("fresh lastGood for a live combo was evicted")
	}
	if _, ok := lastGood.Load("gone"); ok {
		t.Error("lastGood for a deleted combo survived the sweep")
	}
	if _, ok := hopUse.Load(useKey("alive", 1, "m")); !ok {
		t.Error("hot hopUse entry was evicted")
	}
	if _, ok := hopUse.Load(useKey("gone", 1, "m")); ok {
		t.Error("cold hopUse entry survived the sweep")
	}
	if _, ok := blockCursors.Load(int64(7)); !ok {
		t.Error("live combo's block cursor was evicted")
	}
	if _, ok := blockCursors.Load(int64(99)); ok {
		t.Error("deleted combo's block cursor survived the sweep")
	}
	if _, ok := keyTurns.Load(int64(1)); !ok {
		t.Error("live account's key turn was evicted")
	}
	if _, ok := keyTurns.Load(int64(4242)); ok {
		t.Error("deleted account's key turn survived the sweep")
	}
}

// Without a catalog the sweep still handles the purely-local evictions and
// must not panic (several tests construct &Resolver{}).
func TestSweepStrategyStateWithoutCatalog(t *testing.T) {
	r := &Resolver{}
	now := time.Now()
	lastGood.Store("old-no-cat", lastGoodEntry{accountID: 1, model: "m", at: now.Add(-72 * time.Hour)})
	defer lastGood.Delete("old-no-cat")
	r.sweepStrategyState(context.Background(), now)
	if _, ok := lastGood.Load("old-no-cat"); ok {
		t.Error("stale lastGood survived a catalog-less sweep")
	}
}
