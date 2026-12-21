package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"pr-review-server/pkg/publisher/replytext"
	"pr-review-server/pkg/reviewer/types"
)

// Reply decisions, mirrored by the publisher's constants.
const (
	ReplyDecisionConcede  = "concede"
	ReplyDecisionHold     = "hold"
	ReplyDecisionAnswer   = "answer"
	ReplyDecisionAbstain  = "abstain"
	ReplyDecisionWithdraw = "withdraw"
)

// SiblingThread is another PRism finding on the same PR with the replies
// under it, so the reply model sees what was already raised and answered.
type SiblingThread struct {
	Fingerprint string
	State       string
	Thread      []ReplyMessage
}

// OtherFinding is an open PRism finding on the same PR that has no inline
// thread of its own (the summary carries it).
type OtherFinding struct {
	Fingerprint string
	File        string
	Line        int
	Severity    string
}

// ReplyMessage is one comment in the thread under a PRism inline finding.
type ReplyMessage struct {
	Author string
	Ours   bool
	Body   string
	At     time.Time
}

// ReplyInput is one author reply to answer, with the finding and thread it
// belongs to. HeadSHA is the PR head the reply was written against; PRBody
// and Siblings are the rest of the PR's context the model reads before
// deciding.
type ReplyInput struct {
	Owner         string
	Repo          string
	DefaultBranch string
	PRNumber      int
	HeadSHA       string
	Fingerprint   string
	FindingBody   string
	PRBody        string
	Thread        []ReplyMessage
	Siblings      []SiblingThread
	Other         []OtherFinding
	AuthorReply   string
	Class         string
}

// ReplyResult is the model's decision after validation: a hold whose evidence
// does not resolve in the checkout degrades to abstain, and cites that do not
// resolve are dropped from every decision (listed in Unresolved).
type ReplyResult struct {
	Decision   string
	Reply      string
	React      bool
	Cited      []types.EvidenceRef
	Unresolved []types.EvidenceRef
	// ReportsFix is the model's reading of the author's reply: a change made
	// to address the finding, or not. Nil when the model did not say.
	ReportsFix     *bool
	RequestedModel string
	ServedModel    string
	AssistantTurns int
	DurationMS     int64
}

type replyJSON struct {
	Decision string              `json:"decision"`
	Reply    string              `json:"reply"`
	Cited    []types.EvidenceRef `json:"cited"`
	React    *bool               `json:"react"`
	// ReportsFix is read off the author's words, so it stands whatever
	// becomes of the decision.
	ReportsFix *bool `json:"reports_fix"`
}

// reacts follows the model's explicit choice; when it said nothing, a hold is
// not acknowledged (a thumbs-up on a rebuttal reads as agreement) and every
// other decision is.
func (d replyJSON) reacts() bool {
	if d.React != nil {
		return *d.React
	}
	return d.Decision != ReplyDecisionHold
}

// ErrReplyBudgetExhausted wraps a run that hit MaxTurns or WallClock before
// producing a decision; callers post a fixed notice rather than retrying.
var ErrReplyBudgetExhausted = errors.New("reply budget exhausted")

var replyDecisions = map[string]bool{ReplyDecisionConcede: true, ReplyDecisionHold: true, ReplyDecisionAnswer: true, ReplyDecisionAbstain: true, ReplyDecisionWithdraw: true}

