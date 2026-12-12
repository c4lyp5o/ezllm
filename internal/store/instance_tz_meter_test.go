package store

import (
	"context"
	"testing"
	"time"

	"github.com/c4lyp5o/ezllm/internal/settings"
)

// A rule with win_tz="instance" (the stored default for an empty WinTZ,
// model_rules.go normalize) meters on the USAGE timezone: the rules engine
// rewrites "instance" to UsageTZ before reading the cap bucket
// (internal/rules/engine.go Evaluate), so the ledger write path must bucket
// increments in that same zone. Regression: ruleWindowsFor loaded win_tz
// verbatim, tzloc.Load("instance") failed, and windowSpec.loc() fell back to
// UTC — increments landed in the UTC day while the cap read the usage-tz
// day, silently bypassing daily caps for the hours between local midnight
// and UTC midnight (8h/day at UTC+8).
func TestInstanceTZRuleMetersOnUsageTimezone(t *testing.T) {
	db := openTest(t)
	ctx := context.Background()
	aid := seedAccountForRule(t, db, "insttz")

	// Usage timezone east of UTC: at 01:00 on Nov 16 local it is still
	// Nov 15 in UTC — the two daily buckets differ.
	v := settings.Defaults()
	v.UsageTZ = "Asia/Kuala_Lumpur" // UTC+8, no DST
	m, err := settings.New(context.Background(), db, v, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.SetOperatorSettings(m)
	loc := db.usageLocation()
	if loc.String() != "Asia/Kuala_Lumpur" {
		t.Fatalf("usage location = %v, want Asia/Kuala_Lumpur", loc)
	}

	// WinTZ omitted: UpsertModelRule normalizes it to "instance" (the default).
	if _, err := db.UpsertModelRule(ctx, ModelRule{AccountID: aid, ModelID: "m1", CapWindow: "daily", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	var storedTZ string
	if err := db.r.QueryRow(`SELECT win_tz FROM model_rules WHERE account_id=? AND model_id='m1'`, aid).Scan(&storedTZ); err != nil {
		t.Fatal(err)
	}
	if storedTZ != "instance" {
		t.Fatalf("stored win_tz = %q, want the \"instance\" default this regression is about", storedTZ)
	}

	// 2026-11-15 17:30 UTC == 2026-11-16 01:30 in Kuala Lumpur.
	ts := time.Date(2026, 11, 15, 17, 30, 0, 0, time.UTC)
	wantBucket := CountBucket(ts, "daily", loc) // 2026-11-16
	if wantBucket == CountBucket(ts, "daily", time.UTC) {
		t.Fatal("test setup: daily buckets must differ between the usage tz and UTC at ts")
	}
	if err := db.insertCalls(ctx, []Call{
		{TS: ts, AccountID: aid, Model: "m1", TokensIn: 100, TokensOut: 50},
	}); err != nil {
		t.Fatalf("insertCalls: %v", err)
	}
	c, err := db.UsageFor(ctx, aid, "m1", wantBucket)
	if err != nil {
		t.Fatal(err)
	}
	if c.Tokens != 150 || c.Calls != 1 {
		t.Errorf("counter in usage-tz bucket %s = %+v, want 150 tokens / 1 call — the cap reads this bucket, so an increment anywhere else bypasses the cap", wantBucket, c)
	}
	// And nothing may have landed in the UTC bucket.
	u, err := db.UsageFor(ctx, aid, "m1", CountBucket(ts, "daily", time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	if u.Tokens != 0 || u.Calls != 0 {
		t.Errorf("UTC bucket = %+v, want empty: \"instance\" must not meter on UTC", u)
	}
}
