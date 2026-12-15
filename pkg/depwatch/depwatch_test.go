package depwatch

import (
	"errors"
	"strings"
	"testing"
	"time"
)

type clock struct{ at time.Time }

func (c *clock) now() time.Time          { return c.at }
func (c *clock) advance(d time.Duration) { c.at = c.at.Add(d) }

type sent struct{ texts []string }

func (s *sent) send(text string) { s.texts = append(s.texts, text) }

type memStore struct {
	rows map[string]Rollup
	err  error
}

func (m *memStore) AddDependencyCalls(rows []Rollup) error {
	if m.err != nil {
		return m.err
	}
	if m.rows == nil {
		m.rows = map[string]Rollup{}
	}
	for _, r := range rows {
		key := r.Hour.Format(time.RFC3339) + "|" + r.Dependency + "|" + r.Code
		cur := m.rows[key]
		cur.Hour, cur.Dependency, cur.Code = r.Hour, r.Dependency, r.Code
		cur.Calls += r.Calls
		cur.Failures += r.Failures
		m.rows[key] = cur
	}
	return nil
}

func newTestWatcher(rules map[string]Rule, store Store) (*Watcher, *clock, *sent) {
	c := &clock{at: time.Date(2026, 1, 5, 12, 0, 30, 0, time.UTC)}
	out := &sent{}
	w := New(out.send, store, rules)
	w.now = c.now
	return w, c, out
}

func record(w *Watcher, dep string, ok, failed int, code string) {
	for i := 0; i < ok; i++ {
		w.Record(dep, "op", true, "", 10*time.Millisecond)
	}
	for i := 0; i < failed; i++ {
		w.Record(dep, "op", false, code, 30*time.Millisecond)
	}
}

func TestNilWatcherIsANoOp(t *testing.T) {
	var w *Watcher
	w.Record(Jev, "ask", false, CodeTimeout, time.Second)
	w.Tick()
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := w.Snapshot(time.Hour); got != nil {
		t.Fatalf("Snapshot = %v, want nil", got)
	}
	SetDefault(nil)
	Record(Jev, "ask", true, "", 0)
}

func TestSnapshotCountsTheWindowAndExpiresOldBuckets(t *testing.T) {
	w, c, _ := newTestWatcher(nil, nil)
	record(w, GitHubREST, 3, 1, CodeHTTP5xx)
	c.advance(45 * time.Minute)
	record(w, GitHubREST, 4, 2, CodeHTTP429)
	record(w, GCS, 1, 0, "")

	hour := w.Snapshot(time.Hour)
	if len(hour) != 2 || hour[0].Dependency != GCS || hour[1].Dependency != GitHubREST {
		t.Fatalf("hour snapshot = %+v", hour)
	}
	gh := hour[1]
	if gh.Calls != 10 || gh.Failures != 3 || gh.FailureRate != 0.3 {
		t.Fatalf("github over 1h = %+v", gh)
	}
	if len(gh.TopCodes) != 2 || gh.TopCodes[0] != (CodeCount{CodeHTTP429, 2}) || gh.TopCodes[1] != (CodeCount{CodeHTTP5xx, 1}) {
		t.Fatalf("top codes = %+v", gh.TopCodes)
	}
	if gh.AvgDurationMS != 16 {
		t.Fatalf("avg duration = %d ms, want 16", gh.AvgDurationMS)
	}
	if recent := w.Snapshot(30 * time.Minute); recent[1].Calls != 6 || recent[1].Failures != 2 {
		t.Fatalf("github over 30m = %+v", recent[1])
	}

	c.advance(history)
	if got := w.Snapshot(history); len(got) != 0 {
		t.Fatalf("after the history passed, snapshot = %+v", got)
	}
	record(w, GitHubREST, 1, 0, "")
	if got := w.Snapshot(history); len(got) != 1 || got[0].Calls != 1 {
		t.Fatalf("a reused bucket kept old counts: %+v", got)
	}
}

