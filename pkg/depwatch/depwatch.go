// Package depwatch counts the outcome of every outbound call by dependency,
// alerts when a dependency's failure rate stays above its threshold, and
// keeps hourly rollups so the history outlives a deploy.
package depwatch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	OpenRouterFinder    = "openrouter_finder"
	OpenRouterMerge     = "openrouter_merge"
	OpenRouterVerify    = "openrouter_verify"
	OpenRouterFirstPass = "openrouter_first_pass"
	OpenRouterAgent     = "openrouter_agent"
	Jev                 = "jev"
	ClaudeCLI           = "claude_cli"
	Gemini              = "gemini"
	GitHubREST          = "github_rest"
	GitHubGraphQL       = "github_graphql"
	GitHubPublish       = "github_publish"
	GitClone            = "git_clone"
	GCS                 = "gcs"
	Postgres            = "postgres"
	Slack               = "slack"
	Jira                = "jira"
)

// Dependencies is the fixed set of names Record accepts in a rule.
var Dependencies = []string{
	OpenRouterFinder, OpenRouterMerge, OpenRouterVerify, OpenRouterFirstPass, OpenRouterAgent, Jev, ClaudeCLI, Gemini,
	GitHubREST, GitHubGraphQL, GitHubPublish, GitClone, GCS, Postgres, Slack, Jira,
}

const (
	CodeHTTP429     = "http_429"
	CodeHTTP4xx     = "http_4xx"
	CodeHTTP5xx     = "http_5xx"
	CodeRateLimited = "rate_limited"
	CodeTimeout     = "timeout"
	CodeNetwork     = "network"
	CodeOther       = "other"
)

const (
	history      = 6 * time.Hour
	bucketCount  = int(history / time.Minute)
	maxCodeRunes = 48
	topCodes     = 3
)

// Rule is when a dependency alerts: at least MinCalls calls in Window with a
// failure rate at or above Rate, at most once per Cooldown.
type Rule struct {
	Rate     float64
	Window   time.Duration
	MinCalls int
	Cooldown time.Duration
}

// DefaultRule applies to every dependency without an override.
var DefaultRule = Rule{Rate: 0.25, Window: 30 * time.Minute, MinCalls: 20, Cooldown: time.Hour}

// CodeCount is one failure code and how often it occurred.
type CodeCount struct {
	Code  string `json:"code"`
	Count int    `json:"count"`
}

// Stats is one dependency over a window.
type Stats struct {
	Dependency    string      `json:"dependency"`
	Calls         int         `json:"calls"`
	Failures      int         `json:"failures"`
	FailureRate   float64     `json:"failure_rate"`
	AvgDurationMS int64       `json:"avg_duration_ms,omitempty"`
	TopCodes      []CodeCount `json:"top_codes"`
}

// Rollup is the calls one dependency made in one hour with one code. The
// empty code holds the successful calls.
type Rollup struct {
	Hour       time.Time
	Dependency string
	Code       string
	Calls      int
	Failures   int
}

// Store persists rollups by adding to the row for (hour, dependency, code).
type Store interface {
	AddDependencyCalls(rows []Rollup) error
}

// Sender delivers one alert or recovery message.
type Sender func(text string)

type bucket struct {
	minute   int64
	calls    int
	failures int
	nanos    int64
	codes    map[string]int
}

type ruleState struct {
	fired      bool
	lastAlert  time.Time
	belowSince time.Time
}

type rollupKey struct {
	hour int64
	dep  string
	code string
}

// Watcher holds the rolling counts. A nil Watcher records nothing.
type Watcher struct {
	mu      sync.Mutex
	now     func() time.Time
	send    Sender
	store   Store
	rules   map[string]Rule
	series  map[string]*[bucketCount]bucket
	state   map[string]*ruleState
	pending map[rollupKey]*Rollup
}

// New returns a watcher that alerts through send (nil logs only) and flushes
// rollups to store (nil keeps them in memory only). overrides replace
// DefaultRule per dependency.
func New(send Sender, store Store, overrides map[string]Rule) *Watcher {
	return &Watcher{
		now: time.Now, send: send, store: store, rules: overrides,
		series: map[string]*[bucketCount]bucket{}, state: map[string]*ruleState{}, pending: map[rollupKey]*Rollup{},
	}
}

