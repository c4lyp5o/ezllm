package codexbridge

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A catalog row as models_cache.json holds it (0.174.0), trimmed.
const cachedCatalog = `{"fetched_at":"2026-12-09T00:00:00Z","etag":"x","client_version":"0.174.0","models":[
 {"slug":"gpt-6-luna","tool_mode":"code_mode_only","apply_patch_tool_type":"freeform",
  "experimental_supported_tools":["send_user_message_async","clock"],"support_verbosity":true,
  "default_verbosity":"low","default_reasoning_level":"low","context_window":272000,"use_responses_lite":true,
  "supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"high"}],
  "truncation_policy":{"mode":"tokens","limit":10000},"future_field":{"kept":true}},
 {"slug":"no-verbosity","tool_mode":"code_mode_only","support_verbosity":false,"default_verbosity":"low",
  "default_reasoning_level":"high","supported_reasoning_levels":[{"effort":"high"}]}]}`

func writeCache(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "models_cache.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The copy drops what an API call does not have (code mode, apply_patch, the
// experimental tools), takes the API's defaults where the model offers them,
// and keeps every other field as the CLI wrote it.
func TestParityCatalogRewritesTheCLICatalog(t *testing.T) {
	out, err := parityModels([]byte(cachedCatalog))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(out, &got); err != nil || len(got.Models) != 2 {
		t.Fatalf("copy = %s, err %v", out, err)
	}
	luna, other := got.Models[0], got.Models[1]
	for _, gone := range []string{"tool_mode", "apply_patch_tool_type"} {
		if _, ok := luna[gone]; ok {
			t.Errorf("%s survived: %v", gone, luna[gone])
		}
	}
	if tools, _ := luna["experimental_supported_tools"].([]any); tools == nil || len(tools) != 0 {
		t.Errorf("experimental_supported_tools = %v, want []", luna["experimental_supported_tools"])
	}
	if luna["use_responses_lite"] != false {
		t.Errorf("use_responses_lite = %v, want false", luna["use_responses_lite"])
	}
	if luna["default_verbosity"] != "medium" || luna["default_reasoning_level"] != "medium" {
		t.Errorf("defaults = %v / %v, want the API's medium", luna["default_verbosity"], luna["default_reasoning_level"])
	}
	if !strings.Contains(string(out), `"context_window":272000`) || !strings.Contains(string(out), `"future_field":{"kept":true}`) {
		t.Errorf("fields the copy does not own changed: %s", out)
	}
	// no verbosity support and no medium effort: those defaults stay
	if other["default_verbosity"] != "low" || other["default_reasoning_level"] != "high" {
		t.Errorf("defaults the model cannot take changed: %v", other)
	}
	if _, err := parityModels([]byte(`{"models":[]}`)); err == nil {
		t.Error("an empty catalog was accepted")
	}
}

// Path writes the copy once, rewrites it when the CLI refreshes its catalog,
// and keeps the last good copy when a rewrite fails.
func TestParityCatalogFollowsTheSource(t *testing.T) {
	var nilCatalog *ParityCatalog
	if nilCatalog.Path() != "" {
		t.Fatal("a nil catalog has a path")
	}
	dir := t.TempDir()
	var logs []string
	c := &ParityCatalog{Source: filepath.Join(dir, "models_cache.json"), Dir: dir,
		Logf: func(f string, a ...any) { logs = append(logs, f) }}
	if c.Path() != "" || len(logs) != 1 {
		t.Fatalf("no source yet: path %q, logs %v", c.Path(), logs)
	}
	writeCache(t, dir, cachedCatalog)
	path := c.Path()
	if path != filepath.Join(dir, ParityCatalogName) {
		t.Fatalf("path = %q", path)
	}
	first, _ := os.ReadFile(path)
	if strings.Contains(string(first), "code_mode_only") {
		t.Fatalf("copy still runs code mode: %s", first)
	}
	refreshed := strings.Replace(cachedCatalog, `"slug":"no-verbosity"`, `"slug":"gpt-7-new"`, 1)
	writeCache(t, dir, refreshed)
	future := time.Now().Add(time.Minute)
	_ = os.Chtimes(c.Source, future, future)
	if c.Path() != path {
		t.Fatal("path moved")
	}
	if second, _ := os.ReadFile(path); !strings.Contains(string(second), "gpt-7-new") {
		t.Fatalf("a refreshed catalog was not copied: %s", second)
	}
	writeCache(t, dir, `{"models":`)
	later := future.Add(time.Minute)
	_ = os.Chtimes(c.Source, later, later)
	if c.Path() != path {
		t.Fatal("a broken refresh dropped the last good copy")
	}
}

// A parity turn starts the child with the copy, gives it the client's
// instructions as they are (none here) and the client's tools as plain
// functions.
func TestParityTurnSendsWhatTheClientSent(t *testing.T) {
	for _, cache := range []bool{false, true} {
		r, home := fakeRunner(t, "ok")
		r.ForkCache = cache
		writeCache(t, home, cachedCatalog)
		r.Catalog = &ParityCatalog{Source: filepath.Join(home, "models_cache.json"), Dir: home}
		req, err := ParseRequest([]byte(`{"model":"gpt-6-luna","tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object"}}}],
			"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(context.Background(), req, nil); err != nil {
			t.Fatal(err)
		}
		args, _, _, _ := readStarted(t, home)
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "model_catalog_json=") || strings.Contains(joined, "direct_only_tool_namespaces") || !strings.Contains(joined, "--disable code_mode_host") {
			t.Fatalf("cache=%t: child args = %s", cache, joined)
		}
		var ts map[string]any
		b, _ := os.ReadFile(filepath.Join(home, "thread_start.json"))
		_ = json.Unmarshal(b, &ts)
		specs, _ := ts["dynamicTools"].([]any)
		fn, _ := firstMap(specs)
		if base, ok := ts["baseInstructions"]; !ok || base != "" {
			t.Errorf("cache=%t: baseInstructions = %v, want the client's (none)", cache, base)
		}
		if len(specs) != 1 || fn["type"] != "function" || fn["name"] != "get_weather" {
			t.Errorf("cache=%t: dynamicTools = %v, want get_weather as a plain function", cache, ts["dynamicTools"])
		}
	}
}

// service_tier priority (or its legacy name fast) reaches the child; the API's
// other tiers run as the plan's default.
func TestServiceTierPriorityReachesTheChild(t *testing.T) {
	for body, want := range map[string]string{
		`"service_tier":"priority",`: "priority", `"service_tier":"fast",`: "priority",
		`"service_tier":"flex",`: "", `"service_tier":"auto",`: "", ``: "",
	} {
		req, err := ParseRequest([]byte(`{"model":"m",` + body + `"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil || req.ServiceTier != want {
			t.Errorf("%s → %q (err %v), want %q", body, req.ServiceTier, err, want)
		}
	}
	r, home := fakeRunner(t, "ok")
	req := simpleRequest()
	req.ServiceTier = "priority"
	if _, err := r.Run(context.Background(), req, nil); err != nil {
		t.Fatal(err)
	}
	if args, _, _, _ := readStarted(t, home); !strings.Contains(strings.Join(args, " "), `-c service_tier="priority"`) {
		t.Fatalf("child args lack the tier: %v", args)
	}
}
