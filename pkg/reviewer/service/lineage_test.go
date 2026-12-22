package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/types"
)

func setupGateBareRepo(t *testing.T) (bareURL string, commitSHA string) {
	t.Helper()
	skipIfNoGit(t)

	srcDir := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}

	run(srcDir, "init", "-q", "-b", "main", ".")
	if err := os.MkdirAll(filepath.Join(srcDir, "photo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "settings.py"), []byte("DEFINED_BUCKET = 'ok'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "photo", "tasks.py"), []byte("def run():\n    return settings.DEFINED_BUCKET\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(srcDir, "add", ".")
	run(srcDir, "commit", "-q", "-m", "initial")

	run(srcDir, "checkout", "-q", "-b", "featbranch")
	if err := os.WriteFile(filepath.Join(srcDir, "photo", "tasks.py"), []byte("def run():\n    return settings.MISSING_BUCKET_KEY\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(srcDir, "add", ".")
	run(srcDir, "commit", "-q", "-m", "pr commit")

	bare := t.TempDir()
	run(bare, "init", "-q", "--bare", ".")
	run(srcDir, "remote", "add", "origin", bare)
	run(srcDir, "push", "-q", "origin", "main:refs/heads/main")
	run(srcDir, "push", "-q", "origin", "HEAD:refs/pull/1/head")

	cmd := exec.Command("git", "rev-parse", "HEAD")
	cmd.Dir = srcDir
	shaBytes, err := cmd.Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD: %v", err)
	}
	return bare, strings.TrimSpace(string(shaBytes))
}

func TestModelBoundPromptsAndJSONExcludeLineage(t *testing.T) {
	plainComments := []types.LineComment{
		{FilePath: "app.go", LineNumber: 12, Importance: "CRITICAL", CommentBody: "nil dereference"},
	}
	lineageComments := []types.LineComment{
		{
			FilePath:      "app.go",
			LineNumber:    12,
			Importance:    "CRITICAL",
			CommentBody:   "nil dereference",
			LineageID:     types.FormatLineageID("first_pass", 1, 1, 1),
			Parents:       []string{"prior:i1:a1.1"},
			LineageEvents: []types.LineageEvent{{Stage: "first_pass", Action: types.LineageActionKept}},
		},
	}
	plainGates := []types.LineComment{
		{FilePath: "app.go", LineNumber: 0, Importance: "MEDIUM", CommentBody: "gate alert"},
	}
	lineageGates := []types.LineComment{
		{
			FilePath:      "app.go",
			LineNumber:    0,
			Importance:    "MEDIUM",
			CommentBody:   "gate alert",
			LineageID:     types.FormatLineageID("gates", 1, 1, 1),
			LineageEvents: []types.LineageEvent{{Stage: "gates", Action: types.LineageActionKept}},
		},
	}

	plainClaims := firstPassClaims(plainComments)
	lineageClaims := firstPassClaims(lineageComments)

	rawPlain, err := json.Marshal(plainClaims)
	if err != nil {
		t.Fatalf("marshal plain claims: %v", err)
	}
	rawLineage, err := json.Marshal(lineageClaims)
	if err != nil {
		t.Fatalf("marshal lineage claims: %v", err)
	}
	if string(rawPlain) != string(rawLineage) {
		t.Fatalf("firstPassClaim JSON changed with lineage:\nplain:   %s\nlineage: %s", rawPlain, rawLineage)
	}

	promptPlain, err := buildAgentPromptContent("main", nil, "", plainClaims, plainGates, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildAgentPromptContent plain: %v", err)
	}
	promptLineage, err := buildAgentPromptContent("main", nil, "", lineageClaims, lineageGates, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildAgentPromptContent lineage: %v", err)
	}
	if promptPlain != promptLineage {
		t.Fatalf("agent prompt changed when lineage was populated")
	}
	for _, forbidden := range []string{"lineage_id", "parents", "lineage_events", "first_pass:i1:a1.1", "gates:i1:a1.1"} {
		if strings.Contains(promptLineage, forbidden) {
			t.Errorf("agent prompt leaked %q", forbidden)
		}
	}

	var summaryPlain, summaryLineage string
	var classifyPlain, classifyLineage string
	captureFast := func(dst *string, reply string) *MockLLMClient {
		return &MockLLMClient{
			GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
				*dst = prompt
				return reply, 10, 5, 15, nil
			},
		}
	}
	cfg := PerformReviewConfig{Owner: "acme", RepoName: "example", PRNumber: 1}

	svcSumPlain := NewService(&MockGithubClient{}, nil, captureFast(&summaryPlain, "ok"))
	if _, err := svcSumPlain.generateComprehensiveSummary(cfg, plainComments, "body", "diff"); err != nil {
		t.Fatalf("generateComprehensiveSummary plain: %v", err)
	}
	svcSumLin := NewService(&MockGithubClient{}, nil, captureFast(&summaryLineage, "ok"))
	if _, err := svcSumLin.generateComprehensiveSummary(cfg, lineageComments, "body", "diff"); err != nil {
		t.Fatalf("generateComprehensiveSummary lineage: %v", err)
	}
	if summaryPlain != summaryLineage {
		t.Fatalf("summary prompt changed when lineage was populated")
	}

	svcClsPlain := NewService(&MockGithubClient{}, nil, captureFast(&classifyPlain, `[{"id":"RC-1","importance":"CRITICAL"}]`))
	if _, err := svcClsPlain.classifyCommentImportance(cfg, plainComments, "body", "", "diff"); err != nil {
		t.Fatalf("classifyCommentImportance plain: %v", err)
	}
	svcClsLin := NewService(&MockGithubClient{}, nil, captureFast(&classifyLineage, `[{"id":"RC-1","importance":"CRITICAL"}]`))
	if _, err := svcClsLin.classifyCommentImportance(cfg, lineageComments, "body", "", "diff"); err != nil {
		t.Fatalf("classifyCommentImportance lineage: %v", err)
	}
	if classifyPlain != classifyLineage {
		t.Fatalf("classification prompt changed when lineage was populated")
	}
	for _, forbidden := range []string{"lineage_id", "parents", "lineage_events", "first_pass:i1:a1.1"} {
		if strings.Contains(summaryLineage, forbidden) {
			t.Errorf("summary prompt leaked %q", forbidden)
		}
		if strings.Contains(classifyLineage, forbidden) {
			t.Errorf("classification prompt leaked %q", forbidden)
		}
	}
}

func TestRunAgentReviewLineageAssignmentAndAttempts(t *testing.T) {
	bare, sha := setupGateBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)

	agentJSON := `[
		{"file_path":"photo/tasks.py","line_number":2,"importance":"CRITICAL","comment_body":"confirmed bug","sources":["FP-1"]},
		{"file_path":"photo/tasks.py","line_number":1,"importance":"MEDIUM","comment_body":"second bug"},
		{"file_path":"SUMMARY","line_number":0,"comment_body":"summary"}
	]`
	resultLine, err := json.Marshal(map[string]any{"type": "result", "result": agentJSON})
	if err != nil {
		t.Fatalf("marshal result line: %v", err)
	}
	stream := "{\"type\":\"system\",\"subtype\":\"init\",\"model\":\"claude-fable-5\"}\n" + string(resultLine) + "\n"

	firstPass := []types.LineComment{{
		FilePath:    "photo/tasks.py",
		LineNumber:  2,
		Importance:  "CRITICAL",
		CommentBody: "first-pass catch",
		LineageID:   "first_pass:i1:a2.1",
	}}

	var observedAttempts []ProviderAttemptEvent
	spawner := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}
	cfg := AgentConfig{
		Invocation:   2,
		Attempt:      3,
		CloneRootDir: cloneRoot,
		LogsDir:      t.TempDir(),
		WallClock:    time.Minute,
		MaxTurns:     10,
		Model:        "claude-fable-5",
		RecordSpans:  true,
		AttemptObserver: func(ev ProviderAttemptEvent) error {
			observedAttempts = append(observedAttempts, ev)
			return nil
		},
	}

	out, err := RunAgentReview(context.Background(), cfg, spawner, "acme", "example", "main", 1, sha, firstPass)
	if err != nil {
		t.Fatalf("RunAgentReview: %v", err)
	}
	if len(out.Gates) != 1 {
		t.Fatalf("len(Gates)=%d, want 1: %+v", len(out.Gates), out.Gates)
	}
	if out.Gates[0].LineageID != "gates:i2:a3.1" {
		t.Errorf("gate LineageID = %q, want gates:i2:a3.1", out.Gates[0].LineageID)
	}

	var agentFindings []types.LineComment
	for _, c := range out.Comments {
		if c.FilePath != "SUMMARY" {
			agentFindings = append(agentFindings, c)
		}
	}
	if len(agentFindings) != 2 {
		t.Fatalf("len(agentFindings)=%d, want 2: %+v", len(agentFindings), agentFindings)
	}
	if agentFindings[0].LineageID != "agent:i2:a3.1" {
		t.Errorf("finding 0 LineageID = %q, want agent:i2:a3.1", agentFindings[0].LineageID)
	}
	if len(agentFindings[0].Parents) != 1 || agentFindings[0].Parents[0] != "first_pass:i1:a2.1" {
		t.Errorf("finding 0 Parents = %v, want [first_pass:i1:a2.1]", agentFindings[0].Parents)
	}
	if agentFindings[1].LineageID != "agent:i2:a3.2" {
		t.Errorf("finding 1 LineageID = %q, want agent:i2:a3.2", agentFindings[1].LineageID)
	}
	if len(observedAttempts) == 0 || observedAttempts[len(observedAttempts)-1].AttemptNumber != 3 {
		t.Errorf("expected ProviderAttemptEvent AttemptNumber=3, got %+v", observedAttempts)
	}

	spawnerOff := &fakeSpawner{proc: &fakeProcess{
		stdout: bytes.NewBufferString(stream),
		stderr: &bytes.Buffer{},
		killCh: make(chan struct{}),
	}}
	cfgOff := cfg
	cfgOff.RecordSpans = false
	cfgOff.AttemptObserver = nil
	outOff, err := RunAgentReview(context.Background(), cfgOff, spawnerOff, "acme", "example", "main", 1, sha, nil)
	if err != nil {
		t.Fatalf("RunAgentReview off: %v", err)
	}
	for _, c := range append(append([]types.LineComment(nil), outOff.Comments...), outOff.Gates...) {
		if c.LineageID != "" || len(c.Parents) != 0 || len(c.LineageEvents) != 0 {
			t.Errorf("RecordSpans=false produced lineage on %+v", c)
		}
	}
}

