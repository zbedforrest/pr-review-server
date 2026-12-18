package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pr-review-server/config"
	"pr-review-server/db"
	"pr-review-server/gcs"
	"pr-review-server/pkg/approval"
	"pr-review-server/pkg/reviewer/payload"
	"pr-review-server/pkg/reviewer/types"
)

type approvalRunHistoryFixture struct {
	db.Database
	runs  []db.ReviewRun
	calls int
}

func (f *approvalRunHistoryFixture) ListReviewRuns(filter db.ReviewRunFilter) ([]db.ReviewRun, error) {
	f.calls++
	var rows []db.ReviewRun
	for _, run := range f.runs {
		if !filter.BeforeAcceptedAt.IsZero() && (run.AcceptedAt.After(filter.BeforeAcceptedAt) || (run.AcceptedAt.Equal(filter.BeforeAcceptedAt) && run.RunID >= filter.BeforeRunID)) {
			continue
		}
		rows = append(rows, run)
		if len(rows) == filter.Limit {
			break
		}
	}
	return rows, nil
}

func approvalPRismFixture(t *testing.T) (*Server, *approvalRunHistoryFixture, approval.Target, payload.Payload) {
	t.Helper()
	sha := strings.Repeat("a", 40)
	target := approval.Target{Owner: "acme", Repo: "example", Number: 7, ExpectedHeadSHA: sha}
	run := db.ReviewRun{RunID: "run-fixture", RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: sha, Status: db.ReviewRunStatusCompleted, AcceptedAt: time.Unix(1, 0), UpdatedAt: time.Unix(2, 0)}
	run.JSONPath = gcs.ReviewRunJSONFileName(run.RepoOwner, run.RepoName, run.PRNumber, sha, run.RunID)
	history := &approvalRunHistoryFixture{runs: []db.ReviewRun{run}}
	s := &Server{db: history, cfg: &config.Config{ReviewsDir: t.TempDir()}}
	pl := payload.Payload{SchemaVersion: "2", Owner: "acme", Repo: "example", PRNumber: 7, CommitSHA: sha, ReviewRun: &payload.ReviewRunInfo{RunID: run.RunID, JSONPath: run.JSONPath, CompletedAt: time.Unix(2, 0)}, Findings: []payload.Finding{{ID: "old", File: "file.go", Line: 12, Comment: "missing validation", State: "rejected", Active: false}, {ID: "summary", File: "SUMMARY", Comment: "overall assessment", State: "confirmed", Active: true}, {ID: "check", File: "CHECK", Comment: "check outcome", State: "confirmed", Active: true}}}
	writeApprovalSidecar(t, s, run.JSONPath, pl)
	return s, history, target, pl
}

