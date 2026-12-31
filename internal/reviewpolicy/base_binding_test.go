package reviewpolicy

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
)

func bindBase(p *Packet, base string) {
	p.Target.BaseSHA = base
	p.Review.Target = p.Target
	for i := range p.Checks {
		p.Checks[i].Target = p.Target
	}
}

func TestBaseTargetBinding(t *testing.T) {
	for _, mode := range []string{"legacy", "bound", "short", "uppercase", "zero", "sha256", "nonhex", "check-missing", "check-other", "review-missing", "review-other"} {
		t.Run(mode, func(t *testing.T) {
			policy, p, now := fixture()
			if mode != "legacy" {
				bindBase(&p, strings.Repeat("c", 40))
			}
			switch mode {
			case "short":
				bindBase(&p, "abc")
			case "uppercase":
				bindBase(&p, strings.Repeat("C", 40))
			case "zero":
				bindBase(&p, strings.Repeat("0", 40))
			case "sha256":
				bindBase(&p, strings.Repeat("c", 64))
			case "nonhex":
				bindBase(&p, strings.Repeat("z", 40))
			case "check-missing":
				p.Checks[0].Target.BaseSHA = ""
			case "check-other":
				p.Checks[0].Target.BaseSHA = strings.Repeat("d", 40)
			case "review-missing":
				p.Review.Target.BaseSHA = ""
			case "review-other":
				p.Review.Target.BaseSHA = strings.Repeat("d", 40)
			}
			out := Evaluate(policy, p, now)
			pass := mode == "legacy" || mode == "bound"
			if (out.Decision == "evidence_passed") != pass {
				t.Fatalf("%s: %+v", mode, out)
			}
		})
	}
}

func TestLegacyBaseLessPacketCompatibility(t *testing.T) {
	raw, err := os.ReadFile("testdata/legacy-base-less.json")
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
	if !reflect.DeepEqual(got, legacy.Result) || got.PacketSHA256 != "d385b139a9828a87ce76e60b936cfa87daf2335b414594c1a5a71d1b4a5fd825" || got.PolicySHA256 != "ab7785e569141883c8eabfbf7f0b983b33f0177c167c20cc7e67c40cfa76c0f9" {
		t.Fatalf("legacy record changed: %+v", got)
	}
	marshaled, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(marshaled, []byte(`"base_sha"`)) {
		t.Fatal("empty base must stay omitted from legacy serialization")
	}
	bindBase(&legacy.Packet, strings.Repeat("c", 40))
	bound := Evaluate(legacy.Policy, legacy.Packet, legacy.Result.EvaluatedAt)
	if bound.Decision != "evidence_passed" || bound.PacketSHA256 == got.PacketSHA256 || bound.PolicySHA256 != got.PolicySHA256 {
		t.Fatalf("base not digest-bound: %+v", bound)
	}
}

func TestDecodeBaseSHA(t *testing.T) {
	base := strings.Repeat("c", 40)
	for _, tc := range []struct {
		name, body string
		invalid    bool
	}{
		{"bound", `{"base_sha":"` + base + `"}`, false},
		{"empty", `{"base_sha":""}`, false},
		{"null", `{"base_sha":null}`, false},
		{"absent", `{}`, false},
		{"duplicate", `{"base_sha":"` + base + `","base_sha":"` + base + `"}`, true},
		{"case", `{"Base_SHA":"` + base + `"}`, true},
		{"unknown", `{"base_commit":"` + base + `"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var target Target
			err := DecodeJSON(strings.NewReader(tc.body), &target)
			if (err != nil) != tc.invalid {
				t.Fatalf("decode err=%v", err)
			}
			if !tc.invalid && tc.name == "bound" && target.BaseSHA != base {
				t.Fatalf("base not decoded: %+v", target)
			}
			if !tc.invalid && tc.name != "bound" && target.BaseSHA != "" {
				t.Fatalf("legacy base not empty: %+v", target)
			}
		})
	}
}