// RunAgentReply checks out the PR head, hands the agent the finding, the
// thread and the author's reply, and returns its validated decision.
func RunAgentReply(ctx context.Context, cfg AgentConfig, spawner Spawner, in ReplyInput) (*ReplyResult, error) {
	if cfg.MaxTurns <= 0 || cfg.WallClock <= 0 {
		return nil, errors.New("reply: MaxTurns and WallClock must be > 0")
	}
	runtime, err := resolveAgentRuntime(cfg)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.CloneRootDir, 0o755); err != nil {
		return nil, fmt.Errorf("reply: create clone root: %w", err)
	}
	if err := os.MkdirAll(cfg.LogsDir, 0o755); err != nil {
		return nil, fmt.Errorf("reply: create logs dir: %w", err)
	}
	slug := fmt.Sprintf("%s__%s__pr%d__reply__%d", in.Owner, in.Repo, in.PRNumber, time.Now().UnixNano())
	cloneDir := filepath.Join(cfg.CloneRootDir, slug)
	logPath := filepath.Join(cfg.LogsDir, slug+".jsonl")
	logPrefix := fmt.Sprintf("[REPLY %s/%s#%d]", in.Owner, in.Repo, in.PRNumber)

	runCtx, cancel := context.WithTimeout(ctx, cfg.WallClock)
	defer cancel()
	started := time.Now()

	var finalizeLog func()
	defer func() {
		if finalizeLog != nil {
			finalizeLog()
		}
	}()
	// A reply answers a person on a live PR, so it reads the live base; the
	// pin is for reviews of historical PRs.
	cleanupClone, err := cloneForAgent(runCtx, cfg.CloneRootDir, cloneDir, in.Owner, in.Repo, in.DefaultBranch, in.PRNumber, in.HeadSHA, cfg.GitHubToken, nil)
	if err != nil {
		return nil, fmt.Errorf("reply: clone: %w", err)
	}
	defer func() {
		if cerr := cleanupClone(); cerr != nil {
			log.Printf("%s WARN: worktree cleanup failed: %v", logPrefix, cerr)
		}
	}()

	prompt, err := buildReplyPrompt(in)
	if err != nil {
		return nil, fmt.Errorf("reply: build prompt: %w", err)
	}
	credentialKey, credentialValue := "ANTHROPIC_API_KEY", cfg.AnthropicAPIKey
	if runtime.backend == AgentBackendOpenRouter {
		credentialKey, credentialValue = "OPENROUTER_API_KEY", cfg.OpenRouterAPIKey
	}
	log.Printf("%s spawning %s (model=%s, effort=%s, class=%s, prompt_chars=%d)", logPrefix, runtime.command, runtime.model, runtime.effort, in.Class, len(prompt))
	childEnv, cleanupEnv, err := agentChildEnvironment(os.Environ(), credentialKey, credentialValue)
	if err != nil {
		return nil, fmt.Errorf("reply: child environment: %w", err)
	}
	defer cleanupEnv()
	args, err := runtime.confinedTo(runtime.argsWithTools(prompt, replyAgentTools), cloneDir)
	if err != nil {
		return nil, fmt.Errorf("reply: %w", err)
	}
	proc, err := spawner.SpawnWithEnv(runCtx, runtime.command, args, cloneDir, childEnv)
	if err != nil {
		return nil, fmt.Errorf("reply: spawn %s: %w", runtime.command, err)
	}
	proc = redactChildOutput(proc, childEnv, cfg.GitHubToken)
	stderrOutput := collectStderr(proc)
	logFile, err := os.Create(logPath)
	if err != nil {
		_ = proc.Kill()
		_ = proc.Wait()
		return nil, fmt.Errorf("reply: create log: %w", err)
	}
	defer func() {
		_ = logFile.Sync()
		_ = logFile.Close()
	}()
	logOutcome := "failed"
	finalizeLog = func() {
		if logOutcome != "completed" && errors.Is(ctx.Err(), context.Canceled) {
			logOutcome = "cancelled"
		}
		finishAgentLog(cfg, logPath, "reply", cfg.invocation(), logOutcome)
	}

	parsed, parseErr := runtime.parseStream(proc, logFile, cfg.MaxTurns)
	waitErr := proc.Wait()
	stderrBuf := stderrOutput()
	redact := func(s string) string { return truncate(redactToken(s, credentialValue), 600) }
	// The budget cases come first: a killed process can also fail the stream
	// read, and only this function's own deadline (not one inherited from the
	// caller) is the wall clock running out.
	switch {
	case parseErr != nil && strings.Contains(parseErr.Error(), "max-turns"):
		return nil, fmt.Errorf("reply: %w: %v", ErrReplyBudgetExhausted, parseErr)
	case ctx.Err() == nil && runCtx.Err() == context.DeadlineExceeded:
		return nil, fmt.Errorf("reply: %w: wall-clock timeout (%s)", ErrReplyBudgetExhausted, cfg.WallClock)
	case parseErr != nil:
		return nil, fmt.Errorf("reply: %w (stderr: %s)", parseErr, redact(stderrBuf))
	case runCtx.Err() == context.DeadlineExceeded:
		return nil, fmt.Errorf("reply: wall-clock timeout (%s)", cfg.WallClock)
	case parsed.streamErr != "":
		return nil, fmt.Errorf("reply: CLI reported error: %s", redact(parsed.streamErr))
	case waitErr != nil:
		return nil, fmt.Errorf("reply: %s exited with error: %w (stderr: %s)", runtime.command, waitErr, redact(stderrBuf))
	case parsed.finalOutput == "":
		return nil, fmt.Errorf("reply: no final result emitted (stream: %s)", redact(parsed.diagnostic()))
	}

	logOutcome = "completed"
	out := &ReplyResult{
		Decision: ReplyDecisionAbstain, React: true, RequestedModel: runtime.model,
		AssistantTurns: parsed.assistantTurns, DurationMS: time.Since(started).Milliseconds(),
	}
	out.ServedModel, _, _, _, _ = agentServingMetadata(runtime, parsed.servedModels)
	decision, ok := parseReplyJSON(parsed.finalOutput)
	if !ok || !replyDecisions[decision.Decision] {
		log.Printf("%s final output is not a reply decision; abstaining (%s)", logPrefix, truncate(parsed.finalOutput, 200))
		return out, nil
	}
	out.ReportsFix = decision.ReportsFix
	resolves := evidenceRefResolves(nil, cloneDir)
	for _, e := range decision.Cited {
		if resolves(e) {
			out.Cited = append(out.Cited, e)
		} else {
			out.Unresolved = append(out.Unresolved, e)
		}
	}
	// A hold, a concession and a withdrawal all assert something about the
	// code (the latter two dismiss the finding for good), so each needs a
	// file:line the reader can open.
	if (decision.Decision == ReplyDecisionHold || decision.Decision == ReplyDecisionConcede || decision.Decision == ReplyDecisionWithdraw) && len(out.Cited) == 0 {
		log.Printf("%s %s without resolving evidence (%d cited); abstaining", logPrefix, decision.Decision, len(decision.Cited))
		out.Cited = nil
		return out, nil
	}
	if decision.Decision != ReplyDecisionAbstain && decision.Reply == "" {
		return out, nil
	}
	if looksLikeSecret(decision.Reply) {
		log.Printf("%s reply text matches a credential pattern; abstaining", logPrefix)
		return out, nil
	}
	// The reaction follows the decision that survived validation: a hold
	// degraded to abstain is not a rebuttal, so it keeps the acknowledgement.
	// A hold is never acknowledged, whatever the model wrote: a thumbs-up on
	// a comment about to be rebutted reads as agreement.
	out.Decision = decision.Decision
	out.React = decision.reacts() && decision.Decision != ReplyDecisionHold
	if out.Decision != ReplyDecisionAbstain {
		out.Reply = decision.Reply
	}
	return out, nil
}