func writeApprovalSidecar(t *testing.T, s *Server, name string, pl payload.Payload) {
	t.Helper()
	file := filepath.Join(s.cfg.ReviewsDir, name)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, body, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestApprovalPRismPreservesInactiveAndSummaryEvidence(t *testing.T) {
	s, _, target, _ := approvalPRismFixture(t)
	sources, evidence, concerns, endpoints, err := s.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 1 || sources[0].Completion != "completed" || len(evidence) != 4 || len(concerns) != 1 {
		t.Fatalf("lost evidence: sources=%+v evidence=%+v concerns=%+v", sources, evidence, concerns)
	}
	if concerns[0].Disposition != "" || !strings.Contains(concerns[0].ID, "run-fixture") {
		t.Fatal("inactive finding pre-resolved or lost run identity")
	}
	if concerns[0].Path != "file.go" || concerns[0].StartLine != 12 || concerns[0].EndLine != 12 {
		t.Fatalf("finding anchor missing: %+v", concerns[0])
	}
	for _, endpoint := range endpoints {
		if !endpoint.Complete {
			t.Fatalf("incomplete %+v", endpoint)
		}
	}
}

func TestApprovalPRismKeepsCurrentVerdictsAndRequiredCheckVeto(t *testing.T) {
	for _, mode := range []string{"run", "check"} {
		t.Run(mode, func(t *testing.T) {
			s, history, target, pl := approvalPRismFixture(t)
			if mode == "run" {
				history.runs[0].Verdict = "request_changes"
			} else {
				pl.RequiredChecks = &payload.RequiredChecksInfo{Issued: 1, Answered: 1, Violated: 1}
				writeApprovalSidecar(t, s, history.runs[0].JSONPath, pl)
			}
			sources, _, _, _, err := s.collectApprovalPRism(context.Background(), target)
			if err != nil {
				t.Fatal(err)
			}
			if len(sources) != 1 || sources[0].Verdict != "request_changes" {
				t.Fatalf("request-changes verdict lost: %+v", sources)
			}
		})
	}
}

func TestApprovalPRismStageFallbackNeedsExplicitPermission(t *testing.T) {
	s, history, target, pl := approvalPRismFixture(t)
	history.runs[0].ModelFallback = false
	pl.ReviewRun.Models = []payload.ModelUse{{Stage: "first_pass", Provider: "fixture", RequestedModel: "requested", ServedModel: "fallback", ServingModelVerified: true, Fallback: true}}
	writeApprovalSidecar(t, s, history.runs[0].JSONPath, pl)
	sources, _, _, _, err := s.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if !sources[0].Incomplete {
		t.Fatal("stage fallback bypassed permission check")
	}
}

func TestApprovalPRismRejectsMutableOrMismatchedSidecar(t *testing.T) {
	for _, mode := range []string{"mutable", "sha", "run", "missing", "partial"} {
		t.Run(mode, func(t *testing.T) {
			s, history, target, pl := approvalPRismFixture(t)
			switch mode {
			case "mutable":
				history.runs[0].JSONPath = "latest.json"
			case "sha":
				pl.CommitSHA = strings.Repeat("b", 40)
			case "run":
				pl.ReviewRun.RunID = "different"
			case "missing":
				history.runs[0].JSONPath = ""
			case "partial":
				pl.RequiredChecks = &payload.RequiredChecksInfo{Issued: 2, Answered: 1}
			}
			writeApprovalSidecar(t, s, gcs.ReviewRunJSONFileName("acme", "example", 7, target.ExpectedHeadSHA, "run-fixture"), pl)
			sources, _, _, _, err := s.collectApprovalPRism(context.Background(), target)
			if err != nil {
				t.Fatal(err)
			}
			if len(sources) != 1 || !sources[0].Incomplete {
				t.Fatalf("unsafe source accepted: %+v", sources)
			}
		})
	}
}

func TestApprovalPRismPaginatesAndRetainsRunningReview(t *testing.T) {
	s, history, target, _ := approvalPRismFixture(t)
	history.runs = nil
	for index := 101; index > 0; index-- {
		history.runs = append(history.runs, db.ReviewRun{RunID: strings.Repeat("x", index), RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: target.ExpectedHeadSHA, Status: db.ReviewRunStatusRunning, AcceptedAt: time.Unix(int64(index), 0)})
	}
	sources, _, _, endpoints, err := s.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatal(err)
	}
	if history.calls != 2 || len(sources) != 101 || !endpoints[0].Complete {
		t.Fatalf("pagination lost: calls=%d sources=%d endpoints=%+v", history.calls, len(sources), endpoints)
	}
	if sources[0].Completion != "running" {
		t.Fatal("running source lost")
	}
}

func TestApprovalPRismReusesAnImmutableSidecarAlreadyRead(t *testing.T) {
	s, history, target, _ := approvalPRismFixture(t)
	if _, _, _, _, err := s.collectApprovalPRism(context.Background(), target); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(s.cfg.ReviewsDir, history.runs[0].JSONPath)); err != nil {
		t.Fatal(err)
	}
	sources, _, _, _, err := s.collectApprovalPRism(context.Background(), target)
	if err != nil || len(sources) != 1 || sources[0].Incomplete {
		t.Fatalf("second collection did not reuse the sidecar: %+v %v", sources, err)
	}
}

