package reviewpolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func bindBaseRef(p *Packet, ref string) {
	p.Target.BaseRef = ref
	p.Review.Target = p.Target
	for i := range p.Checks {
		p.Checks[i].Target = p.Target
	}
}

func TestBaseRefTargetBinding(t *testing.T) {
	for _, ref := range []string{"", "main", "release/1", "Release", "release/v1.2", "@", "-main", "main ", " main", "main\n", "a..b", "a@{b", "a.lock", ".main", "a/", "/a", "a//b", "a/.b", "a/b.lock", "a.", "a~b", "a^b", "a:b", "a?b", "a*b", "a[b", `a\b`} {
		t.Run(ref, func(t *testing.T) {
			policy, p, now := fixture()
			bindBaseRef(&p, ref)
			wantPass := ref == "" || ref == "main" || ref == "release/1" || ref == "Release" || ref == "release/v1.2"
			if err := ValidateTarget(p.Target, policy); (err == nil) != wantPass {
				t.Fatalf("ValidateTarget(%q): %v", ref, err)
			}
			if out := Evaluate(policy, p, now); (out.Decision == "evidence_passed") != wantPass {
				t.Fatalf("ref %q: %+v", ref, out)
			}
		})
	}
	for _, mode := range []string{"check-missing", "check-other", "review-missing", "review-other"} {
		t.Run(mode, func(t *testing.T) {
			policy, p, now := fixture()
			bindBaseRef(&p, "main")
			switch mode {
			case "check-missing":
				p.Checks[0].Target.BaseRef = ""
			case "check-other":
				p.Checks[0].Target.BaseRef = "release/1"
			case "review-missing":
				p.Review.Target.BaseRef = ""
			case "review-other":
				p.Review.Target.BaseRef = "release/1"
			}
			if out := Evaluate(policy, p, now); out.Decision != "blocked" {
				t.Fatalf("unbound evidence passed: %+v", out)
			}
		})
	}
}

// Captured before BaseRef was added: pin SHA-only archive interpretation too.
func TestLegacyBaseOnlyPacketCompatibility(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy-base-only.json")
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Policy Policy `json:"policy"`
		Packet Packet `json:"packet"`
		Result Result `json:"result"`
	}
	if err := DecodeJSON(bytes.NewReader(raw), &legacy); err != nil {
		t.Fatal(err)
	}
	got := Evaluate(legacy.Policy, legacy.Packet, legacy.Result.EvaluatedAt)
	if !reflect.DeepEqual(got, legacy.Result) || got.PacketSHA256 != "4c9f087f9e32c90df0a956f9bb3a6f3b7d7b6dccd904b7da9432c9c1ba99a025" || got.PolicySHA256 != "ab7785e569141883c8eabfbf7f0b983b33f0177c167c20cc7e67c40cfa76c0f9" {
		t.Fatalf("legacy SHA-only record changed: %+v", got)
	}
	marshaled, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(marshaled, []byte(`"base_ref"`)) {
		t.Fatal("empty base ref must stay omitted")
	}
	bindBaseRef(&legacy.Packet, "main")
	bound := Evaluate(legacy.Policy, legacy.Packet, legacy.Result.EvaluatedAt)
	if bound.Decision != "evidence_passed" || bound.PacketSHA256 == got.PacketSHA256 || bound.PolicySHA256 != got.PolicySHA256 {
		t.Fatalf("branch not digest-bound: %+v", bound)
	}
	bindBaseRef(&legacy.Packet, "release/1")
	retargeted := Evaluate(legacy.Policy, legacy.Packet, legacy.Result.EvaluatedAt)
	if retargeted.Decision != "evidence_passed" || retargeted.PacketSHA256 == bound.PacketSHA256 {
		t.Fatalf("retarget left digest unchanged: %+v", retargeted)
	}
}

func TestDecodeBaseRef(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		invalid          bool
	}{
		{"bound", `{"base_ref":"main"}`, "main", false},
		{"empty", `{"base_ref":""}`, "", false},
		{"null", `{"base_ref":null}`, "", false},
		{"absent", `{}`, "", false},
		{"duplicate", `{"base_ref":"main","base_ref":"main"}`, "", true},
		{"case", `{"Base_Ref":"main"}`, "", true},
		{"unknown", `{"base_branch":"main"}`, "", true},
		{"number", `{"base_ref":1}`, "", true},
		{"bool", `{"base_ref":true}`, "", true},
		{"array", `{"base_ref":[]}`, "", true},
		{"object", `{"base_ref":{}}`, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var target Target
			err := DecodeJSON(strings.NewReader(tc.body), &target)
			if (err != nil) != tc.invalid || (!tc.invalid && target.BaseRef != tc.want) {
				t.Fatalf("decode target=%+v err=%v", target, err)
			}
		})
	}
}
