package poller

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"pr-review-server/pkg/depwatch"
)

const (
	defaultShortAlertWindow     = 3 * time.Hour
	defaultShortAlertMinReviews = 40
)

type shortfallSample struct {
	at       time.Time
	failure  bool
	cutoff   bool
	fallback bool
	codes    map[string]int
}

// FinderShortfallStats is the Lite reviews of the alert window: how many
// ended under the quorum because a finder failed, how many only because the
// straggler cutoff stopped the wait, and how many used the fallback agent.
type FinderShortfallStats struct {
	WindowMinutes       int            `json:"window_minutes"`
	Reviews             int            `json:"reviews"`
	ShortByFailure      int            `json:"short_by_failure"`
	ShortByFailureShare float64        `json:"short_by_failure_share"`
	ShortByCutoff       int            `json:"short_by_cutoff"`
	ShortByCutoffShare  float64        `json:"short_by_cutoff_share"`
	Fallback            int            `json:"fallback"`
	FallbackShare       float64        `json:"fallback_share"`
	AlertShare          float64        `json:"alert_share"`
	FailedFinders       map[string]int `json:"failed_finders"`
}

// finderShortfallTracker watches the share of Lite reviews that ended with
// fewer valid finders than the quorum after a finder failed. The per-run
// success rate can stay healthy while one failed finder per review leaves
// many reviews short. Reviews the straggler cutoff alone left short are by
// design, so they are reported and never alerted on.
type finderShortfallTracker struct {
	mu         sync.Mutex
	share      float64
	minReviews int
	window     time.Duration
	cooldown   time.Duration
	now        func() time.Time
	send       func(text string)
	samples    []shortfallSample
	model      string
	fired      bool
	lastAlert  time.Time
	belowSince time.Time
}

// newFinderShortfallTracker alerts through send when more than share of the
// reviews in window were short by failure. A share of 0 disables the alert
// and keeps the counts.
func newFinderShortfallTracker(share float64, minReviews int, window, cooldown time.Duration, send func(text string)) *finderShortfallTracker {
	if minReviews <= 0 {
		minReviews = defaultShortAlertMinReviews
	}
	if window <= 0 {
		window = defaultShortAlertWindow
	}
	if cooldown <= 0 {
		cooldown = defaultFinderAlertCooldown
	}
	return &finderShortfallTracker{share: share, minReviews: minReviews, window: window, cooldown: cooldown, now: time.Now, send: send}
}

// observe adds one finished Lite review and sends the alert or the recovery
// message it brings about.
func (t *finderShortfallTracker) observe(report EnsembleReport, quorum int, model string) {
	if t == nil || quorum <= 0 {
		return
	}
	sample := shortfallSample{fallback: report.StopReason == "fallback", codes: map[string]int{}}
	for _, r := range report.Runs {
		if finderFailed(r) {
			sample.codes[r.ErrorCode]++
		}
	}
	if report.Valid < quorum {
		sample.failure = len(sample.codes) > 0
		sample.cutoff = !sample.failure && report.StopReason == "straggler_cutoff"
	}
	t.mu.Lock()
	now := t.now()
	sample.at = now
	t.samples = append(t.samples, sample)
	t.model = model
	text := t.evaluateLocked(now)
	t.mu.Unlock()
	if text != "" && t.send != nil {
		t.send(text)
	}
}

// tick evaluates the window without a new review, so the window is pruned
// and the recovery message goes out when Lite reviews have stopped.
func (t *finderShortfallTracker) tick() {
	if t == nil {
		return
	}
	t.mu.Lock()
	text := t.evaluateLocked(t.now())
	t.mu.Unlock()
	if text != "" && t.send != nil {
		t.send(text)
	}
}

// finderFailed reports whether a run is a real finder failure: not a run the
// ensemble cancelled itself and not a checkout that failed before any model
// was called.
func finderFailed(r EnsembleRun) bool {
	return (r.Status == "failed" || r.Status == "parse_fallback") && r.ErrorClass != ensembleErrorClassCheckout &&
		r.ErrorCode != "" && r.ErrorCode != "context_canceled"
}

