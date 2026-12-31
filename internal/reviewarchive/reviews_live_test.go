package reviewarchive_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/orchestrator"
	"github.com/ibrahiem9/software-factory-public/internal/reviewarchive"
	"github.com/ibrahiem9/software-factory-public/internal/reviewpolicy"
)

type checksOnly snapshotFunc

func (f checksOnly) ReadPRSnapshot(ctx context.Context, repo string, n int) (gitprovider.PRSnapshot, error) {
	return snapshotFunc(f).ReadPRSnapshot(ctx, repo, n)
}
func (f checksOnly) ReadCheckRuns(ctx context.Context, repo, sha string) ([]gitprovider.CheckRun, error) {
	return snapshotFunc(f).ReadCheckRuns(ctx, repo, sha)
}

func (f checksOnly) ReadBranchProtection(ctx context.Context, repo, ref string) (gitprovider.BranchProtection, error) {
	return snapshotFunc(f).ReadBranchProtection(ctx, repo, ref)
}

func (f checksOnly) ReadGitCommit(ctx context.Context, repo, sha string) (gitprovider.GitCommit, error) {
	return snapshotFunc(f).ReadGitCommit(ctx, repo, sha)
}

func (f checksOnly) ReadAdminProtection(ctx context.Context, repo, ref string) (gitprovider.AdminProtection, error) {
	return snapshotFunc(f).ReadAdminProtection(ctx, repo, ref)
}

func TestLiveMissingReviewConfigurationOrReader(t *testing.T) {
	for _, mode := range []string{"no-rules", "no-reader"} {
		t.Run(mode, func(t *testing.T) {
			s, run := service(t)
			s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
			s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
			if mode == "no-reader" {
				s.Policy.RequiredGitHubReviewers = []int64{11}
			}
			p := boundPacket(s.Policy, run)
			id := uuid.New()
			if _, err := s.Submit(context.Background(), run, id, p); err != nil {
				t.Fatal(err)
			}
			s.Provider = checksOnly(func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
				return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
			})
			srv := &orchestrator.Server{FactoryReview: reviewarchive.Handler{Service: s, Token: "operator"}}
			req := httptest.NewRequest("GET", "/factory/runs/"+run.String()+"/review-evidence/"+id.String()+"/live", nil)
			req.Header.Set("Authorization", "Bearer operator")
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, req)
			if mode == "no-reader" {
				if w.Code != 503 || strings.Contains(w.Body.String(), "provider_reviews") {
					t.Fatalf("missing reader: %d %s", w.Code, w.Body)
				}
				return
			}
			var out reviewarchive.LiveInspection
			if w.Code != 200 {
				t.Fatalf("missing rules: %d %s", w.Code, w.Body)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if !out.ProviderMergeChecksPassed || !out.ProviderMergeCommitPassed || !out.IdentityMatches || !out.BaseAllowed || !out.ProviderChecksPassed || out.ProviderReviewsPassed || len(out.ProviderReviews) != 0 || out.Preflight.Decision != "blocked" || out.Record.Current.Decision != "evidence_passed" || len(out.Preflight.Reasons) != 3 {
				t.Fatalf("missing review rules bypass: %+v", out)
			}
		})
	}
}

type slowReview struct {
	snapshotFunc
	delay time.Duration
	head  string
}

func (f slowReview) ReadPRReviews(ctx context.Context, repo string, n int) ([]gitprovider.PRReview, error) {
	at := time.Now().UTC()
	time.Sleep(f.delay)
	return []gitprovider.PRReview{{ID: 1, UserID: 11, CommitSHA: f.head, State: "APPROVED", SubmittedAt: &at}}, nil
}

func TestLiveReevaluatesAfterReviews(t *testing.T) {
	s, run := service(t)
	s.Policy.AllowedBases = []reviewpolicy.BaseBranchRule{{Repository: "org/repo", BaseRef: "main"}}
	s.Policy.RequiredGitHubChecks = []reviewpolicy.GitHubCheck{{Name: "test", AppID: 1}}
	s.Policy.RequiredGitHubReviewers = []int64{11}
	s.Policy.MaxEvidenceAge = 2 * time.Second
	p := boundPacket(s.Policy, run)
	at := time.Now().UTC()
	p.Review.ObservedAt = at
	for i := range p.Checks {
		p.Checks[i].ObservedAt = at
	}
	id := uuid.New()
	if _, err := s.Submit(context.Background(), run, id, p); err != nil {
		t.Fatal(err)
	}
	s.Provider = slowReview{snapshotFunc: func(context.Context, string, int) (gitprovider.PRSnapshot, error) {
		return gitprovider.PRSnapshot{Repository: "org/repo", Number: 7, HeadSHA: p.Target.HeadSHA, BaseSHA: strings.Repeat("c", 40), BaseRef: "main", State: "open", Mergeability: "mergeable", MergeCommitSHA: strings.Repeat("e", 40)}, nil
	}, delay: 2100 * time.Millisecond, head: p.Target.HeadSHA}
	out, err := s.InspectLive(context.Background(), run, id)
	if err != nil {
		t.Fatal(err)
	}
	if !out.IdentityMatches || out.ProviderReviewsPassed || out.Record.Current.Decision != "blocked" || out.Record.Recorded.Decision != "evidence_passed" || out.Preflight.Decision != "blocked" {
		t.Fatalf("review wait preserved expired pass: %+v", out)
	}
}

func (f checksOnly) ReadForcePushProtection(ctx context.Context, repo, ref string) (gitprovider.ForcePushProtection, error) {
	return snapshotFunc(f).ReadForcePushProtection(ctx, repo, ref)
}
