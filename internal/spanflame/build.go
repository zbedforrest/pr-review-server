package spanflame

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"pr-review-server/pkg/reviewer/payload"
)

var ErrNoSpans = errors.New("sidecar has no spans")

const laneEps = 1e-9

type GroupInput struct {
	Label string
	Paths []string
}

type loadedSidecar struct {
	Path string
	Doc  SidecarFile
}

type valTotals struct {
	Found  float64
	Posted float64
	Lost   float64
}

type loadedGroup struct {
	Label    string
	Sidecars []loadedSidecar
}

type sidecarRef struct {
	groupIdx   int
	sidecarIdx int
}

type aggExitCode struct {
	seen  bool
	mixed bool
	value int
}

func (a *aggExitCode) observe(code *int) {
	if code == nil {
		return
	}
	if !a.seen {
		a.seen = true
		a.value = *code
		return
	}
	if a.value != *code {
		a.mixed = true
	}
}

func (a *aggExitCode) merge(other aggExitCode) {
	if !other.seen {
		return
	}
	if other.mixed {
		a.seen = true
		a.mixed = true
		return
	}
	a.observe(&other.value)
}

func (a aggExitCode) ptr() *int {
	if !a.seen || a.mixed {
		return nil
	}
	v := a.value
	return &v
}

func BuildReport(groups []GroupInput, values []ValueEntry, title string) (Report, error) {
	return BuildReportWithWarnings(groups, values, title, os.Stderr)
}

func BuildReportFromSidecar(body []byte, name, title string) (Report, error) {
	var doc SidecarFile
	if err := json.Unmarshal(body, &doc); err != nil {
		return Report{}, fmt.Errorf("parse sidecar: %w", err)
	}
	if len(doc.Spans) == 0 {
		return Report{}, ErrNoSpans
	}
	label := singleSidecarLabel(doc, name)
	gr := buildGroupReport(label, []loadedSidecar{{Path: name, Doc: doc}}, nil, false)
	if title == "" {
		title = fmt.Sprintf("Span Flamegraph: %s", label)
	}
	return Report{
		Title:  title,
		Groups: []GroupReport{gr},
	}, nil
}

func singleSidecarLabel(doc SidecarFile, name string) string {
	if doc.Owner != "" && doc.Repo != "" && doc.PRNumber > 0 {
		shortSHA := doc.CommitSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		if shortSHA != "" {
			return fmt.Sprintf("%s/%s#%d (%s)", doc.Owner, doc.Repo, doc.PRNumber, shortSHA)
		}
		return fmt.Sprintf("%s/%s#%d", doc.Owner, doc.Repo, doc.PRNumber)
	}
	if name != "" {
		if stem, ok := singlePathStem([]string{name}); ok {
			return stem
		}
	}
	return "review"
}

func BuildReportWithWarnings(groups []GroupInput, values []ValueEntry, title string, warn io.Writer) (Report, error) {
	if len(groups) == 0 {
		return Report{}, fmt.Errorf("at least one input file or directory is required")
	}
	labels := resolveGroupLabels(groups)
	loaded := make([]loadedGroup, 0, len(groups))
	for i, g := range groups {
		sidecars, err := loadGroupSidecars(g.Paths, warn)
		if err != nil {
			return Report{}, fmt.Errorf("group %q: %w", labels[i], err)
		}
		if len(sidecars) == 0 {
			return Report{}, fmt.Errorf("group %q: no sidecar JSON files with spans found", labels[i])
		}
		loaded = append(loaded, loadedGroup{Label: labels[i], Sidecars: sidecars})
	}

	hasValues := len(values) > 0
	matchedValues := matchReportValues(loaded, values, warn)

	rep := Report{
		Title:     title,
		HasValues: hasValues,
		Groups:    make([]GroupReport, 0, len(loaded)),
	}
	for i, lg := range loaded {
		var groupVals []map[string]valTotals
		if i < len(matchedValues) {
			groupVals = matchedValues[i]
		}
		gr := buildGroupReport(lg.Label, lg.Sidecars, groupVals, hasValues)
		rep.Groups = append(rep.Groups, gr)
	}
	if rep.Title == "" {
		if len(rep.Groups) == 2 {
			rep.Title = fmt.Sprintf("Span Flamegraph: %s vs %s", rep.Groups[0].Label, rep.Groups[1].Label)
		} else {
			rep.Title = fmt.Sprintf("Span Flamegraph: %s", rep.Groups[0].Label)
		}
	}
	if len(rep.Groups) == 2 {
		rep.Diff = computeDiff(rep.Groups[0], rep.Groups[1], hasValues)
	}
	return rep, nil
}

func LoadValuesFile(path string) ([]ValueEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read values file: %w", err)
	}
	var entries []ValueEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("parse values file: %w", err)
	}
	return entries, nil
}

func defaultGroupLabel(paths []string, idx int) string {
	if base, ok := singlePathStem(paths); ok {
		return base
	}
	if idx == 0 {
		return "reviews"
	}
	return fmt.Sprintf("group-%d", idx+1)
}

func singlePathStem(paths []string) (string, bool) {
	if len(paths) != 1 {
		return "", false
	}
	base := filepath.Base(filepath.Clean(paths[0]))
	base = strings.TrimSuffix(base, filepath.Ext(base))
	if base == "" || base == "." || base == string(filepath.Separator) {
		return "", false
	}
	return base, true
}

func defaultGroupLabelWithParent(paths []string, base string) string {
	if stem, ok := singlePathStem(paths); !ok || stem != base {
		return base
	}
	clean := filepath.Clean(paths[0])
	parent := filepath.Base(filepath.Dir(clean))
	if parent == "" || parent == "." || parent == ".." || parent == string(filepath.Separator) {
		return base
	}
	return parent + "/" + base
}

func resolveGroupLabels(groups []GroupInput) []string {
	labels := make([]string, len(groups))
	isDefault := make([]bool, len(groups))
	for i, g := range groups {
		lbl := strings.TrimSpace(g.Label)
		if lbl == "" {
			isDefault[i] = true
			lbl = defaultGroupLabel(g.Paths, i)
		}
		labels[i] = lbl
	}

	counts := make(map[string]int, len(labels))
	for _, l := range labels {
		counts[l]++
	}
	for i, l := range labels {
		if counts[l] > 1 && isDefault[i] {
			labels[i] = defaultGroupLabelWithParent(groups[i].Paths, l)
		}
	}

	taken := make(map[string]bool, len(labels))
	for _, l := range labels {
		taken[l] = true
	}
	seen := make(map[string]bool, len(labels))
	for i, l := range labels {
		if !seen[l] {
			seen[l] = true
			continue
		}
		for n := 2; ; n++ {
			cand := fmt.Sprintf("%s-%d", l, n)
			if !taken[cand] && !seen[cand] {
				labels[i] = cand
				taken[cand] = true
				seen[cand] = true
				break
			}
		}
	}
	return labels
}

