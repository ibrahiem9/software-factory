// Package reviewarchive persists operator-attested preflight evidence. It never
// authenticates evidence producers, authorizes actions or advances task state.
package reviewarchive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
)

var (
	ErrInvalid  = errors.New("invalid review evidence target")
	ErrConflict = errors.New("submission ID already binds different evidence, policy or actor")
)

// Policy is loaded once from operator-controlled configuration at startup.
// There is no request field for policy or submitter identity.
type Service struct {
	Provider gitprovider.PRSnapshotReader
	DB       *sql.DB
	Policy   reviewpolicy.Policy
	Actor    string
}

type Record struct {
	ID         uuid.UUID           `json:"id"`
	RunID      uuid.UUID           `json:"run_id"`
	Actor      string              `json:"actor"`
	Provenance string              `json:"provenance"`
	Epoch      int64               `json:"stop_epoch"`
	Policy     reviewpolicy.Policy `json:"policy"`
	Packet     reviewpolicy.Packet `json:"packet"`
	Recorded   reviewpolicy.Result `json:"recorded_result"`
	Current    reviewpolicy.Result `json:"current_preflight"`
}

// Submit records even blocked preflights, but requires a valid run/repository
// and configured policy binding. The caller chooses a UUID for safe replay.
func (s *Service) Submit(ctx context.Context, run, id uuid.UUID, packet reviewpolicy.Packet) (Record, error) {
	if run == uuid.Nil || id == uuid.Nil || strings.TrimSpace(s.Actor) == "" {
		return Record{}, ErrInvalid
	}
	digest, err := reviewpolicy.PolicyDigest(s.Policy)
	if err != nil {
		return Record{}, err
	}
	if packet.Target.RunID != run.String() || packet.Target.PolicyRevision != s.Policy.Revision || packet.Target.PolicySHA256 != digest {
		return Record{}, ErrInvalid
	}
	if err = reviewpolicy.ValidateTarget(packet.Target, s.Policy); err != nil {
		return Record{}, ErrInvalid
	}
	rawPacket, err := json.Marshal(packet)
	if err != nil {
		return Record{}, ErrInvalid
	}
	rawPolicy, err := json.Marshal(s.Policy)
	if err != nil {
		return Record{}, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, err
	}
	defer tx.Rollback()
	// Only local writes follow this lock. Stop commits before later submissions,
	// and a submission already holding the lock commits before stop can return.
	var stopped bool
	var epoch int64
	if err = tx.QueryRowContext(ctx, `SELECT stopped,epoch FROM fleet_safety WHERE singleton=true FOR SHARE`).Scan(&stopped, &epoch); err != nil {
		return Record{}, err
	}
	if stopped {
		return Record{}, safety.ErrStopped
	}
	var repo string
	if err = tx.QueryRowContext(ctx, `SELECT p.repo_full_name FROM factory_intakes i JOIN projects p ON p.id=i.project_id WHERE i.id=$1`, run).Scan(&repo); err != nil {
		return Record{}, err
	}
	if repo != packet.Target.Repository {
		return Record{}, ErrInvalid
	}
	var now time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return Record{}, err
	}
	result := reviewpolicy.Evaluate(s.Policy, packet, now.UTC())
	rawResult, err := json.Marshal(result)
	if err != nil {
		return Record{}, err
	}
	var inserted uuid.UUID
	err = tx.QueryRowContext(ctx, `INSERT INTO factory_review_evidence(id,run_id,actor,stop_epoch,policy_sha256,packet_sha256,policy,packet,result)
 VALUES($1,$2,$3,$4,$5,$6,$7::json,$8::json,$9::json) ON CONFLICT(id) DO NOTHING RETURNING id`,
		id, run, s.Actor, epoch, digest, result.PacketSHA256, string(rawPolicy), string(rawPacket), string(rawResult)).Scan(&inserted)
	if errors.Is(err, sql.ErrNoRows) {
		var oldRun uuid.UUID
		var oldActor, oldPolicy, oldPacket string
		err = tx.QueryRowContext(ctx, `SELECT run_id,actor,policy_sha256,packet_sha256 FROM factory_review_evidence WHERE id=$1`, id).Scan(&oldRun, &oldActor, &oldPolicy, &oldPacket)
		if err != nil {
			return Record{}, err
		}
		if oldRun != run || oldActor != s.Actor || oldPolicy != digest || oldPacket != result.PacketSHA256 {
			return Record{}, ErrConflict
		}
	} else if err != nil {
		return Record{}, err
	} else {
		payload, _ := json.Marshal(map[string]any{"submission_id": id, "run_id": run, "policy_sha256": digest, "packet_sha256": result.PacketSHA256, "decision": result.Decision, "provenance": "operator_attestation", "stop_epoch": epoch})
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,actor,action,payload_jsonb) VALUES($1,$2,'factory_review_evidence_recorded',$3::jsonb)`, uuid.New(), s.Actor, string(payload)); err != nil {
			return Record{}, err
		}
	}
	if err = tx.Commit(); err != nil {
		return Record{}, err
	}
	return s.Get(ctx, run, id)
}

// Get preserves the original result and evaluates against the active policy and
// database clock again. Neither result claims a live provider head or authority.
// Evidence remains inspectable while the fleet is stopped.
func (s *Service) Get(ctx context.Context, run, id uuid.UUID) (Record, error) {
	rec := Record{ID: id, RunID: run, Provenance: "operator_attestation"}
	var rawPolicy, rawPacket, rawResult []byte
	var policyDigest, packetDigest, repo string
	var now time.Time
	err := s.DB.QueryRowContext(ctx, `SELECT e.actor,e.stop_epoch,e.policy_sha256,e.packet_sha256,e.policy,e.packet,e.result,p.repo_full_name,clock_timestamp()
 FROM factory_review_evidence e JOIN factory_intakes i ON i.id=e.run_id JOIN projects p ON p.id=i.project_id
 WHERE e.run_id=$1 AND e.id=$2`, run, id).Scan(&rec.Actor, &rec.Epoch, &policyDigest, &packetDigest, &rawPolicy, &rawPacket, &rawResult, &repo, &now)
	if err != nil {
		return Record{}, err
	}
	if err = json.Unmarshal(rawPolicy, &rec.Policy); err != nil {
		return Record{}, err
	}
	if err = json.Unmarshal(rawPacket, &rec.Packet); err != nil {
		return Record{}, err
	}
	if err = json.Unmarshal(rawResult, &rec.Recorded); err != nil {
		return Record{}, err
	}
	original := reviewpolicy.Evaluate(rec.Policy, rec.Packet, rec.Recorded.EvaluatedAt)
	expected, err := json.Marshal(original)
	if err != nil {
		return Record{}, err
	}
	actual, err := json.Marshal(rec.Recorded)
	if err != nil {
		return Record{}, err
	}
	if string(expected) != string(actual) || original.PolicySHA256 != policyDigest || original.PacketSHA256 != packetDigest || rec.Packet.Target.RunID != run.String() || rec.Packet.Target.Repository != repo {
		return Record{}, fmt.Errorf("stored review evidence integrity mismatch")
	}
	rec.Current = reviewpolicy.Evaluate(s.Policy, rec.Packet, now.UTC())
	return rec, nil
}