func TestApprovalPRismAcceptsSHA256CommitSHA(t *testing.T) {
	sha := strings.Repeat("a", 64)
	target := approval.Target{Owner: "acme", Repo: "example", Number: 7, ExpectedHeadSHA: sha}
	run := db.ReviewRun{RunID: "run-sha256", RepoOwner: "acme", RepoName: "example", PRNumber: 7, CommitSHA: sha, Status: db.ReviewRunStatusCompleted, AcceptedAt: time.Unix(1, 0), UpdatedAt: time.Unix(2, 0)}
	run.JSONPath = gcs.ReviewRunJSONFileName(run.RepoOwner, run.RepoName, run.PRNumber, sha, run.RunID)
	history := &approvalRunHistoryFixture{runs: []db.ReviewRun{run}}
	s := &Server{db: history, cfg: &config.Config{ReviewsDir: t.TempDir()}}
	pl := payload.Payload{SchemaVersion: "2", Owner: "acme", Repo: "example", PRNumber: 7, CommitSHA: sha, ReviewRun: &payload.ReviewRunInfo{RunID: run.RunID, JSONPath: run.JSONPath, CompletedAt: time.Unix(2, 0)}, Findings: []payload.Finding{{ID: "f1", File: "file.go", Line: 12, Comment: "missing validation", State: "confirmed", Active: true}}}
	writeApprovalSidecar(t, s, run.JSONPath, pl)

	sources, evidence, concerns, endpoints, err := s.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatalf("collectApprovalPRism rejected 64-char SHA: %v", err)
	}
	if len(sources) != 1 || sources[0].RevisionRelation != "current" || len(evidence) != 2 || len(concerns) != 1 || concerns[0].OriginalRevision != sha {
		t.Fatalf("unexpected result: sources=%+v evidence=%+v concerns=%+v", sources, evidence, concerns)
	}
	for _, endpoint := range endpoints {
		if !endpoint.Complete {
			t.Fatalf("incomplete %+v", endpoint)
		}
	}
}

