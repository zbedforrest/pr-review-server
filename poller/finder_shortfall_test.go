package poller

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

type shortfallHarness struct {
	t       *finderShortfallTracker
	at      time.Time
	sent    []string
	reviews int
}

func newShortfallHarness(share float64, minReviews int) *shortfallHarness {
	h := &shortfallHarness{at: time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)}
	h.t = newFinderShortfallTracker(share, minReviews, 3*time.Hour, time.Hour, func(text string) { h.sent = append(h.sent, text) })
	h.t.now = func() time.Time { return h.at }
	return h
}

func fullReview() EnsembleReport {
	return EnsembleReport{Valid: 4, StopReason: "quorum", Runs: []EnsembleRun{{Status: "valid"}, {Status: "valid"}, {Status: "valid"}, {Status: "valid"}, {Status: "cancelled"}}}
}

func shortReview(codes ...string) EnsembleReport {
	r := EnsembleReport{Valid: 5 - len(codes), StopReason: "straggler_cutoff"}
	for i := 0; i < 5-len(codes); i++ {
		r.Runs = append(r.Runs, EnsembleRun{Status: "valid"})
	}
	for _, code := range codes {
		status := "failed"
		if code == "parse_fallback" {
			status = "parse_fallback"
		}
		r.Runs = append(r.Runs, EnsembleRun{Status: status, ErrorCode: code})
	}
	return r
}

// cutoffReview ended under the quorum with no failed finder: the straggler
// cutoff stopped the wait and the slow runs were cancelled.
func cutoffReview() EnsembleReport {
	return EnsembleReport{Valid: 3, StopReason: "straggler_cutoff", Runs: []EnsembleRun{
		{Status: "valid"}, {Status: "valid"}, {Status: "valid"},
		{Status: "cancelled", ErrorCode: "context_canceled"}, {Status: "failed", ErrorCode: "context_canceled"},
	}}
}

func (h *shortfallHarness) observe(n int, report EnsembleReport) {
	for i := 0; i < n; i++ {
		h.t.observe(report, 4, "vendor/finder-model")
		h.reviews++
	}
}

func TestFinderShortfallAlertsAboveTheShareWithCodesAndModel(t *testing.T) {
	h := newShortfallHarness(0.06, 40)
	h.observe(28, fullReview())
	h.observe(2, cutoffReview())
	h.observe(4, shortReview("deadline_exceeded", "agent_failed"))
	h.observe(4, shortReview("deadline_exceeded", "deadline_exceeded"))
	fallback := EnsembleReport{Valid: 1, StopReason: "fallback", Runs: []EnsembleRun{
		{Status: "valid"}, {Status: "failed", ErrorCode: "provider_error"}, {Status: "failed", ErrorCode: "provider_error"},
		{Status: "failed", ErrorCode: "provider_error"}, {Status: "failed", ErrorCode: "clone_failed", ErrorClass: ensembleErrorClassCheckout},
	}}
	h.observe(1, fallback)
	if len(h.sent) != 0 {
		t.Fatalf("alerted below the minimum of 40 reviews: %v", h.sent)
	}
	h.observe(1, fullReview())
	if len(h.sent) != 1 {
		t.Fatalf("alerts = %d, want 1 at 9 short of 40: %v", len(h.sent), h.sent)
	}
	for _, want := range []string{
		"22% ended under the finder quorum after a finder failed (9 of 40 in the last 3h0m0s, threshold 6%)",
		"5% ended under the quorum by the straggler cutoff alone (2)",
		"2% used the fallback agent (1)",
		"*Failed finders by error code:* deadline_exceeded 12, agent_failed 4, provider_error 3\n",
		"*Finder model:* vendor/finder-model",
	} {
		if !strings.Contains(h.sent[0], want) {
			t.Errorf("alert lacks %q:\n%s", want, h.sent[0])
		}
	}
}

func TestFinderShortfallNeverAlertsOnStragglerCutoffOrCheckoutShortfalls(t *testing.T) {
	h := newShortfallHarness(0.06, 40)
	h.observe(20, fullReview())
	h.observe(25, cutoffReview())
	checkout := EnsembleReport{Valid: 2, StopReason: "all_finished", Runs: []EnsembleRun{
		{Status: "valid"}, {Status: "valid"},
		{Status: "failed", ErrorCode: "clone_failed", ErrorClass: ensembleErrorClassCheckout},
	}}
	h.observe(5, checkout)
	if len(h.sent) != 0 {
		t.Fatalf("alerted on reviews with no failed finder: %v", h.sent)
	}
	st := h.t.stats()
	if st.Reviews != 50 || st.ShortByFailure != 0 || st.ShortByCutoff != 25 || st.ShortByCutoffShare != 0.5 || len(st.FailedFinders) != 0 {
		t.Fatalf("stats = %+v", st)
	}
	// A failed finder in a review that still reached the quorum is not a shortfall.
	h.observe(10, shortReview("deadline_exceeded"))
	if st := h.t.stats(); st.ShortByFailure != 0 || st.FailedFinders["deadline_exceeded"] != 10 || len(h.sent) != 0 {
		t.Fatalf("stats = %+v sent = %v", st, h.sent)
	}
}

func TestFinderShortfallStaysSilentAtOrBelowTheShare(t *testing.T) {
	h := newShortfallHarness(0.06, 40)
	h.observe(47, fullReview())
	h.observe(3, shortReview("deadline_exceeded", "agent_failed"))
	if len(h.sent) != 0 {
		t.Fatalf("alerted at exactly 6%%: %v", h.sent)
	}
	off := newShortfallHarness(0, 40)
	off.observe(50, shortReview("agent_failed", "agent_failed"))
	if len(off.sent) != 0 || off.t.stats().ShortByFailure != 50 {
		t.Fatalf("a share of 0 must disable the alert and keep the counts: %v %+v", off.sent, off.t.stats())
	}
}