// replyAgentTools omits Bash: the reply prompt carries author-written text
// and the answer is posted automatically, so the agent only reads.
const replyAgentTools = "Read,Grep,Glob"

var secretPatterns = regexp.MustCompile(`(?i)(sk-ant-[a-z0-9_-]{8,}|sk-[a-z0-9]{20,}|gh[pousr]_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16}|xox[baprs]-[A-Za-z0-9-]{10,}|-----BEGIN [A-Z ]*PRIVATE KEY-----|AIza[0-9A-Za-z_-]{30,}|api[_-]?key\s*[:=]\s*\S{12,})`)

// looksLikeSecret rejects reply text that resembles a credential, whatever
// prompted the model to include it.
func looksLikeSecret(s string) bool {
	return secretPatterns.MatchString(s)
}

var replySpaceRe = regexp.MustCompile(`\s+`)

// mentionRe finds @logins the model may have been steered into writing; they
// are posted in backticks so the bot never notifies anyone on an author's say.
var mentionRe = regexp.MustCompile(`(^|[^\w` + "`" + `])(@[A-Za-z0-9](?:[A-Za-z0-9-]{0,38}))`)

// parseReplyJSON finds the decision object in the agent's final text. The
// reply is collapsed to one line: it is posted as a single paragraph.
func parseReplyJSON(raw string) (replyJSON, bool) {
	var d replyJSON
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end <= start {
		return d, false
	}
	if err := json.Unmarshal([]byte(raw[start:end+1]), &d); err != nil {
		if err2 := json.Unmarshal([]byte(escapeControlCharsInStrings(raw[start:end+1])), &d); err2 != nil {
			return d, false
		}
	}
	d.Decision = strings.ToLower(strings.TrimSpace(d.Decision))
	d.Reply = strings.TrimSpace(replySpaceRe.ReplaceAllString(stripMarkers(d.Reply), " "))
	d.Reply = mentionRe.ReplaceAllString(d.Reply, "${1}`${2}`")
	return d, true
}

