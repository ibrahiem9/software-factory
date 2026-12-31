package planning

import (
	"errors"
	"strings"
	"testing"

	"github.com/ibrahiem9/software-factory-public/internal/intake"
)

func fixture() (Plan, intake.Manifest) {
	m := intake.Manifest{ArtifactSHA256: strings.Repeat("a", 64), Profiles: []string{"github-code"}, AcceptanceCommands: []string{"./accept"}, RunBudgetUSD: 40, DailyBudgetUSD: 20}
	i := Issue{ID: "api", Title: "Implement API", Deliverable: "Booking API", Source: Source{m.ArtifactSHA256, "page 2", "Staff can book"}, AcceptanceChecks: []string{"booking persists"}, Profile: "github-code", EstimateCents: 400}
	j := i
	j.ID = "ui"
	j.Title = "Implement UI"
	j.Prerequisites = []string{"api"}
	return Plan{[]Issue{j, i}}, m
}
func TestCanonicalDigest(t *testing.T) {
	p, m := fixture()
	canonical, d, depth, e := Canonical(p, m)
	if e != nil {
		t.Fatal(e)
	}
	if depth["ui"] != 1 || depth["api"] != 0 {
		t.Fatal(depth)
	}
	_, again, _, e := Canonical(canonical, m)
	if e != nil || again != d {
		t.Fatalf("unstable canonical: %s %s %v", d, again, e)
	}
	if p.Issues[0].ID != "ui" {
		t.Fatal("mutated input")
	}
	mutations := []func(*Plan){
		func(p *Plan) { p.Issues[0].Deliverable += " change" },
		func(p *Plan) { p.Issues[0].AcceptanceChecks = []string{"new check"} },
		func(p *Plan) { p.Issues[0].Source.Location = "page 3" },
		func(p *Plan) { p.Issues[0].EstimateCents++ },
		func(p *Plan) { p.Issues[0].Prerequisites = nil },
	}
	for n, mutate := range mutations {
		p, m := fixture()
		mutate(&p)
		_, changed, _, err := Canonical(p, m)
		if err != nil || changed == d {
			t.Fatalf("mutation %d: %s %v", n, changed, err)
		}
	}
}
func TestInvalidPlans(t *testing.T) {
	for name, mutate := range map[string]func(*Plan, *intake.Manifest){
		"cycle":             func(p *Plan, m *intake.Manifest) { p.Issues[1].Prerequisites = []string{"ui"} },
		"unknown":           func(p *Plan, m *intake.Manifest) { p.Issues[0].Prerequisites = []string{"missing"} },
		"duplicate":         func(p *Plan, m *intake.Manifest) { p.Issues[0].ID = "api" },
		"self":              func(p *Plan, m *intake.Manifest) { p.Issues[0].Prerequisites = []string{"ui"} },
		"duplicate edge":    func(p *Plan, m *intake.Manifest) { p.Issues[0].Prerequisites = []string{"api", "api"} },
		"artifact":          func(p *Plan, m *intake.Manifest) { p.Issues[0].Source.ArtifactSHA256 = strings.Repeat("b", 64) },
		"budget":            func(p *Plan, m *intake.Manifest) { m.RunBudgetUSD = 1 },
		"profile":           func(p *Plan, m *intake.Manifest) { p.Issues[0].Profile = "infra-admin" },
		"acceptance":        func(p *Plan, m *intake.Manifest) { m.AcceptanceCommands = nil },
		"missing check":     func(p *Plan, m *intake.Manifest) { p.Issues[0].AcceptanceChecks = nil },
		"negative estimate": func(p *Plan, m *intake.Manifest) { p.Issues[0].EstimateCents = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			p, m := fixture()
			mutate(&p, &m)
			if _, _, _, err := Canonical(p, m); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