var defaultWatcher atomic.Pointer[Watcher]

// SetDefault installs the watcher the package-level Record reports to.
func SetDefault(w *Watcher) { defaultWatcher.Store(w) }

// Default returns the installed watcher, or nil.
func Default() *Watcher { return defaultWatcher.Load() }

// Record reports one call to the default watcher.
func Record(dep, op string, ok bool, code string, dur time.Duration) {
	Default().Record(dep, op, ok, code, dur)
}

// Record counts one finished call. op names the operation for the log line of
// a failure and is not stored.
func (w *Watcher) Record(dep, op string, ok bool, code string, dur time.Duration) {
	if w == nil || dep == "" {
		return
	}
	if ok {
		code = ""
	} else if code = cleanCode(code); code == "" {
		code = CodeOther
	}
	now := w.now()
	minute := now.Unix() / 60
	w.mu.Lock()
	ring := w.series[dep]
	if ring == nil {
		ring = &[bucketCount]bucket{}
		w.series[dep] = ring
	}
	b := &ring[minute%int64(bucketCount)]
	if b.minute != minute {
		*b = bucket{minute: minute}
	}
	b.calls++
	b.nanos += int64(dur)
	key := rollupKey{hour: now.Unix() / 3600, dep: dep, code: code}
	roll := w.pending[key]
	if roll == nil {
		roll = &Rollup{Hour: time.Unix(key.hour*3600, 0).UTC(), Dependency: dep, Code: code}
		w.pending[key] = roll
	}
	roll.Calls++
	if !ok {
		b.failures++
		if b.codes == nil {
			b.codes = map[string]int{}
		}
		b.codes[code]++
		roll.Failures++
	}
	text := w.evaluateLocked(dep, now)
	w.mu.Unlock()
	w.deliver(dep, text)
}

// Snapshot returns every dependency with a call in the window, by name.
func (w *Watcher) Snapshot(window time.Duration) []Stats {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	out := make([]Stats, 0, len(w.series))
	for dep := range w.series {
		if s := w.statsLocked(dep, window, now); s.Calls > 0 {
			out = append(out, s)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dependency < out[j].Dependency })
	return out
}

func (w *Watcher) statsLocked(dep string, window time.Duration, now time.Time) Stats {
	s := Stats{Dependency: dep, TopCodes: []CodeCount{}}
	ring := w.series[dep]
	if ring == nil {
		return s
	}
	window = min(max(window, time.Minute), history)
	minute := now.Unix() / 60
	oldest := minute - int64(window/time.Minute) + 1
	codes := map[string]int{}
	var nanos int64
	for i := range ring {
		b := &ring[i]
		if b.minute < oldest || b.minute > minute || b.calls == 0 {
			continue
		}
		s.Calls += b.calls
		s.Failures += b.failures
		nanos += b.nanos
		for code, n := range b.codes {
			codes[code] += n
		}
	}
	if s.Calls > 0 {
		s.FailureRate = float64(s.Failures) / float64(s.Calls)
		s.AvgDurationMS = nanos / int64(s.Calls) / int64(time.Millisecond)
	}
	s.TopCodes = TopCodes(codes, topCodes)
	return s
}

// TopCodes returns the n most frequent codes, most frequent first.
func TopCodes(codes map[string]int, n int) []CodeCount {
	out := make([]CodeCount, 0, len(codes))
	for code, count := range codes {
		if count > 0 {
			out = append(out, CodeCount{Code: code, Count: count})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Code < out[j].Code
	})
	if len(out) > n {
		out = out[:n]
	}
	return out
}

// Summarise folds rollup rows into one Stats per dependency, by name. The
// rollups carry no durations.
func Summarise(rows []Rollup) []Stats {
	byDep := map[string]*Stats{}
	codes := map[string]map[string]int{}
	for _, r := range rows {
		s := byDep[r.Dependency]
		if s == nil {
			s = &Stats{Dependency: r.Dependency}
			byDep[r.Dependency] = s
			codes[r.Dependency] = map[string]int{}
		}
		s.Calls += r.Calls
		s.Failures += r.Failures
		if r.Code != "" {
			codes[r.Dependency][r.Code] += r.Failures
		}
	}
	out := make([]Stats, 0, len(byDep))
	for dep, s := range byDep {
		if s.Calls == 0 {
			continue
		}
		s.FailureRate = float64(s.Failures) / float64(s.Calls)
		s.TopCodes = TopCodes(codes[dep], topCodes)
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Dependency < out[j].Dependency })
	return out
}

