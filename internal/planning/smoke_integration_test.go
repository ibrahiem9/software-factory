package planning

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/ibrahiem9/software-factory-public/internal/dispatcher"
	"github.com/ibrahiem9/software-factory-public/internal/gitprovider"
	"github.com/ibrahiem9/software-factory-public/internal/safety"
)

// This smoke uses real HTTP, provider serialization, SQL policy, rendering and
// dispatcher code. Only external GitHub and Kubernetes APIs are local fakes;
// no worker/model process is launched and no external repository is changed.
func TestF3HTTPDispatcherSmoke(t *testing.T) {
	db := database(t)
	s, runID, plan := seed(t, db)
	root := plan.Issues[1]
	root.ID, root.Title = "schema", "Implement schema"
	plan.Issues = append(plan.Issues, root)
	plan.Issues[0].Prerequisites = []string{"api", "schema"}
	var repo, namespace string
	if err := db.QueryRow(`SELECT p.repo_full_name,p.namespace FROM factory_intakes i JOIN projects p ON p.id=i.project_id WHERE i.id=$1`, runID).Scan(&repo, &namespace); err != nil {
		t.Fatal(err)
	}

	var remoteMu sync.Mutex
	var remote []map[string]any
	var creates, issueReads int
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteMu.Lock()
		defer remoteMu.Unlock()
		if r.Header.Get("Authorization") != "Bearer fake-github-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		path := "/repos/" + repo + "/issues"
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/"+repo:
			parts := strings.SplitN(repo, "/", 2)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "name": parts[1], "private": true, "owner": map[string]string{"login": parts[0]}})
		case r.Method == http.MethodGet && r.URL.Path == path:
			if r.URL.Query().Get("state") != "all" {
				t.Error("issue replay lookup must include closed issues")
			}
			if remote == nil {
				_, _ = io.WriteString(w, "[]")
			} else {
				_ = json.NewEncoder(w).Encode(remote)
			}
		case r.Method == http.MethodPost && r.URL.Path == path:
			var item map[string]any
			if err := json.NewDecoder(r.Body).Decode(&item); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			creates++
			item["number"], item["state"] = creates, "open"
			remote = append(remote, item)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(item)
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, path+"/"):
			number, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, path+"/"))
			if err != nil || number < 1 || number > len(remote) {
				http.NotFound(w, r)
				return
			}
			issueReads++
			_ = json.NewEncoder(w).Encode(remote[number-1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer github.Close()
	s.Issues = gitprovider.NewGitHub(github.URL, "fake-github-token", github.Client())
	const operatorToken = "controlled-smoke-token"
	handler := Handler{Service: s, Token: operatorToken}
	mux := http.NewServeMux()
	mux.Handle("GET /factory/runs/{run}/plan", handler)
	mux.Handle("POST /factory/runs/{run}/{action}", handler)
	mux.Handle("POST /factory/runs/{run}/issues/{issue}/{action}", handler)
	operator := httptest.NewServer(mux)
	defer operator.Close()
	post := func(action string, payload any) Record {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, operator.URL+"/factory/runs/"+runID.String()+"/"+action, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+operatorToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := operator.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			raw, _ := io.ReadAll(resp.Body)
			t.Fatalf("POST %s: HTTP %d: %s", action, resp.StatusCode, raw)
		}
		var rec Record
		if err = json.NewDecoder(resp.Body).Decode(&rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	rec := post("plan", map[string]any{"plan": plan})
	approval := map[string]any{"digest": rec.Digest}
	post("approve", approval)
	post("publish", approval)
	post("publish", approval)
	post("smoke-schedule", approval)
	post("smoke-schedule", approval)
	remoteMu.Lock()
	created, reads := creates, issueReads
	remoteMu.Unlock()
	if created != 3 || reads == 0 {
		t.Fatalf("provider side effects: creates=%d, content reads=%d; want three issues and content revalidation", created, reads)
	}
	if n := count(t, db, `SELECT count(*) FROM tasks`); n != 2 {
		t.Fatalf("duplicate delivery or descendant materialized: tasks=%d", n)
	}

	client := fake.NewSimpleClientset()
	template := []byte(`apiVersion: batch/v1
kind: Job
metadata:
  name: worker-${JOB_ID}
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: worker
          image: ${WORKER_IMAGE}
          command: [claude-stub]
          env:
            - name: JOB_ID
              value: "${JOB_ID}"
            - name: TASK_ID
              value: "${TASK_ID}"
            - name: RUNTIME_ADAPTER
              value: "${RUNTIME_ADAPTER}"
`)
	controller := func(owner string) *dispatcher.Dispatcher {
		return &dispatcher.Dispatcher{
			Safety: &safety.PGStore{DB: db}, Broker: &safety.PGStore{DB: db}, BrokerURL: "http://broker.test",
			Store: dispatcher.NewPGStore(db), Creator: &dispatcher.ClientsetJobCreator{Client: client},
			Renderer: &dispatcher.Renderer{Template: template, WorkerImage: "controlled-worker:stub", Base: map[string]string{"RUNTIME_ADAPTER": "claude"}},
			Owner:    owner, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
	}
	ctx := context.Background()
	first := controller("f3-smoke-first")
	if n, err := first.DispatchOnce(ctx); err != nil || n != 2 {
		t.Fatalf("first dispatch = (%d, %v), want two independent jobs", n, err)
	}
	if n := count(t, db, `SELECT count(*) FROM jobs WHERE status='running'`); n != 2 {
		t.Fatalf("concurrent running jobs=%d, want 2", n)
	}
	// A fresh controller reuses durable leases rather than duplicating Jobs.
	second := controller("f3-smoke-restarted")
	if n, err := second.DispatchOnce(ctx); err != nil || n != 0 {
		t.Fatalf("restart dispatch = (%d, %v), want zero", n, err)
	}
	jobs, err := client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 2 {
		t.Fatalf("Kubernetes jobs = %+v, %v; want two", jobs, err)
	}
	for _, job := range jobs.Items {
		container := job.Spec.Template.Spec.Containers[0]
		if container.Image != "controlled-worker:stub" {
			t.Fatalf("unexpected worker image: %s", container.Image)
		}
		for _, env := range container.Env {
			if env.Name == "RUNTIME_ADAPTER" && env.Value != "stub" {
				t.Fatalf("factory job escaped stub mode: %s", env.Value)
			}
		}
	}
	exec(t, db, `UPDATE jobs SET status='succeeded',result_code='completed',completed_at=now() WHERE status='running'`)
	post("smoke-schedule", approval)
	if n, err := second.DispatchOnce(ctx); err != nil || n != 0 {
		t.Fatalf("worker completion unlocked descendant: dispatch=(%d, %v)", n, err)
	}
	if n := count(t, db, `SELECT count(*) FROM jobs`); n != 2 {
		t.Fatalf("worker completion materialized descendant: jobs=%d", n)
	}
	for idx, id := range []string{"api", "schema"} {
		post("issues/"+id+"/outcome", map[string]any{
			"digest": rec.Digest, "state": "merged_verified", "merged": true, "verified": true,
			"evidence": fmt.Sprintf("controlled smoke: %s merged at revision test-%d; integration checks passed at that revision", id, idx),
		})
		post("smoke-schedule", approval)
		if idx == 0 && count(t, db, `SELECT count(*) FROM jobs`) != 2 {
			t.Fatal("descendant unlocked before every predecessor was merged and verified")
		}
	}
	if n, err := second.DispatchOnce(ctx); err != nil || n != 1 {
		t.Fatalf("verified dependency dispatch = (%d, %v), want one descendant", n, err)
	}
	jobs, err = client.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{})
	if err != nil || len(jobs.Items) != 3 {
		t.Fatalf("final Kubernetes jobs = %+v, %v; want three", jobs, err)
	}
	t.Logf("F3 controlled smoke: run=%s digest=%s; three issues, two concurrent stub Jobs, zero restart duplicates, descendant released after both merge+verification attestations", runID, rec.Digest)
}