func buildReplyPrompt(in ReplyInput) (string, error) {
	type message struct {
		Author string `json:"author"`
		Role   string `json:"role"`
		At     string `json:"at"`
		Body   string `json:"body"`
	}
	thread := make([]message, 0, len(in.Thread))
	for _, m := range in.Thread {
		role := "author"
		if m.Ours {
			role = "prism"
		}
		thread = append(thread, message{Author: m.Author, Role: role, At: m.At.UTC().Format(time.RFC3339), Body: stripMarkers(m.Body)})
	}
	type sibling struct {
		FindingID string    `json:"finding_id"`
		State     string    `json:"state,omitempty"`
		Thread    []message `json:"thread"`
	}
	siblings := make([]sibling, 0, len(in.Siblings))
	for _, s := range in.Siblings {
		if len(siblings) == replyPromptMaxSiblings {
			break
		}
		sib := sibling{FindingID: s.Fingerprint, State: s.State}
		thread := s.Thread
		if len(thread) > replyPromptSiblingReplies+1 {
			thread = append([]ReplyMessage{thread[0]}, thread[len(thread)-replyPromptSiblingReplies:]...)
		}
		for i, m := range thread {
			role, limit := "author", replyPromptSiblingReplyChars
			if m.Ours {
				role = "prism"
			}
			if i == 0 {
				limit = replyPromptSiblingRootChars
			}
			sib.Thread = append(sib.Thread, message{Author: m.Author, Role: role, At: m.At.UTC().Format(time.RFC3339), Body: truncate(stripMarkers(m.Body), limit)})
		}
		siblings = append(siblings, sib)
	}
	type otherFinding struct {
		FindingID string `json:"finding_id"`
		File      string `json:"file"`
		Line      int    `json:"line,omitempty"`
		Severity  string `json:"severity,omitempty"`
	}
	other := make([]otherFinding, 0, len(in.Other))
	for _, o := range in.Other {
		if len(other) == replyPromptMaxSiblings {
			break
		}
		other = append(other, otherFinding{FindingID: o.Fingerprint, File: o.File, Line: o.Line, Severity: o.Severity})
	}
	authorReply := stripMarkers(in.AuthorReply)
	prBody := truncate(stripMarkers(in.PRBody), replyPromptPRBodyChars)
	payload, err := json.MarshalIndent(map[string]any{
		"finding_id":            in.Fingerprint,
		"finding":               stripMarkers(in.FindingBody),
		"finding_severity":      replytext.FindingSeverity(in.FindingBody),
		"thread":                thread,
		"author_reply":          authorReply,
		"reply_class":           in.Class,
		"author_asserts_intent": replytext.AssertsIntent(authorReply),
		"author_defers":         replytext.Defers(authorReply),
		"ticket_keys":           replytext.TicketKeys(authorReply),
		"pr_body":               prBody,
		"pr_body_states_intent": replytext.StatesIntent(in.PRBody),
		"other_prism_threads":   siblings,
		"other_open_findings":   other,
		"head_sha":              in.HeadSHA,
	}, "", "  ")
	if err != nil {
		return "", err
	}
	return promptAgentReply + "\n\n" + string(payload), nil
}

// Caps on the PR context in the reply prompt, so a long description or a
// busy review cannot crowd out the thread being answered.
const (
	replyPromptMaxSiblings       = 10
	replyPromptSiblingReplies    = 10 // the latest ones, after the root
	replyPromptSiblingRootChars  = 700
	replyPromptSiblingReplyChars = 300
	replyPromptPRBodyChars       = 4000
)

var htmlCommentRe = regexp.MustCompile(`(?s)<!--.*?-->\s*`)

func stripMarkers(s string) string {
	return strings.TrimSpace(htmlCommentRe.ReplaceAllString(s, ""))
}
