package planning

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gopkg.in/yaml.v3"

	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/intake"
)

// Service is deliberately operator-driven. No autonomous reconcile or production
// runtime switch is exposed before the F4 capability/stop boundary is available.
type Service struct {
	Safety SafetyGate
	DB     *sql.DB
	Issues interface {
		gitprovider.IssueWriter
		gitprovider.IssueReader
		gitprovider.IssueFinder
	}
	Actor string
}
type IssueState struct {
	ID                 string        `json:"id"`
	Number             sql.NullInt64 `json:"issue_number"`
	State              string        `json:"state"`
	Evidence           string        `json:"evidence"`
	PublicationStarted bool          `json:"publication_started"`
}
type Record struct {
	RunID    uuid.UUID    `json:"run_id"`
	Revision uuid.UUID    `json:"revision"`
	Digest   string       `json:"digest"`
	Plan     Plan         `json:"plan"`
	Approved bool         `json:"approved"`
	Issues   []IssueState `json:"issues"`
}
type run struct {
	projectID   uuid.UUID
	manifest    intake.Manifest
	artifactURI string
}

// All plan mutations share the dispatch capacity lock. Remote issue creation is
// serialized too: GitHub has no create-if-absent primitive for issue markers.
func (s *Service) begin(ctx context.Context, id uuid.UUID) (*sql.Tx, run, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, run{}, err
	}
	fail := func(e error) (*sql.Tx, run, error) { _ = tx.Rollback(); return nil, run{}, e }
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(88003)`); err != nil {
		return fail(err)
	}
	var r run
	var raw, status string
	var latest bool
	err = tx.QueryRowContext(ctx, `SELECT i.project_id,i.manifest_yaml,i.artifact_uri,i.status,
 NOT EXISTS(SELECT 1 FROM factory_intakes newer WHERE newer.project_id=i.project_id AND newer.manifest_version>i.manifest_version)
 FROM factory_intakes i WHERE i.id=$1`, id).Scan(&r.projectID, &raw, &r.artifactURI, &status, &latest)
	if err != nil {
		return fail(err)
	}
	if status != "ready" || !latest {
		return fail(ErrConflict)
	}
	if err = yaml.Unmarshal([]byte(raw), &r.manifest); err != nil {
		return fail(err)
	}
	if s.Actor == "" || s.Actor != r.manifest.PlanApprover {
		return fail(ErrApproval)
	}
	return tx, r, nil
}
func audit(ctx context.Context, tx *sql.Tx, actor, action string, id uuid.UUID, digest string, payload any) error {
	body, err := json.Marshal(map[string]any{"run_id": id, "digest": digest, "details": payload})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,actor,action,payload_jsonb) VALUES($1,$2,$3,$4::jsonb)`, uuid.New(), actor, action, string(body))
	return err
}
func read(ctx context.Context, tx *sql.Tx, id uuid.UUID) (Record, error) {
	rec := Record{RunID: id}
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT revision,digest,document,COALESCE(approved_digest=digest,false) FROM factory_plans WHERE run_id=$1`, id).Scan(&rec.Revision, &rec.Digest, &raw, &rec.Approved)
	if err != nil {
		return rec, err
	}
	if err = json.Unmarshal(raw, &rec.Plan); err != nil {
		return rec, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT stable_id,issue_number,state,evidence,publication_started FROM factory_plan_issues WHERE run_id=$1 ORDER BY depth,issue_number NULLS LAST,stable_id`, id)
	if err != nil {
		return rec, err
	}
	defer rows.Close()
	for rows.Next() {
		var i IssueState
		if err = rows.Scan(&i.ID, &i.Number, &i.State, &i.Evidence, &i.PublicationStarted); err != nil {
			return rec, err
		}
		rec.Issues = append(rec.Issues, i)
	}
	return rec, rows.Err()
}

