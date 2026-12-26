package config

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	meshkiterrors "github.com/meshery/meshkit/errors"
)

// specMember is one top-level tier-config member. The spec test builds every
// tier-config from these parts, so it knows the expected outcome from how the
// input was built instead of asking the code under test.
type specMember struct {
	text string
	// depthKey: the member name decodes, case-insensitively, to depth.
	depthKey bool
	// depth: for a depthKey member, the depth map its value applies, or nil
	// when the value is invalid (null included: a null is not an omission).
	depth map[string]DiscoveryDepth
	// breaksTier: the member alone makes an otherwise valid tier-config invalid.
	breaksTier bool
	// field and lateCheck: a value checked after decoding, such as an
	// unsupported mode, is replaced by a later member of the same field, as
	// encoding/json keeps the last value. A type error or unknown field is
	// reported whatever follows it.
	field     string
	lateCheck bool
	// mentionsDepth: the word depth appears, escaped or not, but not as the
	// member name.
	mentionsDepth bool
}

type specOutcome int

const (
	outcomeApplied  specOutcome = iota // tier-config applied
	outcomeIgnored                     // reported, ignored, whitelist kept
	outcomeRejected                    // the whole watch-list rejected
)

func (o specOutcome) String() string {
	return [...]string{"applied", "ignored", "rejected"}[o]
}

const (
	specFieldMode  = "mode"
	specFieldInfra = "enabledInfra"
)

// backslash builds JSON escapes: a Go source escape would decode first.
const backslash = "\\"

func specMembers() []specMember {
	shallowCM := map[string]DiscoveryDepth{testConfigMapsPipeline: DiscoveryDepthShallow}
	fullSecrets := map[string]DiscoveryDepth{testSecretsPipeline: DiscoveryDepthFull}
	members := []specMember{
		{text: `"mode":"tiered"`, field: specFieldMode},
		{text: `"mode":"bogus"`, field: specFieldMode, breaksTier: true, lateCheck: true},
		{text: `"mode":"depth"`, field: specFieldMode, breaksTier: true, lateCheck: true, mentionsDepth: true},
		{text: `"mode":"d` + backslash + `u0065pth"`, field: specFieldMode, breaksTier: true, lateCheck: true, mentionsDepth: true},
		{text: `"mode":5`, field: specFieldMode, breaksTier: true},
		{text: `"enabledInfra":["depth"]`, field: specFieldInfra, mentionsDepth: true},
		{text: `"enabledInfra":["istio","istio"]`, field: specFieldInfra, breaksTier: true, lateCheck: true},
		{text: `"enabledInfra":{"depth":"x"}`, field: specFieldInfra, breaksTier: true, mentionsDepth: true},
		{text: `"extra":"depth"`, field: "extra", breaksTier: true, mentionsDepth: true},
	}
	keys := []string{
		`"depth"`, `"Depth"`, `"DEPTH"`,
		`"d` + backslash + `u0065pth"`, `"` + backslash + `u0044EPTH"`,
	}
	values := []struct {
		text  string
		depth map[string]DiscoveryDepth
	}{
		{`{"configmaps.v1.":"shallow"}`, shallowCM},
		{`{"secrets.v1.":"full"}`, fullSecrets},
		{`{}`, map[string]DiscoveryDepth{}},
		{`{"configmaps.v1.":"deep"}`, nil},
		{`{"configmaps.v1.":null}`, nil},
		{`{"configmaps.v1.":"shallow","configmaps.v1.":"full"}`, nil},
		{`null`, nil},
		{`"shallow"`, nil},
	}
	for _, key := range keys {
		for _, value := range values {
			members = append(members, specMember{text: key + ":" + value.text, depthKey: true, depth: value.depth})
		}
	}
	return members
}

// specSyntaxErrors turn a valid object body into invalid JSON at a known spot.
var specSyntaxErrors = []struct {
	name  string
	apply func(body []string) string
}{
	{"none", func(body []string) string { return "{" + strings.Join(body, ",") + "}" }},
	{"leading comma", func(body []string) string { return "{," + strings.Join(body, ",") + "}" }},
	{"double comma", func(body []string) string { return "{" + body[0] + ",," + strings.Join(body[1:], ",") + "}" }},
	{"missing brace", func(body []string) string { return "{" + strings.Join(body, ",") }},
	{"trailing data", func(body []string) string { return "{" + strings.Join(body, ",") + "}{}" }},
	{"unclosed string", func(body []string) string { return `{"mode":"tiered,` + strings.Join(body, ",") + "}" }},
	{"unquoted", func(body []string) string { return strings.ReplaceAll("{"+strings.Join(body, ",")+"}", `"`, "") }},
	{"single quotes", func(body []string) string { return strings.ReplaceAll("{"+strings.Join(body, ",")+"}", `"`, "'") }},
	{"byte order mark", func(body []string) string { return "\ufeff{" + strings.Join(body, ",") + "}" }},
}

// expectedOutcome is the spec for depth in tier-config. Dropping a tier-config
// that declares depth would revert its shallow kinds to full, so any doubt
// about depth rejects the watch-list; a tier-config without depth keeps the
// legacy behavior, where its errors are reported and ignored.
func expectedOutcome(members []specMember, syntaxErr bool) (specOutcome, string, map[string]DiscoveryDepth) {
	var depths []specMember
	for _, m := range members {
		if m.depthKey {
			depths = append(depths, m)
		}
	}
	broken := syntaxErr || anyBreaksTier(members)
	if len(depths) == 0 {
		return expectedWithoutDepth(members, broken, syntaxErr)
	}
	switch {
	case len(depths) > 1:
		return outcomeRejected, "repeated depth member", nil
	case depths[0].depth == nil:
		return outcomeRejected, "invalid depth value", nil
	case broken:
		return outcomeRejected, "depth in an invalid tier-config", nil
	default:
		return outcomeApplied, "valid depth", depths[0].depth
	}
}

