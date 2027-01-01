// Package orchestrator is the long-lived control plane (a Deployment): it
// ingests tasks from Git-provider webhooks (and a manual POST /tasks override)
// and owns the task lifecycle, mapping each job's terminal outcome onto the
// task state. It is NOT a phase router — rev 21 collapsed "what runs next" to a
// tiny task lifecycle (master-plan §"Queue and workflow engine"). The bounded
// self-correction loop lives in the worker (internal/worker), not here.
//
// Boundary with the dispatcher: the orchestrator only ever touches `tasks`
// (and creates the initial `jobs` row at ingestion); the dispatcher only ever
// touches `jobs` + the K8s API. The orchestrator learns of progress and
// completion by reading job state in its reconcile loop.
package orchestrator

import (
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// DefaultTriggerLabel gates ingestion when a project sets no override
// (projects.trigger_label, master-plan §"Task ingestion").
const DefaultTriggerLabel = "agent-go"

// AllOpenIssuesTriggerLabel opts a project into polling every open issue,
// including issues without labels. Every other value remains an exact label
// filter.
const AllOpenIssuesTriggerLabel = "*"

// fixLabels are the issue labels that make a branch a fix/ rather than a feat/
// (master-plan §"Branch naming").
var fixLabels = map[string]bool{
	"bug": true, "fix": true, "defect": true, "regression": true,
}

// Project is the slice of a projects row the orchestrator needs to ingest a
// task and create its job.
type Project struct {
	ID           uuid.UUID
	RepoFullName string // "owner/name"
	Namespace    string
	TriggerLabel string // projects.trigger_label; DefaultTriggerLabel if empty
}

// Owner splits RepoFullName into its owner/org component.
func (p Project) Owner() string {
	owner, _, _ := strings.Cut(p.RepoFullName, "/")
	return owner
}

// Name splits RepoFullName into its repo-name component.
func (p Project) Name() string {
	_, name, _ := strings.Cut(p.RepoFullName, "/")
	return name
}

// IssueRef is the minimal issue identity an ingestion needs.
type IssueRef struct {
	Number int
	Title  string
	Body   string
	Labels []string
}

// hasLabel reports whether the issue carries the given label (case-sensitive,
// matching the provider's verbatim label names).
func (i IssueRef) hasLabel(label string) bool {
	for _, l := range i.Labels {
		if l == label {
			return true
		}
	}
	return false
}

// allowsTrigger reports whether an issue passes a project's trigger gate. The
// "*" sentinel explicitly accepts every issue; all other values retain exact
// label matching (including the default trigger label).
func (i IssueRef) allowsTrigger(triggerLabel string) bool {
	return triggerLabel == AllOpenIssuesTriggerLabel || i.hasLabel(triggerLabel)
}

// hasAnyFixLabel reports whether the issue carries a bug/fix/defect/regression
// label, which selects the fix/ branch prefix.
func (i IssueRef) hasAnyFixLabel() bool {
	for _, l := range i.Labels {
		if fixLabels[strings.ToLower(l)] {
			return true
		}
	}
	return false
}

// BranchName derives the task branch from the issue per master-plan
// §"Branch naming": "feat/<n>-<slug>" by default, "fix/<n>-<slug>" when the
// issue carries a bug/fix/defect/regression label. <slug> is the first 40 chars
// of the title, lowercased, non-alphanumerics collapsed to single '-', trailing
// '-' trimmed. Including the issue number is non-negotiable (uniqueness,
// traceability, greppability).
func BranchName(issue IssueRef) string {
	prefix := "feat"
	if issue.hasAnyFixLabel() {
		prefix = "fix"
	}
	return prefix + "/" + strconv.Itoa(issue.Number) + "-" + slugify(issue.Title)
}

// slugify implements the master-plan slug rule. Truncation to 40 chars happens
// on the raw title before normalization, matching the worked examples.
func slugify(title string) string {
	if len(title) > 40 {
		title = title[:40]
	}
	var b strings.Builder
	lastDash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
			continue
		}
		// Any non-alphanumeric becomes a single '-' (runs collapsed).
		if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
