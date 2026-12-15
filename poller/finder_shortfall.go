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
	short    bool
	fallback bool
	codes    map[string]int
}

// finderShortfallTracker watches the share of Lite reviews that ended with
// fewer valid finders than the quorum. The per-run success rate can stay
// healthy while one failed finder per review leaves many reviews short.
type finderShortfallTracker struct {
	mu         sync.Mutex
	share      float64
	minReviews int
	window     time.Duration
	cooldown   time.Duration
	now        func() time.Time
	send       func(text string)
	samples    []shortfallSample
	fired      bool
	lastAlert  time.Time
	belowSince time.Time
}

// newFinderShortfallTracker alerts through send when more than share of the
// reviews in window were short. A share of 0 disables it.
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
	if t == nil || t.share <= 0 || quorum <= 0 {
		return
	}
	sample := shortfallSample{short: report.Valid < quorum, fallback: report.StopReason == "fallback", codes: map[string]int{}}
	for _, r := range report.Runs {
		if (r.Status == "failed" || r.Status == "parse_fallback") && r.ErrorCode != "" {
			sample.codes[r.ErrorCode]++
		}
	}
	t.mu.Lock()
	now := t.now()
	sample.at = now
	t.samples = append(t.samples, sample)
	text := t.evaluateLocked(now, model)
	t.mu.Unlock()
	if text != "" && t.send != nil {
		t.send(text)
	}
}

func (t *finderShortfallTracker) evaluateLocked(now time.Time, model string) string {
	cutoff := now.Add(-t.window)
	keep := 0
	for keep < len(t.samples) && !t.samples[keep].at.After(cutoff) {
		keep++
	}
	t.samples = append([]shortfallSample(nil), t.samples[keep:]...)
	total, short, fallback := len(t.samples), 0, 0
	codes := map[string]int{}
	for _, s := range t.samples {
		if s.short {
			short++
		}
		if s.fallback {
			fallback++
		}
		for code, n := range s.codes {
			codes[code] += n
		}
	}
	shortShare := float64(short) / float64(total)
	counts := fmt.Sprintf("%.0f%% ended with fewer valid finders than the quorum (%d of %d in the last %s, threshold %.0f%%)",
		shortShare*100, short, total, t.window, t.share*100)
	if total >= t.minReviews && shortShare > t.share {
		t.belowSince = time.Time{}
		if t.fired && now.Sub(t.lastAlert) < t.cooldown {
			return ""
		}
		t.fired, t.lastAlert = true, now
		text := fmt.Sprintf(":rotating_light: PRism Lite reviews are running short of finders: %s, %.0f%% used the fallback agent (%d)\n*Failed finders by error code:* %s",
			counts, float64(fallback)/float64(total)*100, fallback, depwatch.FormatCodes(depwatch.TopCodes(codes, len(codes))))
		if model != "" {
			text += "\n*Finder model:* " + model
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