// statsLocked drops the samples older than the window and counts the rest.
func (t *finderShortfallTracker) statsLocked(now time.Time) FinderShortfallStats {
	cutoff := now.Add(-t.window)
	keep := 0
	for keep < len(t.samples) && !t.samples[keep].at.After(cutoff) {
		keep++
	}
	t.samples = append([]shortfallSample(nil), t.samples[keep:]...)
	st := FinderShortfallStats{WindowMinutes: int(t.window / time.Minute), Reviews: len(t.samples), AlertShare: t.share, FailedFinders: map[string]int{}}
	for _, s := range t.samples {
		if s.failure {
			st.ShortByFailure++
		}
		if s.cutoff {
			st.ShortByCutoff++
		}
		if s.fallback {
			st.Fallback++
		}
		for code, n := range s.codes {
			st.FailedFinders[code] += n
		}
	}
	if st.Reviews > 0 {
		st.ShortByFailureShare = float64(st.ShortByFailure) / float64(st.Reviews)
		st.ShortByCutoffShare = float64(st.ShortByCutoff) / float64(st.Reviews)
		st.FallbackShare = float64(st.Fallback) / float64(st.Reviews)
	}
	return st
}

// stats is the current window, for the status endpoint.
func (t *finderShortfallTracker) stats() FinderShortfallStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statsLocked(t.now())
}

func (t *finderShortfallTracker) evaluateLocked(now time.Time) string {
	st := t.statsLocked(now)
	if t.share <= 0 {
		return ""
	}
	shortShare := st.ShortByFailureShare
	counts := fmt.Sprintf("%.0f%% ended under the finder quorum after a finder failed (%d of %d in the last %s, threshold %.0f%%)",
		shortShare*100, st.ShortByFailure, st.Reviews, t.window, t.share*100)
	if st.Reviews >= t.minReviews && shortShare > t.share {
		t.belowSince = time.Time{}
		if t.fired && now.Sub(t.lastAlert) < t.cooldown {
			return ""
		}
		t.fired, t.lastAlert = true, now
		text := fmt.Sprintf(":rotating_light: PRism Lite reviews are running short of finders: %s\n*Failed finders by error code:* %s\n*For information:* %.0f%% ended under the quorum by the straggler cutoff alone (%d), %.0f%% used the fallback agent (%d)",
			counts, depwatch.FormatCodes(depwatch.TopCodes(st.FailedFinders, len(st.FailedFinders))),
			st.ShortByCutoffShare*100, st.ShortByCutoff, st.FallbackShare*100, st.Fallback)
		if t.model != "" {
			text += "\n*Finder model:* " + t.model
		}
		return text
	}
	if !t.fired || shortShare > t.share {
		t.belowSince = time.Time{}
		return ""
	}
	if t.belowSince.IsZero() {
		t.belowSince = now
		return ""
	}
	if now.Sub(t.belowSince) < t.window {
		return ""
	}
	t.fired, t.lastAlert, t.belowSince = false, time.Time{}, time.Time{}
	return ":white_check_mark: PRism Lite finder shortfall recovered: " + counts
}

func (p *Poller) shortfallTracker() *finderShortfallTracker {
	p.finderShortfallOnce.Do(func() {
		if p.finderShortfall != nil {
			return
		}
		var share float64
		var minReviews int
		var window, cooldown time.Duration
		if p.cfg != nil {
			share, minReviews = p.cfg.EnsembleShortAlertShare, p.cfg.EnsembleShortAlertMinReviews
			window = time.Duration(p.cfg.EnsembleShortAlertWindowMinutes) * time.Minute
			cooldown = time.Duration(p.cfg.EnsembleFinderAlertCooldownMinutes) * time.Minute
		}
		p.finderShortfall = newFinderShortfallTracker(share, minReviews, window, cooldown, p.postShortfallAlert)
	})
	return p.finderShortfall
}

func (p *Poller) postShortfallAlert(text string) {
	if p.alerts == nil {
		log.Printf("[ALERT] %s", text)
		return
	}
	alertsClient := p.alerts
	key := fmt.Sprintf("finder_shortfall:%d", time.Now().UnixNano())
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if _, err := alertsClient.Post(ctx, key, text); err != nil {
			log.Printf("[ALERT] finder shortfall: %v: %s", err, text)
		}
	}()
}

// FinderShortfall is the shortfall alert's current window, for the status
// endpoint.
func (p *Poller) FinderShortfall() FinderShortfallStats {
	return p.shortfallTracker().stats()
}

// recordEnsembleShortfall feeds one finished Lite review to the shortfall
// alert. A review that was cancelled (superseded or stopped) says nothing
// about the finders and is left out.
func (p *Poller) recordEnsembleShortfall(report EnsembleReport, quorum int, model string, err error) {
	if err != nil && !errors.Is(err, errEnsembleTooFewValid) && !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	if errors.Is(err, errEnsembleTooFewValid) {
		report.StopReason = "fallback"
	}
	p.shortfallTracker().observe(report, quorum, model)
}