func (w *Watcher) rule(dep string) Rule {
	if r, ok := w.rules[dep]; ok {
		return r
	}
	return DefaultRule
}

// Rule returns the rule dep is held to. The second result is false when
// nothing can alert on dep: the watcher is off or the rule is silenced.
func (w *Watcher) Rule(dep string) (Rule, bool) {
	if w == nil {
		return Rule{}, false
	}
	r := w.rule(dep)
	return r, r.Rate > 0
}

// Alerting names the dependencies that meet their own rule right now.
func (w *Watcher) Alerting() map[string]bool {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	out := map[string]bool{}
	for dep := range w.series {
		rule, on := w.Rule(dep)
		if !on {
			continue
		}
		if s := w.statsLocked(dep, rule.Window, now); s.Calls >= rule.MinCalls && s.FailureRate >= rule.Rate {
			out[dep] = true
		}
	}
	return out
}

// evaluateLocked returns the alert or recovery text the dependency owes now,
// or "" when it owes none.
func (w *Watcher) evaluateLocked(dep string, now time.Time) string {
	rule := w.rule(dep)
	if rule.Rate <= 0 {
		return ""
	}
	st := w.state[dep]
	if st == nil {
		st = &ruleState{}
		w.state[dep] = st
	}
	s := w.statsLocked(dep, rule.Window, now)
	if s.Calls >= rule.MinCalls && s.FailureRate >= rule.Rate {
		st.belowSince = time.Time{}
		if st.fired && now.Sub(st.lastAlert) < rule.Cooldown {
			return ""
		}
		st.fired, st.lastAlert = true, now
		return fmt.Sprintf(":rotating_light: PRism dependency `%s` is failing: %.0f%% of calls failed (%d of %d in the last %s, threshold %.0f%%)\n*By error code:* %s",
			dep, s.FailureRate*100, s.Failures, s.Calls, rule.Window, rule.Rate*100, FormatCodes(s.TopCodes))
	}
	if !st.fired || s.FailureRate >= rule.Rate {
		st.belowSince = time.Time{}
		return ""
	}
	if st.belowSince.IsZero() {
		st.belowSince = now
		return ""
	}
	if now.Sub(st.belowSince) < rule.Window {
		return ""
	}
	*st = ruleState{}
	return fmt.Sprintf(":white_check_mark: PRism dependency `%s` recovered: %.0f%% of calls failed (%d of %d in the last %s, threshold %.0f%%)",
		dep, s.FailureRate*100, s.Failures, s.Calls, rule.Window, rule.Rate*100)
}

// FormatCodes renders codes as "code 12, other 3", or "none".
func FormatCodes(codes []CodeCount) string {
	if len(codes) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(codes))
	for _, c := range codes {
		parts = append(parts, fmt.Sprintf("%s %d", c.Code, c.Count))
	}
	return strings.Join(parts, ", ")
}

func (w *Watcher) deliver(dep, text string) {
	if text == "" {
		return
	}
	// A Slack outage cannot be reported through Slack.
	if w.send == nil || dep == Slack {
		log.Printf("[DEPWATCH] %s", text)
		return
	}
	w.send(text)
}

// Tick evaluates every dependency's rule. Record only evaluates on a call,
// and a dependency that stopped being called still recovers.
func (w *Watcher) Tick() {
	if w == nil {
		return
	}
	type owed struct{ dep, text string }
	var out []owed
	w.mu.Lock()
	now := w.now()
	for dep := range w.series {
		if text := w.evaluateLocked(dep, now); text != "" {
			out = append(out, owed{dep, text})
		}
	}
	w.mu.Unlock()
	for _, o := range out {
		w.deliver(o.dep, o.text)
	}
}

