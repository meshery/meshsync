package config

import (
	"encoding/json"
	"testing"
)

// FuzzTierConfigDepthNeverDropped checks the fail-safe rule for depth: when
// Go's JSON decoder sees a depth key in tier-config, a reload never drops the
// tier-config, because that would silently revert its shallow kinds to full.
// Either the whole watch-list is rejected, or the tier-config is applied with
// only full and shallow depths. Startup never fails because of a tier-config.
func FuzzTierConfigDepthNeverDropped(f *testing.F) {
	for _, seed := range []string{
		`{"mode":"tiered","depth":{"configmaps.v1.":"shallow"}}`,
		`{"mode":"whitelist-blacklist","Depth":{"secrets.v1.":"shallow","configmaps.v1.":"full"}}`,
		`{"mode":"bogus","depth":{"configmaps.v1.":"deep"}}`,
		`{"mode":5,"depth":{"configmaps.v1.":false}}`,
		`{"mode":"tiered","enabledInfra":["istio","istio"],"depth":{"configmaps.v1.":"shallow"}}`,
		`{"mode":"tiered","depth":{"configmaps.v1.":null}}`,
		`{"mode":"tiered","depth":{"configmaps.v1.":"shallow","configmaps.v1.":"full"}}`,
		`{"mode":"tiered","depth":{"configmaps.v1.":"shallow"},"DEPTH":{"configmaps.v1.":"full"}}`,
		`{"mode":"tiered","depth":null}`,
		`{"disabledInfra":[""],"depth":{}}`,
	} {
		f.Add(seed)
	}
	// Escaped keys are built here: Go source escapes would decode before the
	// fuzzer sees them.
	f.Add(`{"mode":"bogus","d` + "\\" + `u0065pth":{"configmaps.v1.":"deep"}}`)
	f.Add(`{"mode":5,"D` + "\\" + `u0045PTH":{"configmaps.v1.":"shallow"}}`)

	var reported bool
	prevReporter := tierConfigErrorReporter
	prevIgnored := ignoredDepthReporter
	tierConfigErrorReporter = func(error) { reported = true }
	ignoredDepthReporter = func(string, string) {}
	f.Cleanup(func() {
		tierConfigErrorReporter = prevReporter
		ignoredDepthReporter = prevIgnored
	})

	f.Fuzz(func(t *testing.T, tierConfig string) {
		// json.Unmarshal matches the depth field exactly as decodeTierConfig
		// does, escapes and case-insensitivity included. Inputs that are not
		// valid JSON are covered by the table tests instead.
		var probe struct{ Depth json.RawMessage }
		if json.Unmarshal([]byte(tierConfig), &probe) != nil || len(probe.Depth) == 0 {
			return
		}
		reported = false
		data := map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    tierConfig,
		}
		cfg, err := populateConfigsFromMap(data, true)
		if err != nil {
			requireStartupAccepts(t, data)
			return
		}
		if reported || cfg.Discovery == nil {
			t.Fatalf("tier-config %q declares depth but was dropped as non-fatal", tierConfig)
		}
		for name, depth := range cfg.Discovery.Depth {
			if depth != DiscoveryDepthFull && depth != DiscoveryDepthShallow {
				t.Fatalf("tier-config %q applied depth %q for %q", tierConfig, depth, name)
			}
		}
	})
}

// requireStartupAccepts fails t if startup returns an error for data, whose
// tier-config a reload rejects.
func requireStartupAccepts(t *testing.T, data map[string]string) {
	t.Helper()
	if _, err := populateConfigsFromMap(data, false); err != nil {
		t.Fatalf("tier-config %q failed startup: %v", data[TierConfigKey], err)
	}
}