func (s *Service) Get(ctx context.Context, id uuid.UUID) (Record, error) {
	tx, _, err := s.begin(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	return read(ctx, tx, id)
}

func (s *Service) Propose(ctx context.Context, id uuid.UUID, p Plan) (Record, error) {
	ctx, safetyErr := pinSafety(ctx, s.Safety)
	if safetyErr != nil {
		return Record{}, safetyErr
	}

	tx, r, err := s.begin(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if err := lockSafety(ctx, tx); err != nil {
		return Record{}, err
	}
	if err := checkSafety(ctx); err != nil {
		return Record{}, err
	}
	p, digest, depths, err := Canonical(p, r.manifest)
	if err != nil {
		return Record{}, err
	}
	old, err := read(ctx, tx, id)
	if err == nil {
		_, oldContent, _, canonicalErr := Canonical(old.Plan, r.manifest)
		if canonicalErr == nil && oldContent == digest {
			if err := checkSafety(ctx); err != nil {
				return old, err
			}
			return old, tx.Commit()
		}
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Record{}, err
	}
	// The persisted proposal nonce distinguishes A -> B -> A from replay of A.
	// The approval digest covers both canonical content and this run/revision.
	revision := uuid.New()
	sum := sha256.Sum256([]byte(id.String() + ":" + revision.String() + ":" + digest))
	digest = hex.EncodeToString(sum[:])
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs j JOIN tasks t ON t.id=j.task_id WHERE t.project_id=$1 AND j.status IN ('leased','running'))`, r.projectID).Scan(&active); err != nil {
		return Record{}, err
	}
	if active {
		return Record{}, ErrConflict
	}
	// A revision retires queued side effects. Old tasks stay as audit history, and
	// their jobs cannot pass the lease gate once their plan links are removed.
	if _, err = tx.ExecContext(ctx, `UPDATE jobs SET status='cancelled' WHERE status='queued' AND task_id IN (SELECT task_id FROM factory_plan_issues WHERE run_id=$1)`, id); err != nil {
		return Record{}, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET status='cancelled' WHERE id IN (SELECT task_id FROM factory_plan_issues WHERE run_id=$1) AND status IN ('queued','in_progress','waiting_on_approval')`, id); err != nil {
		return Record{}, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM factory_plan_edges WHERE run_id=$1`, id); err != nil {
		return Record{}, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM factory_plan_issues WHERE run_id=$1`, id); err != nil {
		return Record{}, err
	}
	raw, _ := json.Marshal(p)
	if _, err = tx.ExecContext(ctx, `INSERT INTO factory_plans(run_id,digest,document,revision) VALUES($1,$2,$3::jsonb,$4) ON CONFLICT(run_id) DO UPDATE SET revision=EXCLUDED.revision,digest=EXCLUDED.digest,document=EXCLUDED.document,approved_digest=NULL,approved_by=NULL,approved_at=NULL`, id, digest, string(raw), revision); err != nil {
		return Record{}, err
	}
	for _, i := range p.Issues {
		if _, err = tx.ExecContext(ctx, `INSERT INTO factory_plan_issues(run_id,stable_id,estimate_cents,depth) VALUES($1,$2,$3,$4)`, id, i.ID, i.EstimateCents, depths[i.ID]); err != nil {
			return Record{}, err
		}
	}
	for _, i := range p.Issues {
		for _, dep := range i.Prerequisites {
			if _, err = tx.ExecContext(ctx, `INSERT INTO factory_plan_edges(run_id,issue_id,prerequisite_id) VALUES($1,$2,$3)`, id, i.ID, dep); err != nil {
				return Record{}, err
			}
		}
	}
	if err = audit(ctx, tx, s.Actor, "factory_plan_proposed", id, digest, map[string]any{"revision": revision, "plan": p}); err != nil {
		return Record{}, err
	}
	rec, err := read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if err := checkSafety(ctx); err != nil {
		return rec, err
	}
	return rec, tx.Commit()
}
func (s *Service) Approve(ctx context.Context, id uuid.UUID, digest string) (Record, error) {
	ctx, safetyErr := pinSafety(ctx, s.Safety)
	if safetyErr != nil {
		return Record{}, safetyErr
	}

	tx, _, err := s.begin(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if err := lockSafety(ctx, tx); err != nil {
		return Record{}, err
	}
	if err := checkSafety(ctx); err != nil {
		return Record{}, err
	}
	rec, err := read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if rec.Digest != digest {
		return rec, ErrConflict
	}
	if rec.Approved {
		if err := checkSafety(ctx); err != nil {
			return rec, err
		}
		return rec, tx.Commit()
	}
	if _, err = tx.ExecContext(ctx, `UPDATE factory_plans SET approved_digest=digest,approved_by=$2,approved_at=now() WHERE run_id=$1`, id, s.Actor); err != nil {
		return rec, err
	}
	if err = audit(ctx, tx, s.Actor, "factory_plan_approved", id, digest, nil); err != nil {
		return rec, err
	}
	rec.Approved = true
	if err := checkSafety(ctx); err != nil {
		return rec, err
	}
	return rec, tx.Commit()
}

// Publish commits one durable create intent per issue before any provider POST.
// After interruption, retries only look up the marker until the issue is visible;
// absence never authorizes a second potentially in-flight create.
func (s *Service) Publish(ctx context.Context, id uuid.UUID, digest string) (Record, error) {
	ctx, safetyErr := pinSafety(ctx, s.Safety)
	if safetyErr != nil {
		return Record{}, safetyErr
	}

	for {
		if err := checkSafety(ctx); err != nil {
			return Record{}, err
		}
		tx, r, err := s.begin(ctx, id)
		if err != nil {
			return Record{}, err
		}
		rec, err := read(ctx, tx, id)
		if err != nil {
			tx.Rollback()
			return rec, err
		}
		if !rec.Approved || rec.Digest != digest {
			tx.Rollback()
			return rec, ErrApproval
		}
		var pending *Issue
		var publicationStarted bool
		for _, i := range rec.Issues {
			if !i.Number.Valid {
				publicationStarted = i.PublicationStarted
				for n := range rec.Plan.Issues {
					if rec.Plan.Issues[n].ID == i.ID {
						pending = &rec.Plan.Issues[n]
						break
					}
				}
				break
			}
		}
		if pending == nil {
			if err := checkSafety(ctx); err != nil {
				tx.Rollback()
				return rec, err
			}
			return rec, tx.Commit()
		}
		if s.Issues == nil {
			tx.Rollback()
			return rec, errors.New("issue provider unavailable")
		}
		// Commit the single allowed create attempt BEFORE entering the provider.
		// A lost database connection must not erase evidence of an in-flight
		// remote POST, even if the issue is not visible to a retry yet.
		mayCreate := !publicationStarted
		if mayCreate {
			if err := lockSafety(ctx, tx); err != nil {
				tx.Rollback()
				return rec, err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET publication_started=true WHERE run_id=$1 AND stable_id=$2`, id, pending.ID); err != nil {
				tx.Rollback()
				return rec, err
			}
			if err = audit(ctx, tx, s.Actor, "factory_issue_publication_started", id, digest, pending.ID); err != nil {
				tx.Rollback()
				return rec, err
			}
			if err = checkSafety(ctx); err != nil {
				tx.Rollback()
				return rec, err
			}
			if err = tx.Commit(); err != nil {
				return rec, err
			}
			// Recheck approval after committing intent. Revisions may win the
			// lock between transactions; then the old proposal cannot publish.
			tx, r, err = s.begin(ctx, id)
			if err != nil {
				return rec, err
			}
			fresh, e := read(ctx, tx, id)
			if e != nil {
				tx.Rollback()
				return rec, e
			}
			if !fresh.Approved || fresh.Digest != digest {
				tx.Rollback()
				return fresh, ErrApproval
			}
		}
		if err := checkSafety(ctx); err != nil {
			tx.Rollback()
			return rec, err
		}
		parts := strings.SplitN(r.manifest.Repo, "/", 2)
		var issue gitprovider.Issue
		if mayCreate {
			issue, err = s.Issues.EnsureIssue(ctx, parts[0], parts[1], StableID(id.String(), digest, pending.ID), pending.Title, Body(*pending, r.artifactURI))
		} else {
			var found bool
			issue, found, err = s.Issues.FindIssue(ctx, parts[0], parts[1], StableID(id.String(), digest, pending.ID), pending.Title, Body(*pending, r.artifactURI))
			if err == nil && !found {
				err = fmt.Errorf("%w: publication intent exists but issue is not visible; reconcile the in-flight create before retrying", ErrConflict)
			}
		}
		if err != nil {
			tx.Rollback()
			return rec, err
		}
		if issue.Number <= 0 {
			tx.Rollback()
			return rec, errors.New("provider returned invalid issue number")
		}
		_, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET issue_number=$3 WHERE run_id=$1 AND stable_id=$2`, id, pending.ID, issue.Number)
		if err == nil {
			err = audit(ctx, tx, s.Actor, "factory_issue_linked", id, digest, map[string]any{"id": pending.ID, "issue_number": issue.Number})
		}
		if err != nil {
			tx.Rollback()
			return rec, err
		}
		if err = checkSafety(ctx); err != nil {
			tx.Rollback()
			return rec, err
		}
		if err = tx.Commit(); err != nil {
			return rec, err
		}
	}
}

// ScheduleSmoke reserves issue estimates atomically against run/day budgets.
// Stub is a constant, never an operator-selected or model-selected runtime.
func (s *Service) ScheduleSmoke(ctx context.Context, id uuid.UUID, digest string) (Record, error) {
	ctx, safetyErr := pinSafety(ctx, s.Safety)
	if safetyErr != nil {
		return Record{}, safetyErr
	}

	tx, r, err := s.begin(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if err := checkSafety(ctx); err != nil {
		return Record{}, err
	}
	rec, err := read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if !rec.Approved || rec.Digest != digest {
		return rec, ErrApproval
	}
	// GitHub issue text is mutable and the worker reads it live. A changed
	// issue invalidates approval before any task can be scheduled.
	if s.Issues == nil {
		return rec, errors.New("issue provider unavailable")
	}
	parts := strings.SplitN(r.manifest.Repo, "/", 2)
	for _, linked := range rec.Issues {
		if !linked.Number.Valid {
			return rec, ErrConflict
		}
		var proposal Issue
		for _, i := range rec.Plan.Issues {
			if i.ID == linked.ID {
				proposal = i
				break
			}
		}
		if err := checkSafety(ctx); err != nil {
			return rec, err
		}
		remote, e := s.Issues.GetIssue(ctx, parts[0], parts[1], int(linked.Number.Int64))
		if e != nil {
			return rec, e
		}
		expected := Body(proposal, r.artifactURI) + "\n\n<!-- factory-issue:" + StableID(id.String(), digest, proposal.ID) + " -->"
		if remote.Title != proposal.Title || remote.Body != expected {
			if _, e = tx.ExecContext(ctx, `UPDATE factory_plans SET approved_digest=NULL,approved_by=NULL,approved_at=NULL WHERE run_id=$1`, id); e != nil {
				return rec, e
			}
			if e = audit(ctx, tx, s.Actor, "factory_plan_issue_drift", id, digest, linked.ID); e != nil {
				return rec, e
			}
			if e = tx.Commit(); e != nil {
				return rec, e
			}
			return rec, ErrApproval
		}
	}
	if err := lockSafety(ctx, tx); err != nil {
		return rec, err
	}
	// Record why descendants are parked, including transitive failed work.
	_, err = tx.ExecContext(ctx, `WITH RECURSIVE ancestors(issue_id,ancestor_id) AS (
      SELECT issue_id,prerequisite_id FROM factory_plan_edges WHERE run_id=$1
      UNION
      SELECT a.issue_id,e.prerequisite_id FROM ancestors a JOIN factory_plan_edges e ON e.issue_id=a.ancestor_id AND e.run_id=$1
    ) UPDATE factory_plan_issues i SET evidence=CASE
      WHEN EXISTS(SELECT 1 FROM ancestors a JOIN factory_plan_issues p ON p.run_id=i.run_id AND p.stable_id=a.ancestor_id LEFT JOIN tasks t ON t.id=p.task_id
       WHERE a.issue_id=i.stable_id AND (p.state='blocked' OR t.status IN ('blocked','halted_budget','cancelled')))
      THEN 'blocked dependency: predecessor failed or was blocked; operator revision required'
      WHEN EXISTS(SELECT 1 FROM factory_plan_edges e JOIN factory_plan_issues p ON p.run_id=e.run_id AND p.stable_id=e.prerequisite_id
       WHERE e.run_id=i.run_id AND e.issue_id=i.stable_id AND p.state <> 'merged_verified')
      THEN 'waiting for merged and verified prerequisites' ELSE '' END
     WHERE i.run_id=$1 AND i.state='waiting'`, id)
	if err != nil {
		return rec, err
	}
	// Revisions and newer manifests cannot erase reservations made by earlier
	// work. Count the greater of recorded spend and estimates for each task.
	var usedRun, usedDay int64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(sum(reserved),0)::bigint, COALESCE(sum(CASE WHEN day_reserved THEN reserved ELSE day_spend END),0)::bigint FROM (
 SELECT GREATEST(COALESCE((SELECT (a.payload_jsonb->'details'->>'estimate_cents')::bigint FROM audit_events a WHERE a.task_id=t.id AND a.action='factory_issue_scheduled' LIMIT 1),0),
 COALESCE((SELECT ceil(sum(u.cost_usd)*100)::bigint FROM jobs j JOIN sessions s ON s.job_id=j.id JOIN session_usage u ON u.session_id=s.id WHERE j.task_id=t.id),0)) reserved,
 (t.created_at >= date_trunc('day',now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC' OR EXISTS(SELECT 1 FROM jobs outstanding WHERE outstanding.task_id=t.id AND outstanding.status IN ('queued','leased','running'))) day_reserved,
 COALESCE((SELECT ceil(sum(u.cost_usd)*100)::bigint FROM jobs j JOIN sessions s ON s.job_id=j.id JOIN session_usage u ON u.session_id=s.id WHERE j.task_id=t.id AND u.created_at >= date_trunc('day',now() AT TIME ZONE 'UTC') AT TIME ZONE 'UTC'),0) day_spend
 FROM tasks t WHERE t.project_id=$1) reservations`, r.projectID).Scan(&usedRun, &usedDay)
	if err != nil {
		return rec, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT i.stable_id,i.issue_number,i.estimate_cents FROM factory_plan_issues i
 WHERE i.run_id=$1 AND i.state='waiting' AND i.issue_number IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM factory_plan_edges e JOIN factory_plan_issues p ON p.run_id=e.run_id AND p.stable_id=e.prerequisite_id WHERE e.run_id=i.run_id AND e.issue_id=i.stable_id AND p.state <> 'merged_verified')
 ORDER BY i.depth,i.issue_number`, id)
	if err != nil {
		return rec, err
	}
	type candidate struct {
		id     string
		number int
		cost   int64
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err = rows.Scan(&c.id, &c.number, &c.cost); err != nil {
			rows.Close()
			return rec, err
		}
		candidates = append(candidates, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return rec, err
	}
	// Materialize ready tasks; lease-time policy limits actual concurrent Jobs.
	for _, c := range candidates {
		if err := checkSafety(ctx); err != nil {
			return rec, err
		}
		if usedRun+c.cost > int64(r.manifest.RunBudgetUSD*100+0.5) || usedDay+c.cost > int64(r.manifest.DailyBudgetUSD*100+0.5) {
			if _, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET evidence='waiting for run or daily budget capacity' WHERE run_id=$1 AND stable_id=$2`, id, c.id); err != nil {
				return rec, err
			}
			continue
		}
		tid, jid := uuid.New(), uuid.New()
		if _, err = tx.ExecContext(ctx, `INSERT INTO tasks(id,project_id,issue_number,branch_name,status) VALUES($1,$2,$3,$4,'queued')`, tid, r.projectID, c.number, fmt.Sprintf("feat/%d-factory", c.number)); err != nil {
			return rec, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,task_id,phase,status,runtime_type) VALUES($1,$2,'run','queued','stub')`, jid, tid); err != nil {
			return rec, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET task_id=$3,state='scheduled',scheduled_at=now(),evidence='' WHERE run_id=$1 AND stable_id=$2`, id, c.id, tid); err != nil {
			return rec, err
		}
		body, _ := json.Marshal(map[string]any{"run_id": id, "digest": digest, "details": map[string]any{"id": c.id, "estimate_cents": c.cost, "mode": "controlled_stub"}})
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,task_id,actor,action,payload_jsonb) VALUES($1,$2,$3,'factory_issue_scheduled',$4::jsonb)`, uuid.New(), tid, s.Actor, string(body)); err != nil {
			return rec, err
		}
		usedRun += c.cost
		usedDay += c.cost
	}
	rec, err = read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if err := checkSafety(ctx); err != nil {
		return rec, err
	}
	return rec, tx.Commit()
}

// Outcome records the operator's merge+integration attestation. Worker success
// or a PR-open result never satisfies this gate. F5 will supply verified events.
func (s *Service) Outcome(ctx context.Context, id uuid.UUID, digest, issueID, state, evidence string, merged, verified bool) (Record, error) {
	ctx, safetyErr := pinSafety(ctx, s.Safety)
	if safetyErr != nil {
		return Record{}, safetyErr
	}

	if strings.TrimSpace(evidence) == "" || (state != "blocked" && state != "merged_verified") || (state == "merged_verified" && (!merged || !verified)) {
		return Record{}, fmt.Errorf("%w: outcome needs evidence and both merge and verification", ErrInvalid)
	}
	tx, _, err := s.begin(ctx, id)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	if err := lockSafety(ctx, tx); err != nil {
		return Record{}, err
	}
	if err := checkSafety(ctx); err != nil {
		return Record{}, err
	}
	rec, err := read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if !rec.Approved || rec.Digest != digest {
		return rec, ErrApproval
	}
	var current, oldEvidence string
	var tid uuid.NullUUID
	if err = tx.QueryRowContext(ctx, `SELECT state,evidence,task_id FROM factory_plan_issues WHERE run_id=$1 AND stable_id=$2`, id, issueID).Scan(&current, &oldEvidence, &tid); err != nil {
		return rec, err
	}
	if current == state && oldEvidence == evidence {
		if err := checkSafety(ctx); err != nil {
			return rec, err
		}
		return rec, tx.Commit()
	}
	if current != "scheduled" || !tid.Valid {
		return rec, ErrConflict
	}
	var active bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE task_id=$1 AND status IN ('queued','leased','running'))`, tid.UUID).Scan(&active); err != nil {
		return rec, err
	}
	if active {
		return rec, ErrConflict
	}
	if _, err = tx.ExecContext(ctx, `UPDATE factory_plan_issues SET state=$3,evidence=$4 WHERE run_id=$1 AND stable_id=$2`, id, issueID, state, evidence); err != nil {
		return rec, err
	}
	if err = audit(ctx, tx, s.Actor, "factory_issue_outcome", id, digest, map[string]any{"id": issueID, "state": state, "evidence": evidence, "merged": merged, "verified": verified}); err != nil {
		return rec, err
	}
	rec, err = read(ctx, tx, id)
	if err != nil {
		return rec, err
	}
	if err := checkSafety(ctx); err != nil {
		return rec, err
	}
	return rec, tx.Commit()
}