// Flush writes the pending rollups to the store. Rows that fail to write are
// kept for the next flush until they are older than the in-memory history.
func (w *Watcher) Flush() error {
	if w == nil || w.store == nil {
		return nil
	}
	w.mu.Lock()
	rows := make([]Rollup, 0, len(w.pending))
	for _, r := range w.pending {
		rows = append(rows, *r)
	}
	w.pending = map[rollupKey]*Rollup{}
	oldest := w.now().Add(-history)
	w.mu.Unlock()
	if len(rows) == 0 {
		return nil
	}
	err := w.store.AddDependencyCalls(rows)
	if err == nil {
		return nil
	}
	w.mu.Lock()
	for _, r := range rows {
		if r.Hour.Before(oldest) {
			continue
		}
		key := rollupKey{hour: r.Hour.Unix() / 3600, dep: r.Dependency, code: r.Code}
		if cur := w.pending[key]; cur != nil {
			cur.Calls += r.Calls
			cur.Failures += r.Failures
		} else {
			kept := r
			w.pending[key] = &kept
		}
	}
	w.mu.Unlock()
	return err
}

// Run flushes rollups and checks recoveries once a minute until ctx ends,
// then flushes once more.
func (w *Watcher) Run(ctx context.Context) {
	if w == nil {
		return
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			if err := w.Flush(); err != nil {
				log.Printf("[DEPWATCH] final rollup flush failed: %v", err)
			}
			return
		case <-ticker.C:
			w.Tick()
			if err := w.Flush(); err != nil {
				log.Printf("[DEPWATCH] rollup flush failed: %v", err)
			}
		}
	}
}

// ParseRules reads DEPWATCH_RULES: comma-separated dependency=rate/window/min
// entries such as "openrouter_finder=0.15/60m/30". Valid entries are returned
// alongside one error naming every entry that was skipped.
func ParseRules(spec string) (map[string]Rule, error) {
	rules := map[string]Rule{}
	var bad []string
	for _, entry := range strings.Split(spec, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		rule, dep, ok := parseRule(entry)
		if !ok {
			bad = append(bad, entry)
			continue
		}
		rules[dep] = rule
	}
	if len(bad) > 0 {
		return rules, fmt.Errorf("invalid rules skipped: %s", strings.Join(bad, ", "))
	}
	return rules, nil
}

func parseRule(entry string) (Rule, string, bool) {
	dep, value, found := strings.Cut(entry, "=")
	dep = strings.TrimSpace(dep)
	parts := strings.Split(value, "/")
	if !found || len(parts) != 3 || !known(dep) {
		return Rule{}, "", false
	}
	rule := DefaultRule
	var minCalls int
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[0]), "%g", &rule.Rate); err != nil || rule.Rate < 0 || rule.Rate > 1 {
		return Rule{}, "", false
	}
	window, err := time.ParseDuration(strings.TrimSpace(parts[1]))
	if err != nil || window < time.Minute || window > history {
		return Rule{}, "", false
	}
	if _, err := fmt.Sscanf(strings.TrimSpace(parts[2]), "%d", &minCalls); err != nil || minCalls < 1 {
		return Rule{}, "", false
	}
	rule.Window, rule.MinCalls = window, minCalls
	return rule, dep, true
}

func known(dep string) bool {
	for _, d := range Dependencies {
		if d == dep {
			return true
		}
	}
	return false
}

func cleanCode(code string) string {
	code = strings.TrimSpace(code)
	if r := []rune(code); len(r) > maxCodeRunes {
		code = string(r[:maxCodeRunes])
	}
	return code
}

// HTTPCode maps a response status to ok or a failure code. A 404 is an
// answer, not a failure of the dependency.
func HTTPCode(status int) (ok bool, code string) {
	switch {
	case status == 429:
		return false, CodeHTTP429
	case status >= 500:
		return false, CodeHTTP5xx
	case status >= 400 && status != 404:
		return false, CodeHTTP4xx
	}
	return true, ""
}

// ErrCode maps a transport or context error to a failure code. The second
// result is false for a cancellation, which is not a call outcome.
func ErrCode(err error) (code string, counted bool) {
	var netErr net.Error
	switch {
	case err == nil:
		return "", true
	case errors.Is(err, context.Canceled):
		return "", false
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return CodeTimeout, true
	case errors.As(err, &netErr):
		return CodeNetwork, true
	}
	return CodeOther, true
}
