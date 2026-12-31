// Package review defines the structured verdict a fresh-context reviewer worker
// produces and the deterministic evaluation applied to it before any GitHub
// review or merge action is taken.
//
// The model's verdict is untrusted input: this package validates it strictly
// and enforces the human-review boundaries as code. A model cannot lower the
// confidence floor, waive a security finding, or approve a production-uptime
// change on its own.
package review

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"

	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

const (
	DecisionApprove        = "approve"
	DecisionRequestChanges = "request_changes"
	DecisionHumanReview    = "human_review"

	RiskLow              = "low"
	RiskSecurity         = "security"
	RiskProductionUptime = "production_uptime"

	EventApprove        = "APPROVE"
	EventRequestChanges = "REQUEST_CHANGES"
	EventComment        = "COMMENT"

	maxFindings    = 200
	maxSummary     = 16 << 10
	maxFieldLength = 16 << 10
	maxBodyLength  = 60 << 10
)

// Finding is one actionable review observation. Security and Severity are
// explicit so a missing classification fails closed.
type Finding struct {
	Severity string `json:"severity"`
	Security *bool  `json:"security"`
	Path     string `json:"path,omitempty"`
	Line     *int   `json:"line,omitempty"`
	Body     string `json:"body"`
	Evidence string `json:"evidence"`
}

// Verdict is the reviewer worker's structured output.
type Verdict struct {
	Decision   string    `json:"decision"`
	Confidence *float64  `json:"confidence"`
	Risk       string    `json:"risk"`
	Summary    string    `json:"summary"`
	Findings   []Finding `json:"findings"`
}

// Evaluation is the deterministic outcome of a validated verdict. Decision is
// approve, request_changes or human_review; Event is the GitHub review event to
// submit (COMMENT for human escalation so an approval cannot be mistaken for an
// authorized merge recommendation).
type Evaluation struct {
	Decision   string
	Risk       string
	Confidence float64
	Summary    string
	Findings   []Finding
	Reasons    []string
	Event      string
}

// Decode reads a strict, bounded JSON verdict and validates it.
func Decode(r io.Reader) (Verdict, error) {
	var v Verdict
	if err := reviewpolicy.DecodeJSON(r, &v); err != nil {
		return Verdict{}, fmt.Errorf("decode review verdict: %w", err)
	}
	if err := Validate(v); err != nil {
		return Verdict{}, err
	}
	return v, nil
}

// DecodeFile reads a verdict from a local file. Symlinks and oversized files
// are rejected so the verdict path must be a regular file written by the
// reviewer worker.
func DecodeFile(path string) (Verdict, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return Verdict{}, fmt.Errorf("review verdict file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return Verdict{}, errors.New("review verdict path must be a regular file")
	}
	if info.Size() > reviewpolicy.MaxJSONBytes {
		return Verdict{}, fmt.Errorf("review verdict exceeds %d bytes", reviewpolicy.MaxJSONBytes)
	}
	f, err := os.Open(path)
	if err != nil {
		return Verdict{}, fmt.Errorf("open review verdict: %w", err)
	}
	defer f.Close()
	return Decode(f)
}

// Validate rejects missing, unknown or internally inconsistent verdict fields.
func Validate(v Verdict) error {
	if v.Decision != DecisionApprove && v.Decision != DecisionRequestChanges {
		return fmt.Errorf("invalid review decision %q", v.Decision)
	}
	if v.Confidence == nil || math.IsNaN(*v.Confidence) || math.IsInf(*v.Confidence, 0) || *v.Confidence < 0 || *v.Confidence > 1 {
		return errors.New("review confidence must be an explicit finite number in [0, 1]")
	}
	switch v.Risk {
	case RiskLow, RiskSecurity, RiskProductionUptime:
	default:
		return fmt.Errorf("invalid review risk %q", v.Risk)
	}
	if strings.TrimSpace(v.Summary) == "" || len(v.Summary) > maxSummary {
		return errors.New("review summary is required and bounded")
	}
	if v.Findings == nil {
		return errors.New("review findings must be an explicit list")
	}
	if len(v.Findings) > maxFindings {
		return fmt.Errorf("review has too many findings (max %d)", maxFindings)
	}
	for i, f := range v.Findings {
		if f.Severity != "low" && f.Severity != "medium" && f.Severity != "high" && f.Severity != "critical" {
			return fmt.Errorf("finding %d has invalid severity %q", i, f.Severity)
		}
		if f.Security == nil {
			return fmt.Errorf("finding %d is missing security classification", i)
		}
		if strings.TrimSpace(f.Body) == "" || strings.TrimSpace(f.Evidence) == "" {
			return fmt.Errorf("finding %d requires body and evidence", i)
		}
		if len(f.Body) > maxFieldLength || len(f.Evidence) > maxFieldLength || len(f.Path) > 1024 {
			return fmt.Errorf("finding %d exceeds field limits", i)
		}
		if f.Line != nil && *f.Line <= 0 {
			return fmt.Errorf("finding %d has invalid line number", i)
		}
	}
	return nil
}

