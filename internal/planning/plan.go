// Package planning implements operator-controlled F3 plans. It grants no worker
// capabilities: until F4, only explicitly requested stub smoke jobs are queued.
package planning

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/ibrahiem9/software-factory-public/internal/intake"
)

var ErrInvalid = errors.New("invalid issue plan")
var ErrConflict = errors.New("plan conflict; refresh digest or quiesce active jobs")
var ErrApproval = errors.New("exact plan approval required")

// Source is an operator-reviewed location within the immutable intake artifact.
type Source struct {
	ArtifactSHA256 string `json:"artifact_sha256"`
	Location       string `json:"location"`
	Excerpt        string `json:"excerpt"`
}
type Issue struct {
	ID               string   `json:"id"`
	Title            string   `json:"title"`
	Deliverable      string   `json:"deliverable"`
	Source           Source   `json:"source"`
	AcceptanceChecks []string `json:"acceptance_checks"`
	Profile          string   `json:"profile"`
	EstimateCents    int64    `json:"estimate_cents"`
	Prerequisites    []string `json:"prerequisites"`
}
type Plan struct {
	Issues []Issue `json:"issues"`
}

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// Canonical validates a complete DAG, normalizes unordered collections and binds
// every scope-bearing field to a digest. IDs survive delivery/restart unchanged.
func Canonical(p Plan, m intake.Manifest) (Plan, string, map[string]int, error) {
	bad := func(reason string) (Plan, string, map[string]int, error) {
		return Plan{}, "", nil, fmt.Errorf("%w: %s", ErrInvalid, reason)
	}
	if len(p.Issues) == 0 || len(p.Issues) > 200 || len(m.AcceptanceCommands) == 0 {
		return bad("1..200 issues and manifest acceptance commands required")
	}
	// Work on a deep copy; sorting must not mutate the caller's proposal.
	raw, err := json.Marshal(p)
	if err != nil {
		return bad(err.Error())
	}
	var copy Plan
	_ = json.Unmarshal(raw, &copy)
	p = copy
	issues := map[string]Issue{}
	var total int64
	for idx := range p.Issues {
		i := &p.Issues[idx]
		if !idPattern.MatchString(i.ID) || strings.TrimSpace(i.Title) == "" || strings.TrimSpace(i.Deliverable) == "" || i.Source.ArtifactSHA256 != m.ArtifactSHA256 || strings.TrimSpace(i.Source.Location) == "" || strings.TrimSpace(i.Source.Excerpt) == "" || len(i.AcceptanceChecks) == 0 || i.EstimateCents <= 0 || i.EstimateCents > 100000000 {
			return bad("issue identity, source, deliverable, checks or cost missing/invalid")
		}
		if _, ok := issues[i.ID]; ok {
			return bad("duplicate issue ID")
		}
		allowed := false
		for _, profile := range m.Profiles {
			if i.Profile == profile {
				allowed = true
			}
		}
		if !allowed {
			return bad("profile outside manifest")
		}
		for _, check := range i.AcceptanceChecks {
			if strings.TrimSpace(check) == "" {
				return bad("empty acceptance check")
			}
		}
		sort.Strings(i.Prerequisites)
		for n, dep := range i.Prerequisites {
			if dep == i.ID || (n > 0 && dep == i.Prerequisites[n-1]) {
				return bad("self or duplicate dependency")
			}
		}
		if i.Prerequisites == nil {
			i.Prerequisites = []string{}
		}
		issues[i.ID] = *i
		total += i.EstimateCents
	}
	if total > int64(m.RunBudgetUSD*100+0.5) {
		return bad("estimates exceed run budget")
	}
	depths := map[string]int{}
	visiting := map[string]bool{}
	var visit func(string) (int, error)
	visit = func(id string) (int, error) {
		if d, ok := depths[id]; ok {
			return d, nil
		}
		if visiting[id] {
			return 0, ErrInvalid
		}
		i, ok := issues[id]
		if !ok {
			return 0, ErrInvalid
		}
		visiting[id] = true
		depth := 0
		for _, dep := range i.Prerequisites {
			d, e := visit(dep)
			if e != nil {
				return 0, e
			}
			if d+1 > depth {
				depth = d + 1
			}
		}
		visiting[id] = false
		depths[id] = depth
		return depth, nil
	}
	for id := range issues {
		if _, err := visit(id); err != nil {
			return bad("cycle or unknown prerequisite")
		}
	}
	sort.Slice(p.Issues, func(i, j int) bool { return p.Issues[i].ID < p.Issues[j].ID })
	raw, _ = json.Marshal(p)
	sum := sha256.Sum256(raw)
	return p, hex.EncodeToString(sum[:]), depths, nil
}

func StableID(runID, digest, issueID string) string { return runID + ":" + digest + ":" + issueID }
func Body(i Issue, artifactURI string) string {
	return fmt.Sprintf("Deliverable: %s\n\nSource: %s\nArtifact SHA-256: %s\nLocation: %s\nExcerpt: %s\n\nAcceptance checks:\n- %s\n\nProfile: %s\nEstimate (cents): %d\nPrerequisite plan IDs: %s\n", i.Deliverable, artifactURI, i.Source.ArtifactSHA256, i.Source.Location, i.Source.Excerpt, strings.Join(i.AcceptanceChecks, "\n- "), i.Profile, i.EstimateCents, strings.Join(i.Prerequisites, ", "))
}
