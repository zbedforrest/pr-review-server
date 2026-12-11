// publishreplay replays historical PRism publication rounds through the real
// publisher code (poller.BuildPublishRound and publisher.Publish) against an
// in-memory ledger and a recording fake GitHub, and reports the repost and
// resolution metrics the comment-system program tracks.
//
// Usage:
//
//	publishreplay --dumps <dir> --sidecars <dir> [--limit N] [--pr repo#number] [--csv out.csv] [--out metrics.json] [--offline] [--legacy] [--inline-pr-cap N] [--replay-unchanged-diff] [--render-hygiene=false] [--library-claim-hold=false] [--regression-evidence=false] [--settled-alias=false] [--note-reconcile=false] [--body-check] [--note-sentence-match=false] [--note-problem-clause=false] [--problem-clause-start=false] [--cross-pr-settled=false] [--pairs pairs.md]
//
// Dumps are the GitHub GraphQL exports (one PR per file). Sidecars are the
// review findings JSON per round, fetched from PRISM_BASE_URL/reviews/ with
// PRISM_TOKEN or the gh CLI token when the cache lacks them; compares between
// round heads come from gh api and are cached under <sidecars>/compare/.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"pr-review-server/pkg/publisher"
	"pr-review-server/poller"
)

func main() {
	dumpsDir := flag.String("dumps", "", "directory of PR dumps (*.json)")
	sidecarsDir := flag.String("sidecars", "", "sidecar cache directory")
	flag.StringVar(&summaryDir, "summaries", "", "write each round's summary body here")
	limit := flag.Int("limit", 0, "replay at most this many PRs (0 = all)")
	prFilter := flag.String("pr", "", "replay one PR, as repo#number or owner/repo#number")
	csvPath := flag.String("csv", "", "write the per-PR CSV here")
	outPath := flag.String("out", "", "write the metrics JSON here as well as to stdout")
	offline := flag.Bool("offline", false, "never fetch; missing sidecars or compares count as missing")
	bot := flag.String("bot", "", "bot login that posted the rounds (default: detected from finding markers)")
	workers := flag.Int("workers", 6, "parallel fetches during prefetch")
	inlineCap := flag.Int("inline-cap", publisher.DefaultInlineCap, "publisher inline cap per round")
	inlinePRCap := flag.Int("inline-pr-cap", publisher.DefaultInlinePRCap, "publisher inline cap over the life of a PR (0 = none)")
	replayUnchanged := flag.Bool("replay-unchanged-diff", false, "replay rounds whose push left the PR diff unchanged (AUTO_REVIEW_SKIP_UNCHANGED_DIFF=false, the server default)")
	dailyRoundCap := flag.Int("daily-round-cap", 0, "automatic rounds admitted per PR per UTC day; later distinct-head rounds that day are skipped (auto_review_daily_round_cap, prod default "+strconv.Itoa(poller.DefaultAutoReviewDailyRoundCap)+"; 0 = replay every round). Days follow the review's submitted time, the poller's accepted time, so a round near midnight can land a day apart")
	minSeverity := flag.String("inline-min-severity", publisher.DefaultInlineMinSeverity, "publisher inline minimum severity")
	legacy := flag.Bool("legacy", false, "replay with the pre-ledger-memory publisher (PUBLISH_POLICY_V2=false) for a baseline")
	textOnly := flag.Bool("alias-text-only", false, "count same-defect reposts by raw-text overlap alone, without the subject key")
	sameCommitGuard := flag.Bool("same-commit-guard", true, "refuse a round whose head was already published (PUBLISH_SAME_COMMIT_GUARD)")
	legacyTitles := flag.Bool("legacy-titles", false, "render titles and bullets the pre-2026-10 way (PUBLISH_RENDER_V2=false)")
	showUnverified := flag.Bool("show-unverified", publisher.DefaultPolicy().ShowUnverified, "fold unverified first-pass claims into the summary")
	externalReconcile := flag.Bool("external-reconcile", true, "match findings against every other reviewer's root instead of posting (PUBLISH_EXTERNAL_RECONCILE)")
	fixedByFile := flag.Bool("fixed-by-file", false, "judge an absent finding fixed on any change to its file, not only a hunk near its lines (PUBLISH_FIXED_NEEDS_HUNK=false)")
	legacyStatusNotes := flag.Bool("legacy-status-notes", false, "post a return and a severity change as two notes and reopen on any text match (PUBLISH_STATUS_NOTES_V2=false)")
	legacyClamp := flag.Bool("legacy-clamp", false, "cut bullets and headlines at a word boundary with \"...\" (PUBLISH_RENDER_CLAMP_V2=false)")
	noScopeGuard := flag.Bool("no-scope-guard", false, "let fixed, return and severity transitions through on inherited paths, outside the PR diff and across a merge-base change (PUBLISH_SCOPE_GUARD=false)")
	renderHygiene := flag.Bool("render-hygiene", true, "strip confidence labels and internal ids, skip praise titles, hold reason-less notes, count folded notes on the status line (PUBLISH_RENDER_HYGIENE)")
	libraryClaimHold := flag.Bool("library-claim-hold", true, "hold findings that rest on third-party behaviour the agent did not read (PUBLISH_LIBRARY_CLAIM_HOLD)")
	regressionEvidence := flag.Bool("regression-evidence", true, "hold regression claims the cited hunk contradicts (PUBLISH_REGRESSION_EVIDENCE)")
	settledAlias := flag.Bool("settled-alias", true, "drop a finding that restates a settled row from another file (PUBLISH_SETTLED_ALIAS)")
	noteReconcile := flag.Bool("note-reconcile", true, "match folded notes to other reviewers' resolved threads as settled points (PUBLISH_NOTE_RECONCILE)")
	bodyCheck := flag.Bool("body-check", false, "hold folded notes the pull request body already states (PUBLISH_BODY_CHECK)")
	noteSentenceMatch := flag.Bool("note-sentence-match", true, "score a finding against another reviewer's root by the sentence its note shows too (PUBLISH_NOTE_SENTENCE_MATCH)")
	crossPRSettled := flag.Bool("cross-pr-settled", true, "drop a new finding that raises again a point the author settled on an earlier PR of the repo within thirty days (PUBLISH_CROSS_PR_SETTLED)")
	pairsPath := flag.String("pairs", "", "write every cross-PR settled pair (replayed and observed) here as a markdown table")
	noteProblemClause := flag.Bool("note-problem-clause", true, "cut a bullet to its problem clause rather than its context clause, never ending on a connective, and title a comment that quotes the PR by the sentence after it (PUBLISH_NOTE_PROBLEM_CLAUSE)")
	problemClauseStart := flag.Bool("problem-clause-start", true, "start a cut bullet or title at its problem clause, capitalised and without the marker, never on the marker or a lowercase connective (PUBLISH_PROBLEM_CLAUSE_START)")
	flag.Parse()
	// The renderer reads its kill switches from the environment, as the
	// discount gate does; the flags win over an inherited variable.
	_ = os.Setenv(publisher.RenderHygieneEnv, strconv.FormatBool(*renderHygiene))
	_ = os.Setenv(publisher.NoteProblemClauseEnv, strconv.FormatBool(*noteProblemClause))
	_ = os.Setenv(publisher.ProblemClauseStartEnv, strconv.FormatBool(*problemClauseStart))
	if *dumpsDir == "" || *sidecarsDir == "" {
		fmt.Fprintln(os.Stderr, "usage: publishreplay --dumps <dir> --sidecars <dir> [--limit N] [--pr repo#number] [--csv out.csv]")
		os.Exit(2)
	}
	log.SetFlags(0)

	dumps, err := loadDumps(*dumpsDir)
	if err != nil {
		log.Fatalf("load dumps: %v", err)
	}
	dumps, err = filterDumps(dumps, *prFilter, *limit)
	if err != nil {
		log.Fatal(err)
	}

	var f fetcher
	if !*offline {
		lf, err := newLiveFetcher(os.Getenv("PRISM_BASE_URL"))
		if err != nil {
			log.Fatalf("fetcher: %v (pass --offline to replay the cache only)", err)
		}
		f = lf
	}
	st, err := newStore(*sidecarsDir, f)
	if err != nil {
		log.Fatalf("sidecar store: %v", err)
	}
	opts := Options{Dumps: dumps, Store: st, BotName: *bot, Logf: log.Printf, TextOnlyAlias: *textOnly, ReplayUnchangedDiff: *replayUnchanged,
		Policy: replayPolicy(*inlineCap, *minSeverity, *showUnverified, *legacy)}
	opts.Policy.InlinePRCap = *inlinePRCap
	opts.DailyRoundCap = *dailyRoundCap
	opts.Policy.RepublishSameCommit = !*sameCommitGuard
	opts.Policy.LegacyTitles = *legacyTitles
	opts.Policy.ExternalReconcile = *externalReconcile
	opts.Policy.FixedByFile = *fixedByFile
	opts.Policy.LegacyStatusNotes = *legacyStatusNotes
	opts.Policy.LegacyClamp = *legacyClamp
	opts.Policy.NoScopeGuard = *noScopeGuard
	opts.Policy.LibraryClaimHold = *libraryClaimHold
	opts.Policy.RegressionEvidence = *regressionEvidence
	opts.Policy.SettledAlias = *settledAlias
	opts.Policy.NoteReconcile = *noteReconcile
	opts.Policy.BodyCheck = *bodyCheck
	opts.Policy.NoteSentenceMatch = *noteSentenceMatch
	opts.Policy.CrossPRSettled = *crossPRSettled
	if f != nil {
		if err := prefetch(st, dumps, opts.bots, *workers, log.Printf); err != nil {
			log.Printf("prefetch finished with errors; the replay retries each fetch once more and counts what still fails as missing: %v", err)
		}
	}

	res, err := Run(context.Background(), opts)
	if err != nil {
		log.Fatalf("replay: %v", err)
	}
	if *csvPath != "" {
		fh, err := os.Create(*csvPath)
		if err != nil {
			log.Fatalf("csv: %v", err)
		}
		if err := writeCSV(fh, res.PerPR); err != nil {
			log.Fatalf("csv: %v", err)
		}
		_ = fh.Close()
	}
	if *pairsPath != "" {
		if err := os.WriteFile(*pairsPath, []byte(renderPairs(res.CrossPRPairs)), 0o644); err != nil {
			log.Fatalf("pairs: %v", err)
		}
	}
	out, _ := json.MarshalIndent(res.Metrics, "", "  ")
	if *outPath != "" {
		if err := os.WriteFile(*outPath, append(out, '\n'), 0o644); err != nil {
			log.Fatalf("out: %v", err)
		}
	}
	fmt.Println(string(out))
}

