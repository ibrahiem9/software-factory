package review

import (
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

func baseVerdict() Verdict {
	return Verdict{
		Decision:   DecisionApprove,
		Confidence: ptr(0.95),
		Risk:       RiskLow,
		Summary:    "Changes are focused, tested and low risk.",
		Findings:   []Finding{},
	}
}

func TestEvaluateApprove(t *testing.T) {
	ev, err := Evaluate(baseVerdict(), 0.8)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Decision != DecisionApprove || ev.Event != EventApprove || len(ev.Reasons) != 0 {
		t.Fatalf("unexpected evaluation: %+v", ev)
	}
}

func TestEvaluateRequestChanges(t *testing.T) {
	v := baseVerdict()
	v.Decision = DecisionRequestChanges
	ev, err := Evaluate(v, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Decision != DecisionRequestChanges || ev.Event != EventRequestChanges {
		t.Fatalf("unexpected evaluation: %+v", ev)
	}
}

func TestEvaluateEnforcesHumanBoundaries(t *testing.T) {
	cases := map[string]func(*Verdict){
		"low confidence": func(v *Verdict) { v.Confidence = ptr(0.79) },
		"security risk":  func(v *Verdict) { v.Risk = RiskSecurity },
		"production risk": func(v *Verdict) {
			v.Risk = RiskProductionUptime
		},
		"high finding": func(v *Verdict) {
			v.Findings = []Finding{{Severity: "high", Security: ptr(false), Body: "bug", Evidence: "proof"}}
		},
		"critical finding": func(v *Verdict) {
			v.Findings = []Finding{{Severity: "critical", Security: ptr(false), Body: "bug", Evidence: "proof"}}
		},
		"security finding": func(v *Verdict) {
			v.Findings = []Finding{{Severity: "medium", Security: ptr(true), Body: "leak", Evidence: "proof"}}
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			v := baseVerdict()
			mutate(&v)
			ev, err := Evaluate(v, 0.8)
			if err != nil {
				t.Fatal(err)
			}
			if ev.Decision != DecisionHumanReview || ev.Event != EventComment || len(ev.Reasons) == 0 {
				t.Fatalf("expected human review: %+v", ev)
			}
		})
	}
}

func TestValidateRejectsMissingFields(t *testing.T) {
	bad := []func(*Verdict){
		func(v *Verdict) { v.Decision = "maybe" },
		func(v *Verdict) { v.Confidence = nil },
		func(v *Verdict) { v.Confidence = ptr(1.1) },
		func(v *Verdict) { v.Risk = "unknown" },
		func(v *Verdict) { v.Summary = " " },
		func(v *Verdict) { v.Findings = nil },
		func(v *Verdict) {
			v.Findings = []Finding{{Severity: "low", Security: nil, Body: "b", Evidence: "e"}}
		},
	}
	for i, mutate := range bad {
		v := baseVerdict()
		mutate(&v)
		if err := Validate(v); err == nil {
			t.Errorf("case %d: Validate accepted invalid verdict", i)
		}
	}
}

func TestFormatBodyIncludesReasonsAndFindings(t *testing.T) {
	v := baseVerdict()
	v.Findings = []Finding{{Severity: "low", Security: ptr(false), Path: "a.py", Line: ptr(3), Body: "nit", Evidence: "tests pass"}}
	ev, err := Evaluate(v, 0.8)
	if err != nil {
		t.Fatal(err)
	}
	body := FormatBody(v, ev)
	for _, want := range []string{"Automated review", "APPROVE", "a.py:3", "nit", "tests pass"} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q: %s", want, body)
		}
	}
}
