package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTemp writes a config body to a temp file and returns its path.
func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const validYAML = `
listen: "127.0.0.1:20129"
data_dir: ./data
providers:
  demo-main:
    namespace: demo
    kind: opencode-go
    base_url: https://opencode.ai/zen/go/v1
    keys: [{ label: primary }]
ledger:
  batch_size: 16
  batch_wait: 100ms
`

func TestLoadValid(t *testing.T) {
	cfg, err := Load(writeTemp(t, validYAML))
	if err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}
	if cfg.DataDir != "./data" {
		t.Errorf("data_dir = %q", cfg.DataDir)
	}
	if cfg.MaxBodyMiB != 32 {
		t.Errorf("max_body_mib default = %d, want 32", cfg.MaxBodyMiB)
	}
	if cfg.Retry.Retries != 3 {
		t.Errorf("retry defaults = %d, want 3", cfg.Retry.Retries)
	}
	if cfg.UpstreamTimeout != 0 {
		t.Errorf("upstream_timeout default = %v, want 0 (unbounded for streaming)", cfg.UpstreamTimeout)
	}
	if cfg.UpstreamHeaderTimeout != 0 {
		t.Errorf("upstream_header_timeout default = %v, want 0 (off)", cfg.UpstreamHeaderTimeout)
	}
	if cfg.Ledger.BatchSize != 16 || cfg.LedgerBatchWait != 100*time.Millisecond {
		t.Errorf("ledger = %+v / %v", cfg.Ledger, cfg.LedgerBatchWait)
	}
	if cfg.Cooldown.On429 != "60s" || cfg.Cooldown.MaxPerKey != 3 {
		t.Errorf("cooldown defaults = %+v", cfg.Cooldown)
	}
	// The derived durations are what the dispatcher actually consumes — the
	// string fields alone being correct is what let this config sit dead for so
	// long, validated but read by nobody.
	if cfg.CooldownOn429 != 60*time.Second || cfg.CooldownOn5xx != 60*time.Second {
		t.Errorf("derived cooldown = %v / %v, want 60s / 60s", cfg.CooldownOn429, cfg.CooldownOn5xx)
	}
	if ns := cfg.Namespace("demo-main"); ns != "demo" {
		t.Errorf("namespace = %q, want demo", ns)
	}
	if !cfg.Providers["demo-main"].RequiresSession() {
		t.Error("opencode-go should default to requiring session headers")
	}
	if names := cfg.ProviderNames(); len(names) != 1 || names[0] != "demo-main" {
		t.Errorf("ProviderNames = %v", names)
	}
}

func TestLoadReportsEveryProblemAtOnce(t *testing.T) { // nothing set
	yaml := `
client_tokens:
providers:
  p1:
    kind: not-a-kind
    base_url: not-a-url
    keys: []
`
	_, err := Load(writeTemp(t, yaml))
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	for _, want := range []string{
		"base_url must be an absolute",
		`unknown kind "not-a-kind"`,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error missing %q\ngot:\n%s", want, msg)
		}
	}
	// "p1" IS a valid namespace (defaults to the provider map key), so it must
	// NOT appear as a namespace error here.
	if strings.Contains(msg, "namespace") {
		t.Errorf("p1 is a valid namespace; unexpected namespace error:\n%s", msg)
	}
}

// A namespace containing '/' would collide with the <namespace>/<model> routing
// form — it must be rejected, not silently accepted.
func TestNamespaceRejectsSlashAndBadForm(t *testing.T) {
	for _, ns := range []string{"has/slash", "UPPER", "-leading", "a b", strings.Repeat("x", 33)} {
		yaml := `
providers:
  p1:
    namespace: "` + ns + `"
    kind: openai-compatible
    base_url: https://x.example/v1
    keys: [{ env: K }]
`
		_, err := Load(writeTemp(t, yaml))
		if err == nil {
			t.Errorf("namespace %q should be rejected", ns)
			continue
		}
		if !strings.Contains(err.Error(), "namespace") {
			t.Errorf("namespace %q: error should mention namespace, got %v", ns, err)
		}
	}
}