func TestRuleTripsOnceThenWaitsForTheCooldown(t *testing.T) {
	w, c, out := newTestWatcher(nil, nil)
	record(w, OpenRouterFinder, 14, 4, "deadline_exceeded")
	if len(out.texts) != 0 {
		t.Fatalf("alerted below the minimum calls: %v", out.texts)
	}
	record(w, OpenRouterFinder, 0, 2, "agent_failed")
	if len(out.texts) != 1 {
		t.Fatalf("alerts = %d, want 1: %v", len(out.texts), out.texts)
	}
	for _, want := range []string{"`openrouter_finder`", "30%", "6 of 20", "30m0s", "threshold 25%", "deadline_exceeded 4, agent_failed 2"} {
		if !strings.Contains(out.texts[0], want) {
			t.Errorf("alert %q lacks %q", out.texts[0], want)
		}
	}

	c.advance(20 * time.Minute)
	record(w, OpenRouterFinder, 0, 5, "provider_error")
	if len(out.texts) != 1 {
		t.Fatalf("alerted again inside the cooldown: %v", out.texts)
	}
	c.advance(41 * time.Minute)
	record(w, OpenRouterFinder, 10, 10, "provider_error")
	if len(out.texts) != 2 || !strings.Contains(out.texts[1], "provider_error") {
		t.Fatalf("no second alert after the cooldown: %v", out.texts)
	}
}

func TestRuleTripsWhenASuccessReachesTheMinimumCalls(t *testing.T) {
	w, _, out := newTestWatcher(nil, nil)
	record(w, Jev, 0, 19, CodeHTTP5xx)
	if len(out.texts) != 0 {
		t.Fatalf("alerted below the minimum calls: %v", out.texts)
	}
	record(w, Jev, 1, 0, "")
	if len(out.texts) != 1 || !strings.Contains(out.texts[0], "19 of 20") {
		t.Fatalf("texts = %v", out.texts)
	}
}

func TestTickTripsADependencyThatHasNotFired(t *testing.T) {
	w, _, out := newTestWatcher(nil, nil)
	record(w, Jev, 1, 19, CodeHTTP5xx)
	out.texts = nil
	w.state = map[string]*ruleState{}
	w.Tick()
	if len(out.texts) != 1 || !strings.Contains(out.texts[0], "`jev`") {
		t.Fatalf("texts = %v", out.texts)
	}
}

func TestRuleBelowThresholdStaysSilent(t *testing.T) {
	w, _, out := newTestWatcher(nil, nil)
	record(w, GitHubGraphQL, 80, 19, CodeHTTP5xx)
	if len(out.texts) != 0 {
		t.Fatalf("alerted at 19%%: %v", out.texts)
	}
}

func TestRecoveryIsSentOnceAfterAFullHealthyWindow(t *testing.T) {
	w, c, out := newTestWatcher(nil, nil)
	record(w, Jev, 10, 10, CodeHTTP429)
	if len(out.texts) != 1 {
		t.Fatalf("alerts = %v", out.texts)
	}
	c.advance(31 * time.Minute)
	record(w, Jev, 30, 0, "")
	if len(out.texts) != 1 {
		t.Fatalf("recovered before a full healthy window: %v", out.texts)
	}
	c.advance(15 * time.Minute)
	record(w, Jev, 5, 0, "")
	c.advance(16 * time.Minute)
	record(w, Jev, 5, 0, "")
	if len(out.texts) != 2 || !strings.Contains(out.texts[1], "recovered") || !strings.Contains(out.texts[1], "`jev`") {
		t.Fatalf("want one recovery, got %v", out.texts)
	}
	c.advance(time.Hour)
	record(w, Jev, 5, 0, "")
	w.Tick()
	if len(out.texts) != 2 {
		t.Fatalf("recovery repeated: %v", out.texts)
	}
}