// renderPairs is the markdown table of cross-PR settled pairs.
func renderPairs(pairs []CrossPRPair) string {
	var b strings.Builder
	b.WriteString("| outcome | pr | round | severity | file:line | headline | settled on | settled file | source | subject | score | settled at |\n|---|---|---:|---|---|---|---|---|---|---|---:|---|\n")
	cell := strings.NewReplacer("|", "\\|", "\n", " ").Replace
	for _, p := range pairs {
		fmt.Fprintf(&b, "| %s | %s | %d | %s | %s:%d | %s | #%d | %s | %s | %s | %.2f | %s |\n", p.Outcome, cell(p.PR), p.Round, p.Severity, cell(p.File), p.Line, cell(p.Headline), p.SettledPR, cell(p.SettledFile), p.SettledSource, cell(p.Subject), p.Score, p.SettledAt)
	}
	return b.String()
}

// replayPolicy starts from the shipped defaults so the replay and the tests
// run the publisher the way prod does unless a flag says otherwise.
func replayPolicy(inlineCap int, minSeverity string, showUnverified, legacy bool) publisher.Policy {
	p := publisher.DefaultPolicy()
	p.InlineCap = inlineCap
	p.InlineMinSeverity = minSeverity
	p.ShowUnverified = showUnverified
	p.LegacyLedger = legacy
	return p
}

func filterDumps(dumps []*prDump, prFilter string, limit int) ([]*prDump, error) {
	if prFilter != "" {
		owner, want := "", prFilter
		if i := strings.Index(want, "/"); i >= 0 {
			owner, want = want[:i], want[i+1:]
		}
		var kept []*prDump
		for _, d := range dumps {
			if d.key() == want && (owner == "" || strings.EqualFold(d.Owner, owner)) {
				kept = append(kept, d)
			}
		}
		if len(kept) == 0 {
			return nil, fmt.Errorf("no dump matches --pr %q", prFilter)
		}
		if owner == "" && len(kept) > 1 {
			return nil, fmt.Errorf("--pr %q matches %d dumps; qualify it with the owner", prFilter, len(kept))
		}
		dumps = kept
	}
	if limit > 0 && len(dumps) > limit {
		dumps = dumps[:limit]
	}
	return dumps, nil
}