func loadGroupSidecars(paths []string, warn io.Writer) ([]loadedSidecar, error) {
	seen := make(map[string]bool)
	var out []loadedSidecar

	for _, p := range paths {
		clean := filepath.Clean(p)
		info, err := os.Stat(clean)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", p, err)
		}
		if info.IsDir() {
			var dirFiles []string
			err := filepath.WalkDir(clean, func(fp string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if d.IsDir() {
					return nil
				}
				if strings.EqualFold(filepath.Ext(fp), ".json") {
					dirFiles = append(dirFiles, fp)
				}
				return nil
			})
			if err != nil {
				return nil, fmt.Errorf("walk %s: %w", p, err)
			}
			sort.Strings(dirFiles)
			for _, fp := range dirFiles {
				cf := filepath.Clean(fp)
				if seen[cf] {
					continue
				}
				seen[cf] = true
				doc, skipReason, err := readSidecarFile(cf, true)
				if err != nil {
					return nil, err
				}
				if skipReason != "" {
					if warn != nil {
						fmt.Fprintf(warn, "spanflame: warning: skipping %s: %s\n", cf, skipReason)
					}
					continue
				}
				out = append(out, loadedSidecar{Path: cf, Doc: doc})
			}
		} else {
			if seen[clean] {
				continue
			}
			seen[clean] = true
			doc, skipReason, err := readSidecarFile(clean, false)
			if err != nil {
				return nil, err
			}
			if skipReason != "" {
				if warn != nil {
					fmt.Fprintf(warn, "spanflame: warning: skipping %s: %s\n", clean, skipReason)
				}
				continue
			}
			out = append(out, loadedSidecar{Path: clean, Doc: doc})
		}
	}
	return dedupeGroupSidecars(out, warn), nil
}

func dedupeGroupSidecars(sidecars []loadedSidecar, warn io.Writer) []loadedSidecar {
	if len(sidecars) <= 1 {
		return sidecars
	}
	sort.Slice(sidecars, func(i, j int) bool {
		return sidecars[i].Path < sidecars[j].Path
	})
	firstByRun := make(map[string]string, len(sidecars))
	out := make([]loadedSidecar, 0, len(sidecars))
	for _, sc := range sidecars {
		runKey, runLabel := sidecarRunIdentity(sc.Doc)
		if runKey != "" {
			if firstPath, dup := firstByRun[runKey]; dup {
				if warn != nil {
					fmt.Fprintf(warn, "spanflame: warning: skipping duplicate %s (same run %s as %s)\n", sc.Path, runLabel, firstPath)
				}
				continue
			}
			firstByRun[runKey] = sc.Path
		}
		out = append(out, sc)
	}
	return out
}

func sidecarRunIdentity(doc SidecarFile) (string, string) {
	if doc.ReviewRun != nil {
		if id := strings.TrimSpace(doc.ReviewRun.RunID); id != "" {
			return "run_id:" + id, id
		}
	}
	if len(doc.Spans) == 0 {
		return "", ""
	}
	byID := make(map[string]bool, len(doc.Spans))
	var minStart time.Time
	for _, sp := range doc.Spans {
		if sp.ID != "" {
			byID[sp.ID] = true
		}
		if !sp.Start.IsZero() && (minStart.IsZero() || sp.Start.Before(minStart)) {
			minStart = sp.Start
		}
	}
	var roots []payload.Span
	for _, sp := range doc.Spans {
		if sp.ParentID == "" || !byID[sp.ParentID] {
			roots = append(roots, sp)
		}
	}
	if len(roots) == 0 {
		roots = doc.Spans
	}
	sort.SliceStable(roots, func(i, j int) bool {
		return spanBefore(roots[i], roots[j])
	})
	root := roots[0]
	for _, sp := range roots {
		if sp.Stage == "review_run" || sp.ID == "run" {
			root = sp
			break
		}
	}
	rootID := strings.TrimSpace(root.ID)
	start := root.Start
	if start.IsZero() {
		start = minStart
	}
	if start.IsZero() && doc.ReviewRun != nil {
		start = doc.ReviewRun.StartedAt
	}
	if rootID == "" || start.IsZero() {
		return "", ""
	}
	ts := start.UTC().Format(time.RFC3339Nano)
	label := rootID + "@" + ts
	return "root:" + label, label
}

func readSidecarFile(path string, skipDecodeErr bool) (SidecarFile, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return SidecarFile{}, "", fmt.Errorf("read %s: %w", path, err)
	}
	var doc SidecarFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		if skipDecodeErr {
			return SidecarFile{}, fmt.Sprintf("decode json: %v", err), nil
		}
		return SidecarFile{}, "", fmt.Errorf("parse %s: %w", path, err)
	}
	if len(doc.Spans) == 0 {
		return SidecarFile{}, "no spans", nil
	}
	return doc, "", nil
}

func sidecarMatchKeys(sc loadedSidecar) map[string]struct{} {
	keys := make(map[string]struct{}, 12)
	addExact := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		keys[k] = struct{}{}
		keys[filepath.ToSlash(filepath.Clean(k))] = struct{}{}
	}
	addPathKeys(keys, sc.Path)
	if sc.Doc.ReviewRun != nil {
		addExact(sc.Doc.ReviewRun.RunID)
		addPathKeys(keys, sc.Doc.ReviewRun.JSONPath)
	}
	return keys
}

func addPathKeys(keys map[string]struct{}, raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		keys[k] = struct{}{}
	}
	addWithStem := func(k string) {
		add(k)
		ext := filepath.Ext(k)
		if ext != "" && filepath.Base(k) != ext {
			add(strings.TrimSuffix(k, ext))
		}
	}

	add(raw)
	slash := filepath.ToSlash(filepath.Clean(raw))
	addWithStem(slash)

	trimmed := strings.TrimLeft(slash, "/")
	parts := strings.Split(trimmed, "/")
	for i := range parts {
		if parts[i] == "" || parts[i] == "." || parts[i] == ".." {
			continue
		}
		addWithStem(strings.Join(parts[i:], "/"))
	}
}