func TestNamespaceAcceptsValidForms(t *testing.T) {
	for _, ns := range []string{"demo", "initech", "a", "x_1", "abc-123_x", strings.Repeat("y", 32)} {
		yaml := `
providers:
  p1:
    namespace: "` + ns + `"
    kind: openai-compatible
    base_url: https://x.example/v1
    keys: [{ env: K }]
`
		if _, err := Load(writeTemp(t, yaml)); err != nil {
			t.Errorf("namespace %q should be valid: %v", ns, err)
		}
	}
}

// Two accounts claiming one namespace would make routing ambiguous.
func TestDuplicateNamespaceRejected(t *testing.T) {
	yaml := `
providers:
  p1: { namespace: same, kind: openai-compatible, base_url: https://a/v1, keys: [{env: K}] }
  p2: { namespace: same, kind: openai-compatible, base_url: https://b/v1, keys: [{env: K}] }
`
	_, err := Load(writeTemp(t, yaml))
	if err == nil || !strings.Contains(err.Error(), "already used by") {
		t.Fatalf("duplicate namespace must be rejected, got %v", err)
	}
}

func TestKindValidation(t *testing.T) {
	for _, kind := range []string{"opencode-go", "openai-compatible", "anthropic-compatible"} {
		yaml := `
providers: { p1: { kind: ` + kind + `, base_url: https://x/v1, keys: [{env: K}] } }
`
		if _, err := Load(writeTemp(t, yaml)); err != nil {
			t.Errorf("kind %q should be valid: %v", kind, err)
		}
	}
	for _, kind := range []string{"", "openai", "OpenAI-Compatible"} {
		yaml := `
providers: { p1: { kind: "` + kind + `", base_url: https://x/v1, keys: [{env: K}] } }
`
		if _, err := Load(writeTemp(t, yaml)); err == nil {
			t.Errorf("kind %q should be rejected", kind)
		}
	}
}

// base_url must not end in '/' — the adapter appends paths, so a trailing slash
// would produce '//chat/completions'.
func TestBaseURLTrailingSlashRejected(t *testing.T) {
	yaml := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1/, keys: [{env: K}] } }
`
	if _, err := Load(writeTemp(t, yaml)); err == nil || !strings.Contains(err.Error(), "must not end in '/'") {
		t.Fatalf("trailing slash must be rejected, got %v", err)
	}
}

func TestRequiresSessionDefaultsPerKind(t *testing.T) {
	// opencode-go defaults to true (verified: missing header -> 400 MissingSessionID)
	cfg, err := Load(writeTemp(t, `
providers: { p1: { kind: opencode-go, base_url: https://x/v1, keys: [{env: K}] } }
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Providers["p1"].RequiresSession() {
		t.Error("opencode-go must default to requiring a session header")
	}
	// others default false
	cfg, err = Load(writeTemp(t, `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, keys: [{env: K}] } }
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Providers["p1"].RequiresSession() {
		t.Error("openai-compatible must not require session headers by default")
	}
	// explicit override wins
	cfg, err = Load(writeTemp(t, `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, requires_session_header: true, keys: [{env: K}] } }
`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Providers["p1"].RequiresSession() {
		t.Error("explicit requires_session_header: true must win")
	}
}

func TestUpstreamTimeoutAndBodyCap(t *testing.T) {
	yaml := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, keys: [{env: K}] } }
upstream_timeout: 90s
max_body_mib: 8
`
	cfg, err := Load(writeTemp(t, yaml))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UpstreamTimeout != 90*time.Second {
		t.Errorf("upstream_timeout = %v", cfg.UpstreamTimeout)
	}
	if cfg.MaxBodyMiB != 8 {
		t.Errorf("max_body_mib = %d", cfg.MaxBodyMiB)
	}
	if _, err := Load(writeTemp(t, strings.Replace(yaml, "90s", "notaduration", 1))); err == nil {
		t.Error("bad upstream_timeout must be rejected")
	}
	if _, err := Load(writeTemp(t, strings.Replace(yaml, "max_body_mib: 8", "max_body_mib: 9999", 1))); err == nil {
		t.Error("absurd max_body_mib must be rejected")
	}
}

func TestLedgerValidation(t *testing.T) {
	prov := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, keys: [{env: K}] } }