func TestApprovalPRismStripsLineageFromEvidenceAndPreload(t *testing.T) {
	baseServer, baseHistory, target, basePl := approvalPRismFixture(t)
	basePl.ReviewRun.Ensemble = map[string]any{
		"launched": 2,
		"valid":    2,
		"merged":   2,
		"runs": []any{
			map[string]any{
				"invocation": 1,
				"status":     "valid",
				"comments": []any{
					map[string]any{"file": "file.go", "line": 12, "severity": "MEDIUM", "comment": "missing validation"},
				},
			},
		},
		"verify": map[string]any{
			"mode":      "on",
			"status":    "applied",
			"decisions": map[string]any{"keep": 1},
			"missing":   []any{"F2"},
			"invalid":   []any{"F3"},
		},
		"gate": map[string]any{
			"mode":   "on",
			"status": "applied",
			"grades": map[string]any{"GOOD": 1},
		},
		"rewrite": map[string]any{
			"mode":      "on",
			"status":    "applied",
			"items":     1,
			"rewritten": 1,
		},
	}
	writeApprovalSidecar(t, baseServer, baseHistory.runs[0].JSONPath, basePl)

	lineageServer, lineageHistory, _, lineagePl := approvalPRismFixture(t)
	lineagePl.Findings[0].LineageID = "ensemble_merge:i1:a1.1"
	lineagePl.Findings[0].Parents = []string{"agent:i1:a1.1", "agent:i2:a1.1"}
	lineagePl.Findings[0].LineageEvents = []types.LineageEvent{
		{Stage: "ensemble_merge", Action: types.LineageActionClustered, Reason: "author"},
		{Stage: "verify", Action: types.LineageActionKept},
	}
	lineagePl.KilledFindings = []payload.KilledFinding{{
		ID: "killed-1", LineageID: "agent:i1:a1.9", File: "old.go", Line: 4, Severity: "medium",
		Comment: "inherited issue", Stage: "scope_filter", Action: types.LineageActionDropped, Reason: "inherited_path",
	}}
	lineagePl.ReviewRun.Ensemble = map[string]any{
		"launched": 2,
		"valid":    2,
		"merged":   2,
		"runs": []any{
			map[string]any{
				"invocation":      1,
				"status":          "valid",
				"assistant_turns": 7,
				"comments": []any{
					map[string]any{"file": "file.go", "line": 12, "severity": "MEDIUM", "comment": "missing validation", "lineage_id": "agent:i1:a1.1", "id": "file.go:12:abc"},
				},
			},
		},
		"verify": map[string]any{
			"mode":              "on",
			"status":            "applied",
			"decisions":         map[string]any{"keep": 1},
			"finding_decisions": map[string]any{"ensemble_merge:i1:a1.1": "keep"},
			"missing":           []any{"F2"},
			"invalid":           []any{"F3"},
			"missing_lineage":   []any{"ensemble_merge:i1:a1.2"},
			"invalid_lineage":   []any{"ensemble_merge:i1:a1.3"},
		},
		"gate": map[string]any{
			"mode":              "on",
			"status":            "applied",
			"grades":            map[string]any{"GOOD": 1},
			"finding_decisions": map[string]any{"ensemble_merge:i1:a1.1": "kept"},
		},
		"rewrite": map[string]any{
			"mode":              "on",
			"status":            "applied",
			"items":             1,
			"rewritten":         1,
			"finding_decisions": map[string]any{"ensemble_merge:i1:a1.1": "revised"},
		},
	}
	writeApprovalSidecar(t, lineageServer, lineageHistory.runs[0].JSONPath, lineagePl)

	baseSources, baseEvidence, baseConcerns, _, err := baseServer.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatalf("base collectApprovalPRism: %v", err)
	}
	linSources, linEvidence, linConcerns, _, err := lineageServer.collectApprovalPRism(context.Background(), target)
	if err != nil {
		t.Fatalf("lineage collectApprovalPRism: %v", err)
	}

	if len(baseEvidence) != len(linEvidence) {
		t.Fatalf("evidence count base=%d lineage=%d", len(baseEvidence), len(linEvidence))
	}
	for i := range baseEvidence {
		if baseEvidence[i].Body != linEvidence[i].Body {
			t.Fatalf("evidence[%d] (%s) body mismatch:\nbase:    %s\nlineage: %s", i, baseEvidence[i].Kind, baseEvidence[i].Body, linEvidence[i].Body)
		}
		if baseEvidence[i].BodyDigest != linEvidence[i].BodyDigest {
			t.Fatalf("evidence[%d] (%s) digest mismatch: base=%s lineage=%s", i, baseEvidence[i].Kind, baseEvidence[i].BodyDigest, linEvidence[i].BodyDigest)
		}
	}

	baseSnap := approval.Snapshot{
		Target:   target,
		Revision: approval.Revision{Head: target.ExpectedHeadSHA},
		Sources:  baseSources,
		Evidence: baseEvidence,
		Concerns: baseConcerns,
	}
	baseSnap.Digest = approval.SnapshotDigest(baseSnap)

	linSnap := approval.Snapshot{
		Target:   target,
		Revision: approval.Revision{Head: target.ExpectedHeadSHA},
		Sources:  linSources,
		Evidence: linEvidence,
		Concerns: linConcerns,
	}
	linSnap.Digest = approval.SnapshotDigest(linSnap)

	if baseSnap.Digest != linSnap.Digest {
		t.Fatalf("snapshot digest changed with lineage: base=%s lineage=%s", baseSnap.Digest, linSnap.Digest)
	}

	basePreload, err := approval.BuildPreload(context.Background(), baseSnap, nil)
	if err != nil {
		t.Fatalf("base BuildPreload: %v", err)
	}
	linPreload, err := approval.BuildPreload(context.Background(), linSnap, nil)
	if err != nil {
		t.Fatalf("lineage BuildPreload: %v", err)
	}
	if basePreload.Text != linPreload.Text {
		t.Fatalf("approval preload prompt changed when lineage was populated")
	}
	for _, forbidden := range []string{
		"lineage_id", "parents", "lineage_events", "killed_findings",
		"finding_decisions", "missing_lineage", "invalid_lineage",
		"ensemble_merge:i1:a1", "agent:i1:a1",
	} {
		if strings.Contains(linPreload.Text, forbidden) {
			t.Errorf("approval preload prompt leaked %q", forbidden)
		}
	}
}
