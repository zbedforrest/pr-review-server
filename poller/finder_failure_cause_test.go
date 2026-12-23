package poller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const keyLimitError = "agent: CLI reported error in stream: unexpected status 403 Forbidden: Key limit exceeded (monthly limit). Manage it using https://provider.example/keys/abc123 $50.02 of $50.00 used; resets 2030-02-01T00:00:00.000Z. Limit: Per-API key limit., url: http://127.0.0.1:38043/responses"

func TestFinderFailureCauseNamesTheKeyLimitWithoutTheLink(t *testing.T) {
	got := finderFailureCause("failed", keyLimitError)
	assert.Equal(t, "the provider API key reached its monthly spend limit ($50.02 of $50.00 used, resets 2030-02-01)", got.label)
	assert.Equal(t, "raise the key's limit with the provider, or wait for the reset on 2030-02-01", got.fix)

	assert.Equal(t, "the provider is rate limiting requests", finderFailureCause("failed", "unexpected status 429 Too Many Requests").label)
	assert.Equal(t, "the provider account is out of credits", finderFailureCause("failed", "402 Payment Required: Insufficient credits").label)

	unknown := finderFailureCause("failed", "boom at https://provider.example/keys/abc123 today\nsecond line")
	assert.Equal(t, "boom at  today", unknown.label)
	assert.Empty(t, unknown.fix)

	timedOut := finderFailureCause("failed", "wall-clock budget exceeded, url: http://127.0.0.1:42900/responses after 429ms")
	assert.Equal(t, "finders ran out of time", timedOut.label)
	assert.Equal(t, "finder output could not be parsed", finderFailureCause("parse_fallback", "").label)
	assert.Equal(t, "the finder failed without an error message", finderFailureCause("failed", "").label)
	assert.Equal(t, "turns", finderFailureCause("failed", "agent: exceeded max-turns (120)").kind)
	assert.Equal(t, "key_limit", finderFailureCause("failed", "API Error: spend limit exceeded").kind)
	assert.Equal(t, "key_limit", finderFailureCause("failed", "API Error: 400 You have reached your specified API usage limits").kind)
	assert.Equal(t, "minute", humanWindow(time.Minute))
}

func TestFinderAlertCountsOneCauseAcrossChangingAmounts(t *testing.T) {
	p := testPoller()
	rec := recordAlerts(t, p)
	var runs []EnsembleRun
	for i := 0; i < 5; i++ {
		runs = append(runs, EnsembleRun{Status: "failed", Error: strings.Replace(keyLimitError, "$50.02", fmt.Sprintf("$50.0%d", i), 1)})
	}
	for i := 0; i < 6; i++ {
		runs = append(runs, EnsembleRun{Status: "parse_fallback"})
	}
	runs = append(runs, EnsembleRun{Status: "failed", Error: keyLimitError}, EnsembleRun{Status: "failed", Error: keyLimitError})
	p.recordEnsembleFinderOutcomes(runs, "")
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	assert.Contains(t, rec.posts()[0], "monthly spend limit ($50.02 of $50.00 used, resets 2030-02-01) (7 of 13 failures)")
}

func TestFinderAlertSaysWhyFindersFailedAndWhatToDo(t *testing.T) {
	p := testPoller()
	rec := recordAlerts(t, p)
	limited := EnsembleRun{Status: "failed", Error: keyLimitError}
	slow := EnsembleRun{Status: "failed", Error: "wall-clock budget exceeded"}
	runs := []EnsembleRun{{Status: "valid"}, slow}
	for i := 0; i < 10; i++ {
		runs = append(runs, limited)
	}
	p.recordEnsembleFinderOutcomes(runs, "deepseek/test")
	require.Eventually(t, func() bool { return len(rec.posts()) == 1 }, 2*time.Second, 10*time.Millisecond)
	post := rec.posts()[0]
	assert.Contains(t, post, "PRism finder success rate is 8%: 1 of 12 finder runs succeeded in the last hour (alert floor 50%)")
	assert.Contains(t, post, "*Cause:* the provider API key reached its monthly spend limit ($50.02 of $50.00 used, resets 2030-02-01) (10 of 11 failures)")
	assert.Contains(t, post, "*Fix:* raise the key's limit with the provider, or wait for the reset on 2030-02-01")
	assert.Contains(t, post, "*Effect:*")
	assert.Contains(t, post, "*Model:* deepseek/test")
	assert.False(t, strings.Contains(post, "provider.example"), post)
}
