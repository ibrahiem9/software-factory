// Package prompts holds the worker's run-time prompts (objective A17) and
// renders them with per-task context. The two prompts are the rev-21 one-shot
// pair (master-plan §"The run prompt steers skill use"):
//
//   - run.md — the comprehensive prompt for the single agent session
//     (understand → implement → test → document → open PR), embedded and filled
//     with the issue's title/body so real Claude knows the task.
//   - fix.md — the short self-correction prompt fed back via --resume when the
//     deterministic checks fail (≤2 rounds).
//
// They are embedded so the worker/dispatcher binaries are self-contained (no
// ConfigMap mount needed). The files are authored as text/template; keep the
// placeholder names in sync with RunData / the fix render below.
package prompts

import (
	_ "embed"
	"strings"
	"text/template"
)

//go:embed run.md
var runTemplate string

//go:embed fix.md
var fixTemplate string

//go:embed review.md
var reviewTemplate string

var (
	runTmpl    = template.Must(template.New("run").Parse(runTemplate))
	fixTmpl    = template.Must(template.New("fix").Parse(fixTemplate))
	reviewTmpl = template.Must(template.New("review").Parse(reviewTemplate))
)

// RunData is the per-task context filled into run.md.
type RunData struct {
	IssueNumber    int
	RepoFullName   string
	Branch         string
	BaseBranch     string
	IssueTitle     string
	IssueBody      string
	ReviewFeedback string
}

// RenderRun renders the run prompt for one task. Rendering can only fail on a
// malformed template, which is a programming error caught by the package test,
// so the error is folded away for an ergonomic call site.
func RenderRun(d RunData) string {
	var b strings.Builder
	if err := runTmpl.Execute(&b, d); err != nil {
		return runTemplate // fall back to the raw template rather than empty
	}
	return b.String()
}

// RenderFix renders the self-correction prompt from the failing check output.
func RenderFix(checkOutput string) string {
	var b strings.Builder
	if err := fixTmpl.Execute(&b, map[string]string{"CheckOutput": checkOutput}); err != nil {
		return fixTemplate
	}
	return b.String()
}

// ReviewData is the fresh-context reviewer context. Diff is already bounded by
// the caller; DiffTruncated tells the reviewer to inspect the checkout.
type ReviewData struct {
	RepoFullName  string
	IssueNumber   int
	IssueTitle    string
	IssueBody     string
	PullRequest   int
	Branch        string
	BaseBranch    string
	HeadSHA       string
	BaseSHA       string
	Diff          string
	DiffTruncated bool
	VerdictPath   string
	ReviewRound   int
}

// RenderReview renders the adversarial reviewer prompt.
func RenderReview(d ReviewData) string {
	var b strings.Builder
	if err := reviewTmpl.Execute(&b, d); err != nil {
		return reviewTemplate
	}
	return b.String()
}
