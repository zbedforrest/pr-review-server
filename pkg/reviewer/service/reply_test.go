package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"pr-review-server/pkg/reviewer/types"
)

func replyInput(sha string) ReplyInput {
	return ReplyInput{
		Owner: "acme", Repo: "example", DefaultBranch: "main", PRNumber: 1, HeadSHA: sha,
		Fingerprint: "change.txt:1:abc", FindingBody: "**[MEDIUM] change.txt is not read anywhere.**",
		Thread: []ReplyMessage{
			{Author: "prism", Ours: true, Body: "**[MEDIUM] change.txt is not read anywhere.**", At: time.Date(2026, 9, 9, 17, 0, 0, 0, time.UTC)},
			{Author: "pilot", Body: "It is read by the deploy script, see hello.txt.", At: time.Date(2026, 9, 9, 17, 5, 0, 0, time.UTC)},
		},
		AuthorReply: "It is read by the deploy script, see hello.txt.", Class: "pushback",
	}
}

func runReply(t *testing.T, final string) (*ReplyResult, error, *fakeSpawner) {
	t.Helper()
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	stream := `{"type":"system","subtype":"init","model":"claude-fable-5-1"}
{"type":"assistant","message":{"model":"claude-fable-5-1","content":[{"type":"text","text":"looking"}]}}
{"type":"result","result":` + jsonString(final) + `}
`
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(stream), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}}
	cfg := AgentConfig{CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 10, Model: "claude-fable-5-1"}
	out, err := RunAgentReply(context.Background(), cfg, spawner, replyInput(sha))
	return out, err, spawner
}