func TestRecoveryRestartsWhenTheRateClimbsAgain(t *testing.T) {
	w, c, out := newTestWatcher(nil, nil)
	record(w, GCS, 10, 10, CodeNetwork)
	c.advance(31 * time.Minute)
	record(w, GCS, 30, 0, "")
	c.advance(20 * time.Minute)
	record(w, GCS, 0, 25, CodeNetwork)
	c.advance(20 * time.Minute)
	w.Tick()
	if len(out.texts) != 2 || strings.Contains(out.texts[1], "recovered") {
		t.Fatalf("want a second alert and no recovery, got %v", out.texts)
	}
}

func TestTickRecoversADependencyThatStoppedBeingCalled(t *testing.T) {
	w, c, out := newTestWatcher(nil, nil)
	record(w, Gemini, 0, 20, CodeHTTP5xx)
	c.advance(31 * time.Minute)
	w.Tick()
	c.advance(30 * time.Minute)
	w.Tick()
	if len(out.texts) != 2 || !strings.Contains(out.texts[1], "recovered") {
		t.Fatalf("texts = %v", out.texts)
	}
}

func TestSlackFailuresAreNeverSentThroughTheSender(t *testing.T) {
	w, _, out := newTestWatcher(nil, nil)
	record(w, Slack, 0, 25, CodeHTTP5xx)
	if len(out.texts) != 0 {
		t.Fatalf("slack alerted through the sender: %v", out.texts)
	}
}

func TestOverrideRuleReplacesTheDefault(t *testing.T) {
	rules, err := ParseRules("github_publish=0.10/30m/10")
	if err != nil {
		t.Fatal(err)
	}
	w, _, out := newTestWatcher(rules, nil)
	record(w, GitHubPublish, 9, 1, CodeHTTP4xx)
	record(w, GitHubREST, 9, 1, CodeHTTP4xx)
	if len(out.texts) != 1 || !strings.Contains(out.texts[0], "github_publish") {
		t.Fatalf("texts = %v", out.texts)
	}
}

func TestParseRules(t *testing.T) {
	rules, err := ParseRules(" openrouter_finder=0.15/60m/30 , github_publish=0.10/30m/10,")
	if err != nil {
		t.Fatal(err)
	}
	want := Rule{Rate: 0.15, Window: time.Hour, MinCalls: 30, Cooldown: DefaultRule.Cooldown}
	if rules[OpenRouterFinder] != want {
		t.Fatalf("finder rule = %+v, want %+v", rules[OpenRouterFinder], want)
	}
	if rules[GitHubPublish].Rate != 0.10 || rules[GitHubPublish].MinCalls != 10 || len(rules) != 2 {
		t.Fatalf("rules = %+v", rules)
	}
	if rules, err := ParseRules(""); err != nil || len(rules) != 0 {
		t.Fatalf("empty spec: %v %v", rules, err)
	}

	rules, err = ParseRules("jev=0.2/10m/5,nope=0.1/5m/5,gcs=2/5m/5,slack=0.1/7h/5,jira=0.1/5m,gemini=0.1/5m/0,postgres=x/5m/5")
	if err == nil {
		t.Fatal("invalid entries returned no error")
	}
	if len(rules) != 1 || rules[Jev].Window != 10*time.Minute {
		t.Fatalf("valid entry lost or invalid kept: %+v", rules)
	}
	for _, bad := range []string{"nope=", "gcs=2", "slack=0.1/7h", "jira=0.1/5m", "gemini=", "postgres=x"} {
		if !strings.Contains(err.Error(), bad) {
			t.Errorf("error %q does not name %q", err, bad)
		}
	}
}