`
	if _, err := Load(writeTemp(t, prov+"ledger:\n  batch_size: 99999\n")); err == nil {
		t.Error("absurd batch_size must be rejected")
	}
	if _, err := Load(writeTemp(t, prov+"ledger:\n  batch_wait: 1ms\n")); err == nil {
		t.Error("batch_wait below 10ms must be rejected")
	}
	if _, err := Load(writeTemp(t, prov+"ledger:\n  batch_wait: nonsense\n")); err == nil {
		t.Error("bad batch_wait must be rejected")
	}
}

func TestQuotaModeValidation(t *testing.T) {
	for _, m := range []string{"probe", "percent", "money", "tokens", "none"} {
		yaml := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, quota_mode: ` + m + `, keys: [{env: K}] } }
`
		if _, err := Load(writeTemp(t, yaml)); err != nil {
			t.Errorf("quota_mode %q should be valid: %v", m, err)
		}
	}
	yaml := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, quota_mode: bogus, keys: [{env: K}] } }
`
	if _, err := Load(writeTemp(t, yaml)); err == nil {
		t.Error("bogus quota_mode must be rejected")
	}
}

func TestProbeDelayRange(t *testing.T) {
	yaml := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, probe_delay_ms: 99999, keys: [{env: K}] } }
`
	if _, err := Load(writeTemp(t, yaml)); err == nil {
		t.Error("probe_delay_ms above 10000 must be rejected (it exists to pace probing, not stall it)")
	}
}

func TestListenValidation(t *testing.T) {
	prov := `
providers: { p1: { kind: openai-compatible, base_url: https://x/v1, keys: [{env: K}] } }
`
	for _, bad := range []string{"nohostport", "127.0.0.1:"} {
		if _, err := Load(writeTemp(t, "listen: \""+bad+"\"\n"+prov)); err == nil {
			t.Errorf("listen %q must be rejected", bad)
		}
	}
	// default applies when omitted
	cfg, err := Load(writeTemp(t, prov))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != DefaultListen {
		t.Errorf("listen default = %q, want %q", cfg.Listen, DefaultListen)
	}
	if cfg.DataDir != DefaultDataDir {
		t.Errorf("data_dir default = %q, want %q", cfg.DataDir, DefaultDataDir)
	}
}

func TestSecurityRequestLimitsAreBounded(t *testing.T) {
	cfg, err := Load(writeTemp(t, "providers: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RequestLimits.GlobalInflight != 32 || cfg.RequestLimits.PerClientInflight != 8 || cfg.RequestLimits.BodyMemoryMiB != 256 {
		t.Fatalf("%+v", cfg.RequestLimits)
	}
	for _, value := range []string{
		"global_inflight: 0", "per_client_inflight: -1", "body_memory_mib: 0", "global_inflight: 4097", "body_memory_mib: 16", "global_inflight: 1\n  per_client_inflight: 2",
	} {
		if _, err := Load(writeTemp(t, "request_limits:\n  "+value+"\nproviders: {}\n")); err == nil {
			t.Fatalf("accepted unsafe limits %q", value)
		}
	}
	// Only global_inflight set below the per-client default: the default clamps.
	cfg, err = Load(writeTemp(t, "request_limits:\n  global_inflight: 4\nproviders: {}\n"))
	if err != nil || cfg.RequestLimits.GlobalInflight != 4 || cfg.RequestLimits.PerClientInflight != 4 {
		t.Fatalf("global_inflight alone should clamp the per-client default: %+v %v", cfg.RequestLimits, err)
	}
	cfg, err = Load(writeTemp(t, "request_limits:\n  global_inflight: 16\n  per_client_inflight: 4\n  body_memory_mib: 64\nproviders: {}\n"))
	if err != nil || cfg.RequestLimits.GlobalInflight != 16 || cfg.RequestLimits.PerClientInflight != 4 || cfg.RequestLimits.BodyMemoryMiB != 64 {
		t.Fatalf("%+v %v", cfg, err)
	}
}

// retry.retries: 0 turns retries off, as docs/API.md says; only a missing key
// takes the default.
func TestRetriesZeroMeansNone(t *testing.T) {
	for yaml, want := range map[string]int{"retry:\n  retries: 0\n": 0, "retry:\n  retries: 2\n": 2, "listen: 127.0.0.1:20129\n": 3} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(p)
		if err != nil || cfg.Retry.Retries != want {
			t.Errorf("%q: retries = %d, %v; want %d", yaml, cfg.Retry.Retries, err, want)
		}
	}
}