func TestFinderShortfallCooldownThenRecoveryAfterAFullWindow(t *testing.T) {
	h := newShortfallHarness(0.12, 10)
	h.observe(10, shortReview("agent_failed", "agent_failed"))
	if len(h.sent) != 1 {
		t.Fatalf("alerts = %v", h.sent)
	}
	h.at = h.at.Add(30 * time.Minute)
	h.observe(5, shortReview("agent_failed", "agent_failed"))
	if len(h.sent) != 1 {
		t.Fatalf("alerted again inside the cooldown: %v", h.sent)
	}
	h.at = h.at.Add(31 * time.Minute)
	h.observe(1, shortReview("agent_failed", "agent_failed"))
	if len(h.sent) != 2 || !strings.Contains(h.sent[1], "running short") {
		t.Fatalf("no repeat after the cooldown: %v", h.sent)
	}

	h.at = h.at.Add(4 * time.Hour)
	h.observe(20, fullReview())
	h.at = h.at.Add(2 * time.Hour)
	h.observe(20, fullReview())
	if len(h.sent) != 2 {
		t.Fatalf("recovered before a full healthy window: %v", h.sent)
	}
	h.at = h.at.Add(61 * time.Minute)
	h.observe(1, fullReview())
	if len(h.sent) != 3 || !strings.Contains(h.sent[2], "recovered") || !strings.Contains(h.sent[2], "0 of 21") {
		t.Fatalf("want one recovery, got %v", h.sent)
	}
	h.at = h.at.Add(time.Hour)
	h.observe(5, fullReview())
	if len(h.sent) != 3 {
		t.Fatalf("recovery repeated: %v", h.sent)
	}
}

func TestRecordEnsembleShortfallSkipsCancelledReviewsAndCountsFallbacks(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	h := newShortfallHarness(0.12, 2)
	p.finderShortfall = h.t
	p.recordEnsembleShortfall(EnsembleReport{Valid: 0}, 4, "m", context.Canceled)
	if len(h.t.samples) != 0 {
		t.Fatal("a cancelled review was counted")
	}
	p.recordEnsembleShortfall(fullReview(), 4, "m", nil)
	p.recordEnsembleShortfall(EnsembleReport{Valid: 1, Runs: []EnsembleRun{{Status: "failed", ErrorCode: "agent_failed"}}}, 4, "m", errEnsembleTooFewValid)
	if len(h.sent) != 1 || !strings.Contains(h.sent[0], "50% used the fallback agent (1)") {
		t.Fatalf("sent = %v", h.sent)
	}
	want := FinderShortfallStats{WindowMinutes: 180, Reviews: 2, ShortByFailure: 1, ShortByFailureShare: 0.5, Fallback: 1, FallbackShare: 0.5,
		AlertShare: 0.12, FailedFinders: map[string]int{"agent_failed": 1}}
	if got := p.FinderShortfall(); !reflect.DeepEqual(got, want) {
		t.Fatalf("FinderShortfall() = %+v, want %+v", got, want)
	}
}

func TestShortfallTrackerReadsItsConfig(t *testing.T) {
	p := newTestPoller(NewMockGitHubClient(), NewMockDatabase())
	p.cfg.EnsembleShortAlertShare = 0.2
	p.cfg.EnsembleShortAlertWindowMinutes = 90
	p.cfg.EnsembleShortAlertMinReviews = 25
	p.cfg.EnsembleFinderAlertCooldownMinutes = 45
	tr := p.shortfallTracker()
	if tr.share != 0.2 || tr.window != 90*time.Minute || tr.minReviews != 25 || tr.cooldown != 45*time.Minute {
		t.Fatalf("tracker = %+v", tr)
	}
	unset := newFinderShortfallTracker(0.12, 0, 0, 0, nil)
	if unset.window != 3*time.Hour || unset.minReviews != 40 || unset.cooldown != time.Hour {
		t.Fatalf("defaults = %+v", unset)
	}
}

func TestFinderShortfallTickRecoversWithoutANewReview(t *testing.T) {
	h := newShortfallHarness(0.12, 10)
	h.observe(10, shortReview("agent_failed", "agent_failed"))
	if len(h.sent) != 1 {
		t.Fatalf("alerts = %v", h.sent)
	}
	h.at = h.at.Add(3*time.Hour + time.Minute)
	h.t.tick()
	if len(h.sent) != 1 || len(h.t.samples) != 0 {
		t.Fatalf("sent = %v with %d samples left", h.sent, len(h.t.samples))
	}
	h.at = h.at.Add(3 * time.Hour)
	h.t.tick()
	if len(h.sent) != 2 || !strings.Contains(h.sent[1], "recovered") {
		t.Fatalf("no recovery from the tick: %v", h.sent)
	}
	var none *finderShortfallTracker
	none.tick()
}

func TestFinderShortfallPrunesTheWindowWithTheAlertDisabled(t *testing.T) {
	h := newShortfallHarness(0, 10)
	h.observe(10, shortReview("agent_failed", "agent_failed"))
	h.at = h.at.Add(4 * time.Hour)
	h.observe(1, fullReview())
	if len(h.t.samples) != 1 || len(h.sent) != 0 {
		t.Fatalf("%d samples kept, sent = %v", len(h.t.samples), h.sent)
	}
	h.at = h.at.Add(4 * time.Hour)
	h.t.tick()
	if len(h.t.samples) != 0 {
		t.Fatalf("the tick kept %d samples", len(h.t.samples))
	}
}