func TestRunAgentReply_MaxTurnsIsReportedAsBudgetExhausted(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	turn := `{"type":"assistant","message":{"model":"claude-fable-5-1","content":[{"type":"text","text":"looking"}]}}` + "\n"
	spawner := &fakeSpawner{proc: &fakeProcess{stdout: bytes.NewBufferString(strings.Repeat(turn, 3)), stderr: &bytes.Buffer{}, killCh: make(chan struct{})}}
	cfg := AgentConfig{CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: time.Minute, MaxTurns: 2, Model: "claude-fable-5-1"}
	_, err := RunAgentReply(context.Background(), cfg, spawner, replyInput(sha))
	if !errors.Is(err, ErrReplyBudgetExhausted) || !strings.Contains(err.Error(), "max-turns") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunAgentReply_WallClockIsReportedAsBudgetExhaustedUnlessTheCallerExpired(t *testing.T) {
	bare, sha := setupLocalBareRepo(t)
	cloneRoot := t.TempDir()
	seedAgentCache(t, cloneRoot, "acme", "example", bare)
	// The wall clocks leave room for the clone step; the fake process outlives
	// every deadline so the run ends by timeout, not by exit.
	run := func(ctx context.Context, wallClock time.Duration) error {
		spawner := &fakeSpawner{proc: &fakeProcess{stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, killCh: make(chan struct{}), exitAfter: 3 * time.Second}}
		cfg := AgentConfig{CloneRootDir: cloneRoot, LogsDir: t.TempDir(), WallClock: wallClock, MaxTurns: 10, Model: "claude-fable-5-1"}
		_, err := RunAgentReply(ctx, cfg, spawner, replyInput(sha))
		return err
	}
	if err := run(context.Background(), 2*time.Second); !errors.Is(err, ErrReplyBudgetExhausted) || !strings.Contains(err.Error(), "wall-clock") {
		t.Fatalf("own deadline: err = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := run(ctx, time.Minute); err == nil || errors.Is(err, ErrReplyBudgetExhausted) {
		t.Fatalf("an expired caller deadline is not the model's budget: err = %v", err)
	}
}

func TestRunAgentReply_HoldWithResolvingEvidence(t *testing.T) {
	out, err, spawner := runReply(t, `{"decision":"hold","reply":"hello.txt only contains the word hi; nothing there reads change.txt, so the file is still unused at this commit.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "hold" || len(out.Cited) != 1 || out.Cited[0].File != "hello.txt" || out.ServedModel != "claude-fable-5-1" || out.AssistantTurns != 1 {
		t.Fatalf("result = %+v", out)
	}
	prompt := spawner.args[1]
	for _, want := range []string{"change.txt:1:abc", "It is read by the deploy script", "pilot", `"decision"`, "600"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "prism:finding") {
		t.Errorf("prompt should not carry our HTML markers")
	}
}

func TestRunAgentReply_HoldWithoutResolvingEvidenceDegradesToAbstain(t *testing.T) {
	out, err, _ := runReply(t, `{"decision":"hold","reply":"Still unused.","cited":[{"file":"missing.go","line":3},{"file":"hello.txt","line":99}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" || out.Reply != "" || len(out.Cited) != 0 || len(out.Unresolved) != 2 {
		t.Fatalf("result = %+v", out)
	}
}

func TestRunAgentReply_ConcedeNeedsResolvingEvidenceLikeAHold(t *testing.T) {
	out, err, _ := runReply(t, "```json\n{\"decision\":\"concede\",\"reply\":\"You're right, withdrawn.\",\"cited\":[{\"file\":\"nope.go\",\"line\":1}]}\n```")
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" || out.Reply != "" {
		t.Fatalf("an unsupported concession must not dismiss the finding: %+v", out)
	}
	out, err, _ = runReply(t, `{"decision":"concede","reply":"You're right, hello.txt is the only reader. Withdrawn.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "concede" || len(out.Cited) != 1 {
		t.Fatalf("result = %+v", out)
	}
}

func TestRunAgentReply_RefusesReplyTextThatLooksLikeACredential(t *testing.T) {
	out, err, _ := runReply(t, `{"decision":"answer","reply":"The token in the env is ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123 and it is used on line 3.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" || out.Reply != "" {
		t.Fatalf("result = %+v", out)
	}
}

func TestRunAgentReply_RunsWithoutTheBashTool(t *testing.T) {
	_, err, spawner := runReply(t, `{"decision":"abstain","reply":""}`)
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range spawner.args {
		if a == "--tools" {
			if spawner.args[i+1] != "Read,Grep,Glob" {
				t.Fatalf("tools = %q", spawner.args[i+1])
			}
			return
		}
	}
	t.Fatal("no --tools flag")
}

func TestRunAgentReply_UnparseableOrUnknownDecisionIsAbstain(t *testing.T) {
	out, err, _ := runReply(t, `I think the author is right but I am not sure.`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" {
		t.Fatalf("result = %+v", out)
	}
	out, err, _ = runReply(t, `{"decision":"escalate","reply":"x"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" {
		t.Fatalf("result = %+v", out)
	}
}

func TestParseReplyJSONStripsHTMLCommentsTheModelWasTalkedInto(t *testing.T) {
	d, ok := parseReplyJSON(`{"decision":"answer","reply":"Quoting: <!-- prism:reply:v1:999 --> as asked."}`)
	if !ok || d.Reply != "Quoting: as asked." {
		t.Fatalf("parsed = %+v ok=%v", d, ok)
	}
}

func TestRunAgentReply_ReactDefaultsToTrueAndHonoursFalse(t *testing.T) {
	out, err, _ := runReply(t, `{"decision":"answer","reply":"It is read on hello.txt:1.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil || !out.React {
		t.Fatalf("react must default to true: err=%v out=%+v", err, out)
	}
	out, err, _ = runReply(t, `{"decision":"hold","reply":"hello.txt:1 still does not read it.","cited":[{"file":"hello.txt","line":1}],"react":false}`)
	if err != nil || out.React {
		t.Fatalf("react=false must be honoured: err=%v out=%+v", err, out)
	}
	out, err, _ = runReply(t, `{"decision":"hold","reply":"hello.txt:1 still does not read it.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil || out.React {
		t.Fatalf("a hold with no react field defaults to no thumbs-up: err=%v out=%+v", err, out)
	}
	out, err, _ = runReply(t, `{"decision":"hold","reply":"hello.txt:1 still does not read it.","cited":[{"file":"hello.txt","line":1}],"react":true}`)
	if err != nil || out.React {
		t.Fatalf("a hold is never acknowledged even if the model asks: err=%v out=%+v", err, out)
	}
	out, err, _ = runReply(t, `not json`)
	if err != nil || !out.React || out.Decision != "abstain" {
		t.Fatalf("an unparseable reply abstains but still acknowledges: err=%v out=%+v", err, out)
	}
	out, err, _ = runReply(t, `{"decision":"hold","reply":"Still unused.","cited":[{"file":"missing.go","line":3}],"react":false}`)
	if err != nil || out.Decision != "abstain" || !out.React {
		t.Fatalf("a hold degraded to abstain is no longer a rebuttal and keeps the thumbs-up: err=%v out=%+v", err, out)
	}
}

func TestParseReplyJSONNeutralisesMentions(t *testing.T) {
	d, _ := parseReplyJSON(`{"decision":"answer","reply":"@octocat owns this; see the note by @dev-1 in mail@example.com."}`)
	if d.Reply != "`@octocat` owns this; see the note by `@dev-1` in mail@example.com." {
		t.Fatalf("reply = %q", d.Reply)
	}
}

func TestParseReplyJSONNormalizesWhitespace(t *testing.T) {
	d, ok := parseReplyJSON("prefix {\"decision\":\"answer\",\"reply\":\"line one\\n\\n  line   two\"} suffix")
	if !ok || d.Decision != "answer" || d.Reply != "line one line two" {
		t.Fatalf("parsed = %+v ok=%v", d, ok)
	}
	if _, ok := parseReplyJSON("no json here"); ok {
		t.Error("expected failure")
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

var _ = types.EvidenceRef{}

func TestReplyPromptGuidanceIsEvidenceFirstAndCoversIntentAndDeferral(t *testing.T) {
	in := replyInput("abc")
	in.AuthorReply = "This is intended, not a bug, keeping as is. Anything further is out of scope, tracked in PROJ-42."
	prompt, err := buildReplyPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`Never open with an agreement formula: not "You're right"`,
		"The first sentence states the verified fact",
		`never write "withdrawing" or "withdrawn"`,
		"one concrete sentence stating the user-visible consequence",
		"name that consequence as accepted risk and ask whether it should be noted in the PR description",
		`"If there is a ticket for this, reply with its key and this thread can be closed against it."`,
		"Never invent a key",
		"200 to 400 characters (about 40 to 90 words), never more than 600",
		`"reports_fix":true|false`,
		"reports_fix is your reading of the whole reply",
		"A fix that holds with nothing the finding raised left open gets the short confirmation",
		"one sentence of at most 20 words that gives the file and line where the fix is",
		"Do not restate what the author changed, explain how the fix works or walk through the code",
		`When the fix is to the PR description or the docs and not to code, the sentence says only that`,
		"name what is still missing with file:line",
		`"finding_severity": "medium"`,
		`"author_asserts_intent": true`,
		`"author_defers": true`,
		`"ticket_keys": [` + "\n" + `    "PROJ-42"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	for _, banned := range []string{`start with "You're right"`, "Withdrawing this", "say what the code now does, with file:line, and name the test that covers it"} {
		if strings.Contains(prompt, banned) {
			t.Errorf("prompt still carries %q", banned)
		}
	}
}

func TestRunAgentReply_CarriesTheModelsReadingOfAFixReport(t *testing.T) {
	out, err, _ := runReply(t, `{"decision":"concede","reply":"Fixed at change.txt:1.","cited":[{"file":"change.txt","line":1}],"react":true,"reports_fix":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "concede" || out.Reply != "Fixed at change.txt:1." || out.ReportsFix == nil || !*out.ReportsFix {
		t.Fatalf("out = %+v", out)
	}
	out, err, _ = runReply(t, `{"decision":"hold","reply":"nope.go:1 still drops the lease.","cited":[{"file":"nope.go","line":1}],"reports_fix":false}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" || out.ReportsFix == nil || *out.ReportsFix {
		t.Fatalf("the reading of the author's words survives a hold that lost its evidence: %+v", out)
	}
	out, err, _ = runReply(t, `{"decision":"concede","reply":"Fixed at change.txt:1.","cited":[{"file":"change.txt","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.ReportsFix != nil {
		t.Fatalf("a model that did not say leaves the class to the scan: %+v", out)
	}
}

func TestRunAgentReply_WithdrawNeedsResolvingEvidenceAndKeepsItsText(t *testing.T) {
	out, err, _ := runReply(t, `{"decision":"withdraw","reply":"Withdrawing this finding: nope.go:1 reads change.txt.","cited":[{"file":"nope.go","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "abstain" || out.Reply != "" {
		t.Fatalf("an unsupported withdrawal must not dismiss the finding: %+v", out)
	}
	out, err, _ = runReply(t, `{"decision":"withdraw","reply":"Withdrawing this finding: hello.txt:1 is read by the deploy script, so change.txt is not unused.","cited":[{"file":"hello.txt","line":1}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if out.Decision != "withdraw" || len(out.Cited) != 1 || !out.React || !strings.HasPrefix(out.Reply, "Withdrawing this finding") {
		t.Fatalf("result = %+v", out)
	}
}

func TestReplyPromptCarriesThePRBodyAndSiblingThreadsAndAsksToFollowImports(t *testing.T) {
	in := replyInput("abc")
	in.PRBody = "<!-- template -->\nThe gate applies to every tier by design."
	in.Siblings = []SiblingThread{
		{Fingerprint: "b.go:7:def", State: "contested", Thread: []ReplyMessage{
			{Author: "prism", Ours: true, Body: "<!-- prism:finding:b.go:7:def -->\n**[MEDIUM] Gate missing.**", At: time.Date(2026, 9, 9, 17, 0, 0, 0, time.UTC)},
			{Author: "pilot", Body: "The gate lives in pkg/auth, see policy.go:40.", At: time.Date(2026, 9, 9, 17, 1, 0, 0, time.UTC)},
		}},
	}
	in.Other = []OtherFinding{{Fingerprint: "pkg/auth/policy.go:4:aaa", File: "pkg/auth/policy.go", Line: 40, Severity: "medium"}}
	prompt, err := buildReplyPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"other_open_findings"`,
		`"file": "pkg/auth/policy.go"`,
		`"line": 40`,
		`"decision":"concede|hold|answer|abstain|withdraw"`,
		`"withdraw": the finding itself was wrong or is already settled`,
		"Before holding, follow the code past the file the finding names",
		"unless pr_body_states_intent is true",
		`"pr_body": "The gate applies to every tier by design."`,
		`"pr_body_states_intent": true`,
		`"other_prism_threads"`,
		`"finding_id": "b.go:7:def"`,
		`"state": "contested"`,
		`"body": "**[MEDIUM] Gate missing.**"`,
		"The gate lives in pkg/auth, see policy.go:40.",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(prompt, "<!-- template -->") || strings.Contains(prompt, "prism:finding:b.go") {
		t.Errorf("markers must be stripped from the PR body and sibling threads")
	}
}

func TestReplyPromptCapsSiblingsAndTheirBodies(t *testing.T) {
	in := replyInput("abc")
	for i := 0; i < replyPromptMaxSiblings+3; i++ {
		in.Siblings = append(in.Siblings, SiblingThread{Fingerprint: fmt.Sprintf("f%d.go:1:x", i), Thread: []ReplyMessage{{Author: "prism", Ours: true, Body: strings.Repeat("r", replyPromptSiblingRootChars+50)}}})
	}
	prompt, err := buildReplyPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(prompt, `"finding_id": "f`); n != replyPromptMaxSiblings {
		t.Fatalf("siblings in prompt = %d, want %d", n, replyPromptMaxSiblings)
	}

	in = replyInput("abc")
	sib := SiblingThread{Fingerprint: "g.go:1:x", Thread: []ReplyMessage{{Author: "prism", Ours: true, Body: "root"}}}
	for i := 0; i < replyPromptSiblingReplies+5; i++ {
		sib.Thread = append(sib.Thread, ReplyMessage{Author: "pilot", Body: fmt.Sprintf("reply %d", i)})
	}
	in.Siblings = []SiblingThread{sib}
	in.PRBody = "<!-- line one\nline two -->\nKeeps the gate."
	prompt, err = buildReplyPrompt(in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, `"body": "reply 4"`) || !strings.Contains(prompt, `"body": "reply 5"`) || !strings.Contains(prompt, `"body": "root"`) {
		t.Fatalf("a sibling thread keeps its root and its latest %d replies", replyPromptSiblingReplies)
	}
	if strings.Contains(prompt, "line two") || !strings.Contains(prompt, `"pr_body": "Keeps the gate."`) {
		t.Fatalf("multi-line template comments are stripped from the PR body")
	}
	if strings.Contains(prompt, strings.Repeat("r", replyPromptSiblingRootChars+1)) {
		t.Fatalf("sibling root bodies are truncated")
	}
}