func lookupSidecarMatches(idx map[string][]sidecarRef, rawKey, normKey string) []sidecarRef {
	if len(idx) == 0 {
		return nil
	}
	if rawKey == normKey {
		return idx[rawKey]
	}
	a := idx[rawKey]
	b := idx[normKey]
	if len(a) == 0 {
		return b
	}
	if len(b) == 0 {
		return a
	}
	out := make([]sidecarRef, 0, len(a)+len(b))
	seen := make(map[sidecarRef]bool, len(a)+len(b))
	for _, ref := range a {
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	for _, ref := range b {
		if !seen[ref] {
			seen[ref] = true
			out = append(out, ref)
		}
	}
	return out
}

func matchReportValues(groups []loadedGroup, entries []ValueEntry, warn io.Writer) [][]map[string]valTotals {
	if len(entries) == 0 {
		return nil
	}
	allMatches := make(map[string][]sidecarRef)
	groupMatches := make(map[string]map[string][]sidecarRef, len(groups))
	matched := make([][]map[string]valTotals, len(groups))

	for gi, g := range groups {
		matched[gi] = make([]map[string]valTotals, len(g.Sidecars))
		gIdx := make(map[string][]sidecarRef)
		groupMatches[g.Label] = gIdx
		for si, sc := range g.Sidecars {
			ref := sidecarRef{groupIdx: gi, sidecarIdx: si}
			for k := range sidecarMatchKeys(sc) {
				allMatches[k] = append(allMatches[k], ref)
				gIdx[k] = append(gIdx[k], ref)
			}
		}
	}

	for _, e := range entries {
		rawKey := strings.TrimSpace(e.Sidecar)
		if rawKey == "" {
			continue
		}
		normKey := filepath.ToSlash(filepath.Clean(rawKey))
		group := strings.TrimSpace(e.Group)

		var matches []sidecarRef
		if group != "" {
			matches = lookupSidecarMatches(groupMatches[group], rawKey, normKey)
		} else {
			matches = lookupSidecarMatches(allMatches, rawKey, normKey)
		}
		if len(matches) == 0 {
			if warn != nil {
				fmt.Fprintf(warn, "spanflame: warning: values entry for sidecar %q span %q matches no loaded sidecar\n", rawKey, e.SpanID)
			}
			continue
		}
		if len(matches) > 1 {
			if warn != nil {
				if group != "" {
					fmt.Fprintf(warn, "spanflame: warning: skipping ambiguous values entry for group %q sidecar %q span %q (matches %d sidecars)\n", group, rawKey, e.SpanID, len(matches))
				} else {
					fmt.Fprintf(warn, "spanflame: warning: skipping ambiguous values entry for sidecar %q span %q (matches %d sidecars; scope by group or path suffix)\n", rawKey, e.SpanID, len(matches))
				}
			}
			continue
		}
		ref := matches[0]
		if !sidecarHasSpan(groups[ref.groupIdx].Sidecars[ref.sidecarIdx], e.SpanID) {
			if warn != nil {
				fmt.Fprintf(warn, "spanflame: warning: values entry for sidecar %q names unknown span %q\n", rawKey, e.SpanID)
			}
			continue
		}
		m := matched[ref.groupIdx][ref.sidecarIdx]
		if m == nil {
			m = make(map[string]valTotals)
			matched[ref.groupIdx][ref.sidecarIdx] = m
		}
		cur := m[e.SpanID]
		cur.Found += sanitizeNonNeg(e.Found)
		cur.Posted += sanitizeNonNeg(e.Posted)
		cur.Lost += sanitizeNonNeg(e.Lost)
		m[e.SpanID] = cur
	}
	return matched
}

func buildGroupReport(label string, sidecars []loadedSidecar, sidecarVals []map[string]valTotals, hasValues bool) GroupReport {
	reviews := make([]ReviewView, 0, len(sidecars))
	var sumSec, sumDol, sumIn, sumOut, sumReas float64
	var sumFound, sumPosted, sumLost float64

	for i, sc := range sidecars {
		var sv map[string]valTotals
		if i < len(sidecarVals) {
			sv = sidecarVals[i]
		}
		tree := buildReviewTree(sc.Doc.Spans, sv, hasValues)
		rv := ReviewView{
			ID:        fmt.Sprintf("review-%d", i+1),
			Name:      reviewDisplayName(sc),
			Owner:     sc.Doc.Owner,
			Repo:      sc.Doc.Repo,
			PRNumber:  sc.Doc.PRNumber,
			CommitSHA: sc.Doc.CommitSHA,
			Tree:      tree,
		}
		if sc.Doc.ReviewRun != nil {
			rv.RunID = sc.Doc.ReviewRun.RunID
			rv.Profile = sc.Doc.ReviewRun.ProfileLabel
			if rv.Profile == "" {
				rv.Profile = sc.Doc.ReviewRun.Profile
			}
		}
		rv.Headline = makeHeadline(1, tree.TotalSeconds, tree.TotalDollars, tree.TotalInputTokens, tree.TotalOutputTokens, tree.TotalReasoningTokens, tree.TotalFound, tree.TotalPosted, tree.TotalLost, hasValues)
		reviews = append(reviews, rv)

		sumSec += tree.TotalSeconds
		sumDol += tree.TotalDollars
		sumIn += tree.TotalInputTokens
		sumOut += tree.TotalOutputTokens
		sumReas += tree.TotalReasoningTokens
		sumFound += tree.TotalFound
		sumPosted += tree.TotalPosted
		sumLost += tree.TotalLost
	}

	agg := BuildAggregateTree(reviews, hasValues)
	hl := makeHeadline(len(reviews), sumSec, sumDol, sumIn, sumOut, sumReas, sumFound, sumPosted, sumLost, hasValues)

	return GroupReport{
		Label:        label,
		SidecarCount: len(reviews),
		Headline:     hl,
		Aggregate:    agg,
		Reviews:      reviews,
	}
}

func reviewDisplayName(sc loadedSidecar) string {
	var base string
	if sc.Path != "" {
		base = filepath.Base(sc.Path)
	}
	if sc.Doc.Owner != "" && sc.Doc.Repo != "" && sc.Doc.PRNumber > 0 {
		shortSHA := sc.Doc.CommitSHA
		if len(shortSHA) > 7 {
			shortSHA = shortSHA[:7]
		}
		prefix := fmt.Sprintf("%s/%s#%d", sc.Doc.Owner, sc.Doc.Repo, sc.Doc.PRNumber)
		if shortSHA != "" {
			prefix = fmt.Sprintf("%s (%s)", prefix, shortSHA)
		}
		if base != "" {
			return fmt.Sprintf("%s - %s", prefix, base)
		}
		return prefix
	}
	if base == "" {
		return "review"
	}
	return base
}

func makeHeadline(n int, sumSec, sumDol, sumIn, sumOut, sumReas, sumFound, sumPosted, sumLost float64, hasValues bool) Headline {
	div := float64(max(1, n))
	hl := Headline{
		Reviews:             n,
		MeanSeconds:         round6(sumSec / div),
		MeanDollars:         round6(sumDol / div),
		MeanInputTokens:     round6(sumIn / div),
		MeanOutputTokens:    round6(sumOut / div),
		MeanReasoningTokens: round6(sumReas / div),
		TotalSeconds:        round6(sumSec),
		TotalDollars:        round6(sumDol),
	}
	if hasValues {
		hl.MeanFound = round6(sumFound / div)
		hl.MeanPosted = round6(sumPosted / div)
		hl.MeanLost = round6(sumLost / div)
		hl.TotalFound = round6(sumFound)
		hl.TotalPosted = round6(sumPosted)
		hl.TotalLost = round6(sumLost)
		if sumPosted > 0 {
			hl.DollarsPerPosted = ptrFloat(round6(sumDol / sumPosted))
			hl.SecondsPerPosted = ptrFloat(round6(sumSec / sumPosted))
		}
	}
	return hl
}

func BuildReviewTree(rawSpans []payload.Span) *TreeView {
	return buildReviewTree(rawSpans, nil, false)
}

func buildReviewTree(rawSpans []payload.Span, spanVals map[string]valTotals, hasValues bool) *TreeView {
	spans := make([]payload.Span, 0, len(rawSpans)+1)
	byID := make(map[string]int, len(rawSpans)+1)
	for _, sp := range rawSpans {
		if sp.ID == "" {
			sp.ID = fmt.Sprintf("span-%d", len(spans)+1)
		}
		if _, dup := byID[sp.ID]; dup {
			sp.ID = fmt.Sprintf("%s#%d", sp.ID, len(spans)+1)
		}
		byID[sp.ID] = len(spans)
		spans = append(spans, sp)
	}

	var roots []int
	for i, sp := range spans {
		if sp.ParentID == "" {
			roots = append(roots, i)
			continue
		}
		if _, ok := byID[sp.ParentID]; !ok {
			roots = append(roots, i)
		}
	}

	var minStart, maxEnd time.Time
	for _, sp := range spans {
		if !sp.Start.IsZero() {
			if minStart.IsZero() || sp.Start.Before(minStart) {
				minStart = sp.Start
			}
			if maxEnd.IsZero() || sp.Start.After(maxEnd) {
				maxEnd = sp.Start
			}
		}
		if !sp.End.IsZero() && (maxEnd.IsZero() || sp.End.After(maxEnd)) {
			maxEnd = sp.End
		}
	}

	var rootIdx int
	if len(roots) == 1 && (spans[roots[0]].Stage == "review_run" || spans[roots[0]].ID == "run") {
		rootIdx = roots[0]
		spans[rootIdx].ParentID = ""
		if spans[rootIdx].Stage == "" {
			spans[rootIdx].Stage = "review_run"
		}
		if spans[rootIdx].Start.IsZero() || (!minStart.IsZero() && minStart.Before(spans[rootIdx].Start)) {
			spans[rootIdx].Start = minStart
		}
		if spans[rootIdx].End.IsZero() || (!maxEnd.IsZero() && maxEnd.After(spans[rootIdx].End)) {
			spans[rootIdx].End = maxEnd
		}
	} else {
		rootID := "run"
		for _, exists := byID[rootID]; exists; _, exists = byID[rootID] {
			rootID += "_root"
		}
		rootIdx = len(spans)
		byID[rootID] = rootIdx
		spans = append(spans, payload.Span{
			ID:     rootID,
			Stage:  "review_run",
			Start:  minStart,
			End:    maxEnd,
			Status: "completed",
		})
		for _, ri := range roots {
			spans[ri].ParentID = rootID
		}
	}

	origin := minStart

	childrenOf := make(map[string][]int, len(spans))
	for i, sp := range spans {
		if i == rootIdx {
			continue
		}
		pid := sp.ParentID
		if _, ok := byID[pid]; !ok || pid == sp.ID {
			pid = spans[rootIdx].ID
			spans[i].ParentID = pid
		}
		childrenOf[pid] = append(childrenOf[pid], i)
	}

	stageInvSets := make(map[string]map[int]bool)
	for _, ci := range childrenOf[spans[rootIdx].ID] {
		st := spans[ci].Stage
		if st == "" {
			continue
		}
		inv := max(1, spans[ci].Invocation)
		if stageInvSets[st] == nil {
			stageInvSets[st] = make(map[int]bool)
		}
		stageInvSets[st][inv] = true
	}
	stageInvCounts := make(map[string]int, len(stageInvSets))
	for st, set := range stageInvSets {
		stageInvCounts[st] = len(set)
	}

	nodes := make([]Node, 0, len(spans))
	visited := make(map[string]bool, len(spans))

	var walk func(idx int, parentKey string, depth int, parentStartSec float64, siblingCounts map[string]int)
	walk = func(idx int, parentKey string, depth int, parentStartSec float64, siblingCounts map[string]int) {
		sp := spans[idx]
		if visited[sp.ID] {
			return
		}
		visited[sp.ID] = true

		startSec := parentStartSec
		if !sp.Start.IsZero() && !origin.IsZero() {
			startSec = max(0.0, sp.Start.Sub(origin).Seconds())
		}
		endSec := startSec
		if !sp.End.IsZero() && !origin.IsZero() {
			endSec = max(startSec, sp.End.Sub(origin).Seconds())
		}
		durSec := max(0.0, endSec-startSec)

		key, label := assignKeyAndLabel(sp, parentKey, depth, siblingCounts, stageInvCounts)
		model := sp.ResponseModel
		if model == "" {
			model = sp.RequestModel
		}
		val := spanVals[sp.ID]

		node := Node{
			ID:                  sp.ID,
			ParentID:            sp.ParentID,
			Key:                 key,
			Label:               label,
			Stage:               sp.Stage,
			Kind:                sp.Kind,
			Invocation:          sp.Invocation,
			Attempt:             sp.Attempt,
			Status:              sp.Status,
			Model:               model,
			ToolName:            sp.ToolName,
			Command:             sp.Command,
			OutputBytes:         sp.OutputBytes,
			ExitCode:            sp.ExitCode,
			Depth:               depth,
			StartSec:            round6(startSec),
			EndSec:              round6(endSec),
			DurationSec:         round6(durSec),
			SelfDollars:         round6(sanitizeNonNeg(sp.CostUSD)),
			SelfInputTokens:     float64(max(int64(0), sp.InputTokens)),
			SelfCacheReadTokens: float64(max(int64(0), sp.CacheReadInputTokens)),
			SelfOutputTokens:    float64(max(int64(0), sp.OutputTokens)),
			SelfReasoningTokens: float64(max(int64(0), sp.ReasoningOutputTokens)),
			SelfToolCalls:       float64(max(0, sp.ToolCalls)),
			SelfFound:           round6(val.Found),
			SelfPosted:          round6(val.Posted),
			SelfLost:            round6(val.Lost),
			Count:               1,
			GroupSize:           1,
		}
		nodes = append(nodes, node)

		kids := append([]int(nil), childrenOf[sp.ID]...)
		sort.SliceStable(kids, func(a, b int) bool {
			return spanBefore(spans[kids[a]], spans[kids[b]])
		})
		childCounts := make(map[string]int)
		for _, ci := range kids {
			walk(ci, key, depth+1, startSec, childCounts)
		}
	}

	walk(rootIdx, "", 0, 0, make(map[string]int))
	return finalizeTree(nodes, hasValues)
}

func assignKeyAndLabel(sp payload.Span, parentKey string, depth int, siblingCounts map[string]int, stageInvCounts map[string]int) (string, string) {
	if depth == 0 {
		stage := sp.Stage
		if stage == "" {
			stage = "review_run"
		}
		return "review_run", stage
	}
	if depth == 1 && sp.Kind == "" {
		stage := sp.Stage
		if stage == "" {
			stage = sp.ID
		}
		inv := sp.Invocation
		if inv <= 0 {
			inv = 1
		}
		key := fmt.Sprintf("%s#i%d", stage, inv)
		label := stage
		if inv > 1 || stageInvCounts[stage] > 1 {
			label = fmt.Sprintf("%s #%d", stage, inv)
		}
		if sp.Attempt > 1 {
			label = fmt.Sprintf("%s (a%d)", label, sp.Attempt)
		}
		return key, label
	}

	switch sp.Kind {
	case "turn", "subagent_turn":
		siblingCounts[sp.Kind]++
		n := siblingCounts[sp.Kind]
		key := fmt.Sprintf("%s/%s-%d", parentKey, sp.Kind, n)
		label := fmt.Sprintf("turn %d", n)
		if sp.Kind == "subagent_turn" {
			label = fmt.Sprintf("subagent turn %d", n)
		}
		return key, label
	case "tool", "subagent_tool":
		name := sp.ToolName
		if name == "" {
			name = sp.Kind
		}
		ck := sp.Kind + ":" + name
		siblingCounts[ck]++
		n := siblingCounts[ck]
		key := fmt.Sprintf("%s/%s", parentKey, ck)
		if n > 1 {
			key = fmt.Sprintf("%s#%d", key, n)
		}
		return key, name
	default:
		name := sp.Stage
		if sp.Kind != "" {
			name = sp.Kind
		}
		if name == "" {
			name = sp.ID
		}
		siblingCounts[name]++
		n := siblingCounts[name]
		key := fmt.Sprintf("%s/%s", parentKey, name)
		if n > 1 {
			key = fmt.Sprintf("%s#%d", key, n)
		}
		return key, name
	}
}

func BuildAggregateTree(reviews []ReviewView, hasValues bool) *TreeView {
	type aggBucket struct {
		key             string
		parentKey       string
		depth           int
		stage           string
		kind            string
		invocation      int
		toolName        string
		model           string
		command         string
		status          string
		exitCode        aggExitCode
		count           int
		sumStartSec     float64
		sumDurSec       float64
		sumSelfDollars  float64
		sumSelfIn       float64
		sumSelfCached   float64
		sumSelfOut      float64
		sumSelfReas     float64
		sumSelfTools    float64
		sumSelfFound    float64
		sumSelfPosted   float64
		sumSelfLost     float64
		sumOutputBytes  int
		firstOrderIndex int
	}

	buckets := make(map[string]*aggBucket)
	order := 0
	groupSize := len(reviews)

	for _, rv := range reviews {
		if rv.Tree == nil {
			continue
		}
		idToKey := make(map[string]string, len(rv.Tree.Nodes))
		for _, n := range rv.Tree.Nodes {
			idToKey[n.ID] = n.Key
		}

		type perReviewNode struct {
			node      Node
			parentKey string
			minStart  float64
			sumDur    float64
			exitCode  aggExitCode
		}
		local := make(map[string]*perReviewNode, len(rv.Tree.Nodes))
		localOrder := make([]string, 0, len(rv.Tree.Nodes))
		for _, n := range rv.Tree.Nodes {
			pKey := idToKey[n.ParentID]
			if existing, ok := local[n.Key]; ok {
				if n.StartSec < existing.minStart {
					existing.minStart = n.StartSec
				}
				existing.sumDur += n.DurationSec
				existing.node.SelfDollars += n.SelfDollars
				existing.node.SelfInputTokens += n.SelfInputTokens
				existing.node.SelfCacheReadTokens += n.SelfCacheReadTokens
				existing.node.SelfOutputTokens += n.SelfOutputTokens
				existing.node.SelfReasoningTokens += n.SelfReasoningTokens
				existing.node.SelfToolCalls += n.SelfToolCalls
				existing.node.SelfFound += n.SelfFound
				existing.node.SelfPosted += n.SelfPosted
				existing.node.SelfLost += n.SelfLost
				existing.node.OutputBytes += n.OutputBytes
				existing.node.Model = mergeAggregateText(existing.node.Model, n.Model)
				existing.node.Command = mergeAggregateText(existing.node.Command, n.Command)
				existing.node.Status = mergeAggregateStatus(existing.node.Status, n.Status)
				existing.exitCode.observe(n.ExitCode)
				continue
			}
			cp := n
			var ec aggExitCode
			ec.observe(n.ExitCode)
			local[n.Key] = &perReviewNode{
				node:      cp,
				parentKey: pKey,
				minStart:  n.StartSec,
				sumDur:    n.DurationSec,
				exitCode:  ec,
			}
			localOrder = append(localOrder, n.Key)
		}

		for _, key := range localOrder {
			ln := local[key]
			b, ok := buckets[key]
			if !ok {
				order++
				b = &aggBucket{
					key:             key,
					parentKey:       ln.parentKey,
					depth:           ln.node.Depth,
					stage:           ln.node.Stage,
					kind:            ln.node.Kind,
					invocation:      ln.node.Invocation,
					toolName:        ln.node.ToolName,
					firstOrderIndex: order,
				}
				buckets[key] = b
			}
			b.count++
			b.sumStartSec += ln.minStart
			b.sumDurSec += ln.sumDur
			b.sumSelfDollars += ln.node.SelfDollars
			b.sumSelfIn += ln.node.SelfInputTokens
			b.sumSelfCached += ln.node.SelfCacheReadTokens
			b.sumSelfOut += ln.node.SelfOutputTokens
			b.sumSelfReas += ln.node.SelfReasoningTokens
			b.sumSelfTools += ln.node.SelfToolCalls
			b.sumSelfFound += ln.node.SelfFound
			b.sumSelfPosted += ln.node.SelfPosted
			b.sumSelfLost += ln.node.SelfLost
			b.sumOutputBytes += ln.node.OutputBytes
			b.model = mergeAggregateText(b.model, ln.node.Model)
			b.command = mergeAggregateText(b.command, ln.node.Command)
			b.status = mergeAggregateStatus(b.status, ln.node.Status)
			b.exitCode.merge(ln.exitCode)
		}
	}

	stageInvCounts := make(map[string]int)
	for _, b := range buckets {
		if b.depth == 1 && b.stage != "" {
			stageInvCounts[b.stage]++
		}
	}

	div := float64(max(1, groupSize))
	nodes := make([]Node, 0, len(buckets))
	for _, b := range buckets {
		startSec := round6(b.sumStartSec / float64(max(1, b.count)))
		durSec := round6(b.sumDurSec / div)
		endSec := round6(startSec + durSec)

		label := aggregateLabel(b.stage, b.kind, b.invocation, b.toolName, b.key, b.depth, stageInvCounts)
		nodes = append(nodes, Node{
			ID:                  b.key,
			ParentID:            b.parentKey,
			Key:                 b.key,
			Label:               label,
			Stage:               b.stage,
			Kind:                b.kind,
			Invocation:          b.invocation,
			Status:              b.status,
			Model:               b.model,
			ToolName:            b.toolName,
			Command:             b.command,
			OutputBytes:         int(math.Round(float64(b.sumOutputBytes) / div)),
			ExitCode:            b.exitCode.ptr(),
			Depth:               b.depth,
			StartSec:            startSec,
			EndSec:              endSec,
			DurationSec:         durSec,
			SelfDollars:         round6(b.sumSelfDollars / div),
			SelfInputTokens:     round6(b.sumSelfIn / div),
			SelfCacheReadTokens: round6(b.sumSelfCached / div),
			SelfOutputTokens:    round6(b.sumSelfOut / div),
			SelfReasoningTokens: round6(b.sumSelfReas / div),
			SelfToolCalls:       round6(b.sumSelfTools / div),
			SelfFound:           round6(b.sumSelfFound / div),
			SelfPosted:          round6(b.sumSelfPosted / div),
			SelfLost:            round6(b.sumSelfLost / div),
			Count:               b.count,
			GroupSize:           groupSize,
		})
	}

	return finalizeTree(nodes, hasValues)
}

func mergeAggregateStatus(cur, next string) string {
	return mergeAggregateText(cur, next)
}

func mergeAggregateText(cur, next string) string {
	if next == "" {
		return cur
	}
	if cur == "" || cur == next {
		return next
	}
	return "mixed"
}

func aggregateLabel(stage, kind string, inv int, toolName, key string, depth int, stageInvCounts map[string]int) string {
	if depth == 0 {
		if stage != "" {
			return stage
		}
		return "review_run"
	}
	if depth == 1 && kind == "" {
		if inv > 1 || stageInvCounts[stage] > 1 {
			return fmt.Sprintf("%s #%d", stage, max(1, inv))
		}
		if stage != "" {
			return stage
		}
	}
	switch kind {
	case "turn":
		if idx := strings.LastIndex(key, "/turn-"); idx >= 0 {
			return "turn " + key[idx+len("/turn-"):]
		}
		return "turn"
	case "subagent_turn":
		if idx := strings.LastIndex(key, "/subagent_turn-"); idx >= 0 {
			return "subagent turn " + key[idx+len("/subagent_turn-"):]
		}
		return "subagent turn"
	case "tool", "subagent_tool":
		if toolName != "" {
			return toolName
		}
		return kind
	}
	if idx := strings.LastIndex(key, "/"); idx >= 0 {
		return key[idx+1:]
	}
	return key
}

type timeInterval struct {
	start float64
	end   float64
}

func finalizeTree(nodes []Node, hasValues bool) *TreeView {
	if len(nodes) == 0 {
		return &TreeView{}
	}

	idxByID := make(map[string]int, len(nodes))
	rootIdx := 0
	for i, n := range nodes {
		idxByID[n.ID] = i
		if n.ParentID == "" {
			rootIdx = i
		}
	}

	children := make(map[int][]int, len(nodes))
	for i, n := range nodes {
		if i == rootIdx {
			continue
		}
		pIdx, ok := idxByID[n.ParentID]
		if !ok || pIdx == i {
			pIdx = rootIdx
			nodes[i].ParentID = nodes[rootIdx].ID
		}
		children[pIdx] = append(children[pIdx], i)
	}

	for pIdx, kids := range children {
		sort.SliceStable(kids, func(a, b int) bool {
			return nodeBefore(nodes[kids[a]], nodes[kids[b]])
		})
		children[pIdx] = kids
	}

	bounds := make([]timeInterval, len(nodes))
	relRow := make([]int, len(nodes))

	var computeSubtree func(u int, depth int)
	computeSubtree = func(u int, depth int) {
		nodes[u].Depth = depth
		n := &nodes[u]
		n.Dollars = n.SelfDollars
		n.InputTokens = n.SelfInputTokens
		n.CacheReadTokens = n.SelfCacheReadTokens
		n.OutputTokens = n.SelfOutputTokens
		n.ReasoningTokens = n.SelfReasoningTokens
		n.ToolCalls = n.SelfToolCalls
		n.Found = n.SelfFound
		n.Posted = n.SelfPosted
		n.Lost = n.SelfLost

		b := timeInterval{start: n.StartSec, end: n.EndSec}
		kids := children[u]
		for _, c := range kids {
			computeSubtree(c, depth+1)
			cn := nodes[c]
			n.Dollars += cn.Dollars
			n.InputTokens += cn.InputTokens
			n.CacheReadTokens += cn.CacheReadTokens
			n.OutputTokens += cn.OutputTokens
			n.ReasoningTokens += cn.ReasoningTokens
			n.ToolCalls += cn.ToolCalls
			n.Found += cn.Found
			n.Posted += cn.Posted
			n.Lost += cn.Lost
			if bounds[c].start < b.start {
				b.start = bounds[c].start
			}
			if bounds[c].end > b.end {
				b.end = bounds[c].end
			}
		}
		n.Dollars = round6(n.Dollars)
		n.InputTokens = round6(n.InputTokens)
		n.CacheReadTokens = round6(n.CacheReadTokens)
		n.OutputTokens = round6(n.OutputTokens)
		n.ReasoningTokens = round6(n.ReasoningTokens)
		n.ToolCalls = round6(n.ToolCalls)
		n.Found = round6(n.Found)
		n.Posted = round6(n.Posted)
		n.Lost = round6(n.Lost)
		bounds[u] = b

		if len(kids) == 0 {
			n.SubtreeRows = 1
			return
		}

		// Logical lane assignment among direct siblings by [StartSec, EndSec].
		var laneEnds []float64
		for _, c := range kids {
			cs, ce := nodes[c].StartSec, nodes[c].EndSec
			assigned := -1
			for l, end := range laneEnds {
				if end <= cs+laneEps {
					assigned = l
					if ce > laneEnds[l] {
						laneEnds[l] = ce
					}
					break
				}
			}
			if assigned < 0 {
				assigned = len(laneEnds)
				laneEnds = append(laneEnds, ce)
			}
			nodes[c].Lane = assigned
		}

		// Visual row packing using each child's full subtree bounds to prevent row collisions.
		var rowOccupied [][]timeInterval
		for _, c := range kids {
			h := max(1, nodes[c].SubtreeRows)
			cb := bounds[c]
			placed := -1
			for r := 0; r <= len(rowOccupied); r++ {
				if rowBlockFree(rowOccupied, r, h, cb.start, cb.end) {
					placed = r
					break
				}
			}
			for len(rowOccupied) < placed+h {
				rowOccupied = append(rowOccupied, nil)
			}
			for k := range h {
				rowOccupied[placed+k] = append(rowOccupied[placed+k], cb)
			}
			relRow[c] = placed
		}
		n.SubtreeRows = 1 + len(rowOccupied)
	}

	computeSubtree(rootIdx, 0)

	ordered := make([]Node, 0, len(nodes))
	maxDepth := 0
	maxRow := 0
	maxEnd := nodes[rootIdx].EndSec

	var emit func(u int, row int)
	emit = func(u int, row int) {
		nodes[u].SecondsRow = row
		if nodes[u].Depth > maxDepth {
			maxDepth = nodes[u].Depth
		}
		if row > maxRow {
			maxRow = row
		}
		if nodes[u].EndSec > maxEnd {
			maxEnd = nodes[u].EndSec
		}
		ordered = append(ordered, nodes[u])
		for _, c := range children[u] {
			emit(c, row+1+relRow[c])
		}
	}
	emit(rootIdx, 0)

	if hasValues {
		rootFound := ordered[0].Found
		for i := range ordered {
			n := &ordered[i]
			n.IsDownstream = isDownstreamStage(n.Stage) || (n.Lost > 0 && n.Found == 0)
			if n.Found > 0 {
				if n.Dollars > 0 {
					n.FoundPerDollar = ptrFloat(round6(n.Found / n.Dollars))
				}
				if n.DurationSec > 0 {
					n.FoundPerSecond = ptrFloat(round6(n.Found / n.DurationSec))
				}
			}
			if n.Lost > 0 {
				denom := rootFound
				if denom <= 0 {
					denom = n.Found + n.Lost
				}
				if denom > 0 {
					n.ShareLost = ptrFloat(round6(min(1.0, n.Lost/denom)))
				}
			}
		}
	}

	root := ordered[0]
	return &TreeView{
		TotalSeconds:         round6(root.DurationSec),
		SpanEndSec:           round6(max(root.DurationSec, maxEnd)),
		TotalDollars:         round6(root.Dollars),
		TotalInputTokens:     round6(root.InputTokens),
		TotalOutputTokens:    round6(root.OutputTokens),
		TotalReasoningTokens: round6(root.ReasoningTokens),
		TotalFound:           round6(root.Found),
		TotalPosted:          round6(root.Posted),
		TotalLost:            round6(root.Lost),
		SecondsRows:          maxRow + 1,
		MaxDepth:             maxDepth,
		Nodes:                ordered,
	}
}

func rowBlockFree(occupied [][]timeInterval, row, height int, start, end float64) bool {
	for k := range height {
		r := row + k
		if r >= len(occupied) {
			continue
		}
		for _, iv := range occupied[r] {
			if IntervalsOverlap(iv.start, iv.end, start, end) {
				return false
			}
		}
	}
	return true
}

func IntervalsOverlap(a1, a2, b1, b2 float64) bool {
	aPos := a2 > a1+laneEps
	bPos := b2 > b1+laneEps
	switch {
	case aPos && bPos:
		return a1 < b2-laneEps && b1 < a2-laneEps
	case !aPos && bPos:
		return b1 < a1-laneEps && a1 < b2-laneEps
	case aPos && !bPos:
		return a1 < b1-laneEps && b1 < a2-laneEps
	default:
		return false
	}
}

func computeDiff(base, compare GroupReport, hasValues bool) *DiffReport {
	type stageAgg struct {
		seconds   float64
		dollars   float64
		input     float64
		output    float64
		reasoning float64
		found     float64
		posted    float64
		lost      float64
	}
	collect := func(tree *TreeView) map[string]stageAgg {
		m := make(map[string]stageAgg)
		if tree == nil {
			return m
		}
		for _, n := range tree.Nodes {
			if n.Depth != 1 {
				continue
			}
			st := n.Stage
			if st == "" {
				st = n.Label
			}
			cur := m[st]
			cur.seconds += n.DurationSec
			cur.dollars += n.Dollars
			cur.input += n.InputTokens
			cur.output += n.OutputTokens
			cur.reasoning += n.ReasoningTokens
			cur.found += n.Found
			cur.posted += n.Posted
			cur.lost += n.Lost
			m[st] = cur
		}
		return m
	}

	baseMap := collect(base.Aggregate)
	compMap := collect(compare.Aggregate)

	stageSet := make(map[string]bool)
	for s := range baseMap {
		stageSet[s] = true
	}
	for s := range compMap {
		stageSet[s] = true
	}
	stageNames := make([]string, 0, len(stageSet))
	for s := range stageSet {
		stageNames = append(stageNames, s)
	}
	sort.Slice(stageNames, func(i, j int) bool {
		oi, oj := stageOrder(stageNames[i]), stageOrder(stageNames[j])
		if oi != oj {
			return oi < oj
		}
		return stageNames[i] < stageNames[j]
	})

	makeStageDiff := func(name string, b, c stageAgg) StageDiff {
		sd := StageDiff{
			Stage:                  name,
			BaseSeconds:            round6(b.seconds),
			CompareSeconds:         round6(c.seconds),
			DeltaSeconds:           round6(c.seconds - b.seconds),
			BaseDollars:            round6(b.dollars),
			CompareDollars:         round6(c.dollars),
			DeltaDollars:           round6(c.dollars - b.dollars),
			BaseInputTokens:        round6(b.input),
			CompareInputTokens:     round6(c.input),
			DeltaInputTokens:       round6(c.input - b.input),
			BaseOutputTokens:       round6(b.output),
			CompareOutputTokens:    round6(c.output),
			DeltaOutputTokens:      round6(c.output - b.output),
			BaseReasoningTokens:    round6(b.reasoning),
			CompareReasoningTokens: round6(c.reasoning),
			DeltaReasoningTokens:   round6(c.reasoning - b.reasoning),
		}
		if b.seconds > 0 {
			sd.PctSeconds = ptrFloat(round6((c.seconds - b.seconds) / b.seconds * 100))
		}
		if b.dollars > 0 {
			sd.PctDollars = ptrFloat(round6((c.dollars - b.dollars) / b.dollars * 100))
		}
		if hasValues {
			sd.BaseFound = round6(b.found)
			sd.CompareFound = round6(c.found)
			sd.DeltaFound = round6(c.found - b.found)
			sd.BasePosted = round6(b.posted)
			sd.ComparePosted = round6(c.posted)
			sd.DeltaPosted = round6(c.posted - b.posted)
			sd.BaseLost = round6(b.lost)
			sd.CompareLost = round6(c.lost)
			sd.DeltaLost = round6(c.lost - b.lost)
		}
		return sd
	}

	stages := make([]StageDiff, 0, len(stageNames))
	for _, name := range stageNames {
		stages = append(stages, makeStageDiff(name, baseMap[name], compMap[name]))
	}

	baseTotal := stageAgg{
		seconds:   base.Aggregate.TotalSeconds,
		dollars:   base.Aggregate.TotalDollars,
		input:     base.Aggregate.TotalInputTokens,
		output:    base.Aggregate.TotalOutputTokens,
		reasoning: base.Aggregate.TotalReasoningTokens,
		found:     base.Aggregate.TotalFound,
		posted:    base.Aggregate.TotalPosted,
		lost:      base.Aggregate.TotalLost,
	}
	compTotal := stageAgg{
		seconds:   compare.Aggregate.TotalSeconds,
		dollars:   compare.Aggregate.TotalDollars,
		input:     compare.Aggregate.TotalInputTokens,
		output:    compare.Aggregate.TotalOutputTokens,
		reasoning: compare.Aggregate.TotalReasoningTokens,
		found:     compare.Aggregate.TotalFound,
		posted:    compare.Aggregate.TotalPosted,
		lost:      compare.Aggregate.TotalLost,
	}

	return &DiffReport{
		BaseLabel:    base.Label,
		CompareLabel: compare.Label,
		Total:        makeStageDiff("total", baseTotal, compTotal),
		Stages:       stages,
	}
}

func spanBefore(a, b payload.Span) bool {
	if !a.Start.Equal(b.Start) {
		if a.Start.IsZero() {
			return false
		}
		if b.Start.IsZero() {
			return true
		}
		return a.Start.Before(b.Start)
	}
	if !a.End.Equal(b.End) {
		if a.End.IsZero() {
			return false
		}
		if b.End.IsZero() {
			return true
		}
		return a.End.Before(b.End)
	}
	oa, ob := stageOrder(a.Stage), stageOrder(b.Stage)
	if oa != ob {
		return oa < ob
	}
	if a.Stage != b.Stage {
		return a.Stage < b.Stage
	}
	if a.Invocation != b.Invocation {
		return a.Invocation < b.Invocation
	}
	if a.Attempt != b.Attempt {
		return a.Attempt < b.Attempt
	}
	return a.ID < b.ID
}

func nodeBefore(a, b Node) bool {
	if math.Abs(a.StartSec-b.StartSec) > laneEps {
		return a.StartSec < b.StartSec
	}
	if math.Abs(a.EndSec-b.EndSec) > laneEps {
		return a.EndSec < b.EndSec
	}
	oa, ob := stageOrder(a.Stage), stageOrder(b.Stage)
	if oa != ob {
		return oa < ob
	}
	if a.Stage != b.Stage {
		return a.Stage < b.Stage
	}
	if a.Invocation != b.Invocation {
		return a.Invocation < b.Invocation
	}
	if a.Attempt != b.Attempt {
		return a.Attempt < b.Attempt
	}
	if a.Key != b.Key {
		return a.Key < b.Key
	}
	return a.ID < b.ID
}

func stageOrder(stage string) int {
	switch stage {
	case "review_run":
		return 0
	case "first_pass":
		return 10
	case "classification", "classification_summary":
		return 20
	case "summary":
		return 30
	case "agent":
		return 40
	case "ensemble_merge":
		return 45
	case "verify":
		return 50
	case "verify_agent":
		return 55
	case "quality_gate":
		return 60
	case "rewrite":
		return 70
	default:
		return 90
	}
}

func isDownstreamStage(stage string) bool {
	switch stage {
	case "ensemble_merge", "verify", "verify_agent", "quality_gate", "rewrite":
		return true
	default:
		return false
	}
}

func sanitizeNonNeg(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func round6(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	r := math.Round(v*1e6) / 1e6
	if r == 0 {
		return 0
	}
	return r
}

func ptrFloat(v float64) *float64 {
	return &v
}

func sidecarHasSpan(sc loadedSidecar, id string) bool {
	for _, sp := range sc.Doc.Spans {
		if sp.ID == id {
			return true
		}
	}
	return false
}