func expectedWithoutDepth(members []specMember, broken, syntaxErr bool) (specOutcome, string, map[string]DiscoveryDepth) {
	mentioned := slices.ContainsFunc(members, func(m specMember) bool { return m.mentionsDepth })
	switch {
	case syntaxErr && mentioned:
		// Invalid JSON has no reliable keys, values or nesting, so any mention
		// of depth in it counts as declaring depth.
		return outcomeRejected, "depth mentioned in invalid JSON", nil
	case broken:
		return outcomeIgnored, "invalid tier-config without depth", nil
	default:
		return outcomeApplied, "valid without depth", nil
	}
}

func anyBreaksTier(members []specMember) bool {
	for i, m := range members {
		if m.breaksTier && (!m.lateCheck || !replacedLater(members[i+1:], m.field)) {
			return true
		}
	}
	return false
}

func replacedLater(rest []specMember, field string) bool {
	for _, m := range rest {
		if m.field == field {
			return true
		}
	}
	return false
}

// specInput is one generated tier-config with its expected result.
type specInput struct {
	tierConfig string
	syntax     string
	want       specOutcome
	rule       string
	wantDepth  map[string]DiscoveryDepth
}

// specInputs returns every combination of one or two members, each with every
// kind of syntax error, plus every non-depth member followed by two depth
// members, which is where a later member can hide an earlier one.
func specInputs() []specInput {
	members := specMembers()
	var inputs []specInput
	add := func(syntaxes int, combo ...specMember) {
		body := make([]string, len(combo))
		for i, m := range combo {
			body[i] = m.text
		}
		for _, syntax := range specSyntaxErrors[:syntaxes] {
			if syntax.name == "double comma" && len(body) < 2 {
				continue // needs two members to sit between
			}
			in := specInput{tierConfig: syntax.apply(body), syntax: syntax.name}
			in.want, in.rule, in.wantDepth = expectedOutcome(combo, syntax.name != "none")
			inputs = append(inputs, in)
		}
	}
	for _, a := range members {
		add(len(specSyntaxErrors), a)
		for _, b := range members {
			add(len(specSyntaxErrors), a, b)
		}
	}
	isDepth := func(m specMember) bool { return m.depthKey }
	first := slices.DeleteFunc(slices.Clone(members), isDepth)
	depths := slices.DeleteFunc(slices.Clone(members), func(m specMember) bool { return !isDepth(m) })
	for _, a := range first {
		for _, b := range depths {
			for _, c := range depths {
				add(1, a, b, c)
			}
		}
	}
	return inputs
}

// TestTierConfigDepthSpec checks every generated tier-config against the
// expected outcome.
func TestTierConfigDepthSpec(t *testing.T) {
	var reported bool
	prevReporter := tierConfigErrorReporter
	prevIgnored := ignoredDepthReporter
	tierConfigErrorReporter = func(error) { reported = true }
	ignoredDepthReporter = func(string, string) {}
	t.Cleanup(func() {
		tierConfigErrorReporter = prevReporter
		ignoredDepthReporter = prevIgnored
	})

	inputs := specInputs()
	failures := map[string][]string{}
	for _, in := range inputs {
		reported = false
		cfg, err := PopulateConfigsFromMap(map[string]string{
			testWhitelistKey: testDepthWhitelist,
			TierConfigKey:    in.tierConfig,
		})
		if problem := checkOutcome(in, cfg, err, reported); problem != "" {
			key := fmt.Sprintf("rule %q: %s", in.rule, problem)
			failures[key] = append(failures[key], fmt.Sprintf("%q [%s]", in.tierConfig, in.syntax))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(failures)) {
		failed := failures[key]
		t.Errorf("%s: %d of %d inputs, for example:\n    %s",
			key, len(failed), len(inputs), strings.Join(failed[:min(len(failed), 8)], "\n    "))
	}
}

// checkOutcome returns what is wrong with a result, or "" when it is as expected.
func checkOutcome(in specInput, cfg *MeshsyncConfig, err error, reported bool) string {
	got, problem := classifyOutcome(cfg, err, reported)
	switch {
	case problem != "":
		return problem
	case got != in.want:
		return fmt.Sprintf("want %s, got %s", in.want, got)
	case got == outcomeApplied && !sameSpecDepth(cfg.Discovery.Depth, in.wantDepth):
		return fmt.Sprintf("applied depth %v, want %v", cfg.Discovery.Depth, in.wantDepth)
	default:
		return ""
	}
}

func classifyOutcome(cfg *MeshsyncConfig, err error, reported bool) (specOutcome, string) {
	switch {
	case err != nil:
		if code := meshkiterrors.GetCode(err); code != ErrInitConfigCode {
			return outcomeRejected, "unexpected error code " + code
		}
		return outcomeRejected, ""
	case reported && cfg.Discovery != nil:
		return outcomeIgnored, "reported but applied"
	case reported:
		return outcomeIgnored, ""
	case cfg.Discovery == nil:
		return outcomeIgnored, "dropped without a report"
	default:
		return outcomeApplied, ""
	}
}

func sameSpecDepth(got, want map[string]DiscoveryDepth) bool {
	return maps.Equal(got, want) || (len(got) == 0 && len(want) == 0)
}
