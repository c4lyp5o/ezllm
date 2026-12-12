package store

import "testing"

// base_url is parsed, not prefix-checked: credentials in URLs, missing
// hosts, fragments and whitespace are refused at save time. Custom header
// names/values that would inject or fail at send time are refused too.
func TestValidateAccountBaseURLAndHeaders(t *testing.T) {
	base := AccountInput{Name: "A", Namespace: "a", Kind: "openai-compatible",
		BaseURL: "https://api.example.com/v1", Enabled: boolp(true)}
	good := []string{
		"https://api.example.com/v1",
		"http://127.0.0.1:11434/v1", // loopback bridges are legitimate http
		"http://192.168.1.50:8080",
		"https://example.com:8443/path?x=1",
	}
	for _, u := range good {
		in := base
		in.BaseURL = u
		if err := ValidateAccountInput(in); err != nil {
			t.Errorf("base_url %q rejected: %v", u, err)
		}
	}
	bad := []string{
		"ftp://example.com",
		"https://",                      // no host
		"https://user:pass@example.com", // embedded credentials
		"https://example.com/v1#frag",
		"https://exam ple.com",
		"https://example.com/\r\nX-Injected: 1",
		"example.com/v1",
		"",
	}
	for _, u := range bad {
		in := base
		in.BaseURL = u
		if err := ValidateAccountInput(in); err == nil {
			t.Errorf("base_url %q accepted, want rejection", u)
		}
	}
	// Custom headers: token names, no CR/LF or controls in values.
	in := base
	in.CustomHeaders = map[string]string{"X-Odd_Name": "ok", "Authorization": "Bearer x"}
	if err := ValidateAccountInput(in); err != nil {
		t.Errorf("valid custom headers rejected: %v", err)
	}
	for name, val := range map[string]string{
		"Bad Name":        "v",
		"Bad\r\nInjected": "v",
		"X-Ok":            "a\r\nInjected: 1",
		"X-Ok2":           "a\x00b",
	} {
		in.CustomHeaders = map[string]string{name: val}
		if err := ValidateAccountInput(in); err == nil {
			t.Errorf("custom header %q=%q accepted, want rejection", name, val)
		}
	}
}

func boolp(b bool) *bool { return &b }

// sticky_idle_s is multiplied by time.Second in the router: values around
// 9.2e9 would overflow time.Duration negative and silently un-stick every
// request. Validation caps it at a year (and still rejects negatives).
func TestValidateComboStickyIdleBCaps(t *testing.T) {
	base := Combo{Name: "c", Strategy: "sticky_last_good", ContextSize: 1000,
		Hops: []ComboHop{{AccountID: 1, ModelID: "m"}}}
	for _, s := range []int{0, 1, 1800, MaxStickyIdleS} {
		c := base
		c.StickyIdleS = s
		if err := ValidateCombo(c); err != nil {
			t.Errorf("sticky_idle_s=%d rejected: %v", s, err)
		}
	}
	for _, s := range []int{-1, MaxStickyIdleS + 1, 9_223_372_036} {
		c := base
		c.StickyIdleS = s
		if err := ValidateCombo(c); err == nil {
			t.Errorf("sticky_idle_s=%d accepted, want rejection", s)
		}
	}
}
