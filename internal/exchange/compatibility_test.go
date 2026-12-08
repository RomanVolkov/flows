package exchange

import "testing"

func TestActionBundleEngineBounds(t *testing.T) {
	for version, want := range map[string]bool{
		"v1.3.2":        false,
		"1.3.3":         true,
		"v1.3.3-beta.1": false,
		"v1.4.0":        true,
		"v2.0.0":        false,
		"dev":           true,
	} {
		if got := engineCompatible(version, actionsEngineRange); got != want {
			t.Errorf("%s compatible = %t, want %t", version, got, want)
		}
	}
	if !engineCompatible("v1.3.2", legacyEngineRange) {
		t.Fatal("legacy bundle no longer compatible")
	}
}