// Evaluate applies the operator confidence floor and deterministic human
// boundaries. A high/critical or security finding, security/production risk, or
// low confidence always escalates to human_review, regardless of the model's
// recommendation.
func Evaluate(v Verdict, minConfidence float64) (Evaluation, error) {
	if err := Validate(v); err != nil {
		return Evaluation{}, err
	}
	if math.IsNaN(minConfidence) || math.IsInf(minConfidence, 0) || minConfidence <= 0 || minConfidence > 1 {
		return Evaluation{}, errors.New("minimum review confidence must be in (0, 1]")
	}
	out := Evaluation{
		Risk:       v.Risk,
		Confidence: *v.Confidence,
		Summary:    v.Summary,
		Findings:   append([]Finding(nil), v.Findings...),
		Reasons:    []string{},
	}
	human := []string{}
	switch v.Risk {
	case RiskLow:
	case RiskSecurity:
		human = append(human, "security risk requires human review")
	case RiskProductionUptime:
		human = append(human, "production uptime risk requires human review")
	}
	if *v.Confidence < minConfidence {
		human = append(human, fmt.Sprintf("reviewer confidence %.3f is below the %.3f policy floor", *v.Confidence, minConfidence))
	}
	for _, f := range v.Findings {
		if f.Severity == "high" || f.Severity == "critical" {
			human = append(human, fmt.Sprintf("%s severity finding requires human review", f.Severity))
		}
		if f.Security != nil && *f.Security {
			human = append(human, "security finding requires human review")
		}
	}
	out.Reasons = append(out.Reasons, human...)
	switch {
	case len(human) > 0:
		out.Decision = DecisionHumanReview
		out.Event = EventComment
	case v.Decision == DecisionRequestChanges:
		out.Decision = DecisionRequestChanges
		out.Event = EventRequestChanges
		out.Reasons = append(out.Reasons, "reviewer requested changes")
	default:
		out.Decision = DecisionApprove
		out.Event = EventApprove
	}
	return out, nil
}

// FormatBody renders a bounded Markdown review body from the validated verdict.
// It includes the full deterministic reasons for a human escalation.
func FormatBody(v Verdict, ev Evaluation) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Automated review — %s\n\n", strings.ToUpper(ev.Decision))
	fmt.Fprintf(&b, "**Risk:** `%s` · **Confidence:** `%.2f`\n\n", v.Risk, *v.Confidence)
	b.WriteString(strings.TrimSpace(v.Summary))
	b.WriteString("\n")
	if len(ev.Reasons) > 0 {
		b.WriteString("\n### Policy gate\n\n")
		for _, reason := range ev.Reasons {
			fmt.Fprintf(&b, "- %s\n", reason)
		}
	}
	if len(v.Findings) > 0 {
		b.WriteString("\n### Findings\n\n")
		for i, f := range v.Findings {
			sec := "not security"
			if f.Security != nil && *f.Security {
				sec = "security"
			}
			loc := f.Path
			if f.Line != nil {
				loc = fmt.Sprintf("%s:%d", loc, *f.Line)
			}
			if loc != "" {
				fmt.Fprintf(&b, "%d. **[%s/%s] `%s`** — %s\n   - Evidence: %s\n", i+1, f.Severity, sec, loc, strings.TrimSpace(f.Body), strings.TrimSpace(f.Evidence))
			} else {
				fmt.Fprintf(&b, "%d. **[%s/%s]** — %s\n   - Evidence: %s\n", i+1, f.Severity, sec, strings.TrimSpace(f.Body), strings.TrimSpace(f.Evidence))
			}
		}
	}
	b.WriteString("\n_Reviewer persona ran in a fresh isolated Job. The merge gate rechecks the exact commit, checks, provider approval and fleet stop epoch before merging._\n")
	body := b.String()
	if len(body) > maxBodyLength {
		body = body[:maxBodyLength-64] + "\n\n_(review body truncated at the configured size limit)_\n"
	}
	return body
}

// MarshalFindings serializes findings for durable task_reviews storage.
func MarshalFindings(findings []Finding) ([]byte, error) {
	if findings == nil {
		findings = []Finding{}
	}
	raw, err := json.Marshal(findings)
	if err != nil {
		return nil, fmt.Errorf("marshal review findings: %w", err)
	}
	return raw, nil
}
