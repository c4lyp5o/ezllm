package store

import "testing"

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