func TestFirstPassLineageAssignmentDispositionsAndMerge(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	client := &MockLLMClient{
		GetReviewFunc: func(prompt string) (string, int32, int32, int32, error) {
			mu.Lock()
			calls++
			c := calls
			mu.Unlock()
			if c == 2 {
				return "", 0, 0, 0, errors.New("transient error")
			}
			if c == 1 {
				return `[{"file_path":"a.go","line_number":10,"importance":"CRITICAL","comment_body":"bug one"},{"file_path":"b.go","line_number":20,"importance":"LOW","comment_body":"style nit"}]`, 10, 5, 15, nil
			}
			return `[{"file_path":"c.go","line_number":30,"importance":"MEDIUM","comment_body":"retry catch"}]`, 10, 5, 15, nil
		},
	}
	svc := NewService(&MockGithubClient{}, client, client)
	prompts := []Prompt{{Name: "s1", Content: "p"}, {Name: "s2", Content: "p"}}

	res := svc.runPrompts(context.Background(), PerformReviewConfig{
		Owner: "acme", RepoName: "example", PRNumber: 1, RecordSpans: true,
	}, prompts, svc.parseAIResponse)

	seen := map[string]types.LineComment{}
	for _, c := range res.Comments {
		seen[c.FilePath] = c
	}
	if got := seen["a.go"].LineageID; got != "first_pass:i1:a1.1" {
		t.Errorf("a.go lineage = %q, want first_pass:i1:a1.1", got)
	}
	if got := seen["b.go"].LineageID; got != "first_pass:i1:a1.2" {
		t.Errorf("b.go lineage = %q, want first_pass:i1:a1.2", got)
	}
	if got := seen["c.go"].LineageID; got != "first_pass:i2:a2.1" {
		t.Errorf("c.go lineage = %q, want first_pass:i2:a2.1", got)
	}

	mu.Lock()
	calls = 0
	mu.Unlock()
	offRes := svc.runPrompts(context.Background(), PerformReviewConfig{
		Owner: "acme", RepoName: "example", PRNumber: 1, RecordSpans: false,
	}, []Prompt{{Name: "s1", Content: "p"}}, svc.parseAIResponse)
	for _, c := range offRes.Comments {
		if c.LineageID != "" {
			t.Errorf("expected empty LineageID with RecordSpans=false, got %q", c.LineageID)
		}
	}

	claims := firstPassClaims([]types.LineComment{seen["a.go"], seen["b.go"], seen["c.go"]})
	agentFindings := []types.LineComment{
		{
			ID: "A-1", FilePath: "a.go", LineNumber: 10, Importance: "CRITICAL",
			CommentBody: "confirmed bug one", Sources: []string{"FP-1"},
			LineageID: "agent:i1:a1.1",
		},
		{
			FilePath: "b.go", LineNumber: 20,
			Disposition: &types.Disposition{
				SourceID: "FP-2", State: StateRejected, Reason: "false positive",
				Evidence: []types.EvidenceRef{{File: "b.go", Line: 20}},
			},
		},
		{
			ID: "A-2", FilePath: "c.go", LineNumber: 32, Importance: "LOW",
			CommentBody: "agent finding near FP-3",
			LineageID:   "agent:i1:a1.2",
		},
	}
	findings, activeFP, records := ApplyDispositions(agentFindings, claims)
	if len(findings) != 2 {
		t.Fatalf("len(findings)=%d, want 2", len(findings))
	}
	if len(findings[0].Parents) != 1 || findings[0].Parents[0] != "first_pass:i1:a1.1" {
		t.Errorf("agent finding parents = %v, want [first_pass:i1:a1.1]", findings[0].Parents)
	}
	if len(activeFP) != 0 {
		t.Fatalf("len(activeFP)=%d, want 0", len(activeFP))
	}
	recByID := map[string]types.LineComment{}
	for _, r := range records {
		recByID[r.LineageID] = r
	}
	if r := recByID["first_pass:i1:a1.2"]; r.State != StateRejected || len(r.LineageEvents) == 0 || r.LineageEvents[0].Action != types.LineageActionDropped {
		t.Errorf("rejected record missing dropped lineage event: %+v", r)
	}
	if r := recByID["first_pass:i2:a2.1"]; r.State != StateUnverified || len(r.LineageEvents) == 0 || r.LineageEvents[0].Action != types.LineageActionDropped {
		t.Errorf("unexamined record missing dropped lineage event: %+v", r)
	}

	dupFP := seen["c.go"]
	dupFP.Importance = "CRITICAL"
	merged, mergedRecs := MergeFindingsWithRecords(
		FindingSet{Provenance: "agent", Comments: findings},
		FindingSet{Provenance: "first-pass", Comments: []types.LineComment{dupFP}},
	)
	if len(merged) != 2 || len(mergedRecs) != 1 {
		t.Fatalf("merged=%d mergedRecs=%d, want 2 and 1", len(merged), len(mergedRecs))
	}
	if len(merged[1].Parents) != 1 || merged[1].Parents[0] != "first_pass:i2:a2.1" {
		t.Errorf("proximity survivor parents = %v, want [first_pass:i2:a2.1]", merged[1].Parents)
	}
	if merged[1].Importance != "MEDIUM" {
		t.Errorf("expected proximity severity upgrade to MEDIUM, got %q", merged[1].Importance)
	}
	if mergedRecs[0].LineageID != "first_pass:i2:a2.1" {
		t.Errorf("proximity record lineage = %q, want first_pass:i2:a2.1", mergedRecs[0].LineageID)
	}

	carried, _ := CarryForwardFindings(merged, nil)
	for _, c := range carried {
		if c.LineageID != "" || len(c.Parents) != 0 || len(c.LineageEvents) != 0 {
			t.Errorf("CarryForwardFindings leaked prior-run lineage: %+v", c)
		}
	}
}