func TestFlushWritesHourlyRollupsAndKeepsThemOnFailure(t *testing.T) {
	store := &memStore{}
	w, c, _ := newTestWatcher(nil, store)
	record(w, GitClone, 2, 1, CodeTimeout)
	c.advance(time.Hour)
	record(w, GitClone, 1, 0, "")
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	want := map[string]Rollup{
		first.Format(time.RFC3339) + "|git_clone|":                {Hour: first, Dependency: GitClone, Calls: 2},
		first.Format(time.RFC3339) + "|git_clone|timeout":         {Hour: first, Dependency: GitClone, Code: CodeTimeout, Calls: 1, Failures: 1},
		first.Add(time.Hour).Format(time.RFC3339) + "|git_clone|": {Hour: first.Add(time.Hour), Dependency: GitClone, Calls: 1},
	}
	if len(store.rows) != len(want) {
		t.Fatalf("rows = %+v", store.rows)
	}
	for key, row := range want {
		if store.rows[key] != row {
			t.Errorf("row %s = %+v, want %+v", key, store.rows[key], row)
		}
	}
	if err := w.Flush(); err != nil || len(store.rows) != 3 {
		t.Fatalf("second flush wrote again: %v %+v", err, store.rows)
	}

	store.err = errors.New("database is down")
	record(w, GitClone, 1, 0, "")
	if err := w.Flush(); err == nil {
		t.Fatal("flush error swallowed")
	}
	record(w, GitClone, 1, 0, "")
	store.err = nil
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := store.rows[first.Add(time.Hour).Format(time.RFC3339)+"|git_clone|"].Calls; got != 3 {
		t.Fatalf("calls after a failed flush = %d, want 3", got)
	}
}

func TestHTTPCodeAndErrCode(t *testing.T) {
	for status, want := range map[int]string{200: "", 304: "", 404: "", 422: CodeHTTP4xx, 429: CodeHTTP429, 502: CodeHTTP5xx} {
		if ok, code := HTTPCode(status); code != want || ok != (want == "") {
			t.Errorf("HTTPCode(%d) = %v %q, want %q", status, ok, code, want)
		}
	}
}

func TestSummariseFoldsRollupsPerDependency(t *testing.T) {
	got := Summarise([]Rollup{
		{Dependency: Jev, Calls: 90},
		{Dependency: Jev, Code: CodeHTTP429, Calls: 8, Failures: 8},
		{Dependency: Jev, Code: CodeTimeout, Calls: 2, Failures: 2},
		{Dependency: GCS, Calls: 5},
		{Dependency: Jira},
	})
	if len(got) != 2 || got[0].Dependency != GCS || got[0].FailureRate != 0 || len(got[0].TopCodes) != 0 {
		t.Fatalf("got %+v", got)
	}
	jev := got[1]
	if jev.Calls != 100 || jev.Failures != 10 || jev.FailureRate != 0.1 || jev.TopCodes[0] != (CodeCount{CodeHTTP429, 8}) || jev.TopCodes[1] != (CodeCount{CodeTimeout, 2}) {
		t.Fatalf("jev = %+v", jev)
	}
}

func TestAlertingAndRuleFollowTheEffectiveRules(t *testing.T) {
	strict := Rule{Rate: 0.1, Window: 10 * time.Minute, MinCalls: 2, Cooldown: time.Hour}
	w, c, _ := newTestWatcher(map[string]Rule{Jev: strict, GCS: {}}, nil)
	record(w, Jev, 1, 1, CodeHTTP5xx)
	record(w, GCS, 0, 50, CodeHTTP5xx)
	record(w, Gemini, 10, 9, CodeHTTP5xx)
	if got := w.Alerting(); len(got) != 1 || !got[Jev] {
		t.Fatalf("Alerting = %v, want only jev: gcs is silenced and gemini is under the default minimum", got)
	}
	record(w, Gemini, 0, 1, CodeHTTP5xx)
	c.advance(11 * time.Minute)
	if got := w.Alerting(); len(got) != 1 || !got[Gemini] {
		t.Fatalf("Alerting = %v, want only gemini once the jev window passed", got)
	}
	if r, on := w.Rule(Jev); !on || r != strict {
		t.Fatalf("Rule(jev) = %+v %t", r, on)
	}
	if r, on := w.Rule(Gemini); !on || r != DefaultRule {
		t.Fatalf("Rule(gemini) = %+v %t", r, on)
	}
	if _, on := w.Rule(GCS); on {
		t.Fatal("a silenced dependency can alert")
	}
	var off *Watcher
	if _, on := off.Rule(Jev); on || off.Alerting() != nil {
		t.Fatal("a disabled watcher can alert")
	}
}
