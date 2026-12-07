// decisionbench scores the Jev-backed decision steps on labelled cases, by
// running the same code the server runs. It reads a JSON array of cases and
// writes one JSON report, so a release can be compared with the one before.
//
//	decisionbench -cases cases.json -out report.json
//
// Case tasks: "reply_stand" (finding, reply; label true when the reply keeps
// the behavior and should be settled as a verdict) and "duplicate" (new,
// earlier; label true when the new comment repeats one of the earlier ones).
// A case's "set" names the group its numbers are reported under.
// The reply task calls the reader directly, without the scan's four second
// cap or its length cut.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"pr-review-server/pkg/jev"
	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
)

type comment struct {
	Source string `json:"source"`
	File   string `json:"file"`
	Text   string `json:"text"`
}

type benchCase struct {
	Task    string    `json:"task"`
	Set     string    `json:"set"`
	ID      string    `json:"id"`
	Label   bool      `json:"label"`
	Finding string    `json:"finding"`
	Reply   string    `json:"reply"`
	New     comment   `json:"new"`
	Earlier []comment `json:"earlier"`
}

type caseResult struct {
	Set    string  `json:"set"`
	ID     string  `json:"id"`
	Label  bool    `json:"label"`
	Got    bool    `json:"got"`
	Score  float64 `json:"score,omitempty"`
	Millis int64   `json:"ms"`
	Error  string  `json:"error,omitempty"`
}

type setReport struct {
	Cases          int     `json:"cases"`
	Positives      int     `json:"positives"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	Recall         float64 `json:"recall"`
	Precision      float64 `json:"precision"`
	Errors         int     `json:"errors"`
	MedianMillis   int64   `json:"median_ms"`
}

type report struct {
	Model string               `json:"model"`
	RanAt time.Time            `json:"ran_at"`
	Sets  map[string]setReport `json:"sets"`
	Cases []caseResult         `json:"cases"`
}

func main() {
	casesPath := flag.String("cases", "", "JSON array of labelled cases")
	outPath := flag.String("out", "", "report path (default stdout)")
	model := flag.String("model", jev.DefaultModel, "Jev model")
	par := flag.Int("par", 8, "parallel requests")
	flag.Parse()
	raw, err := os.ReadFile(*casesPath)
	if err != nil {
		log.Fatal(err)
	}
	var cases []benchCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		log.Fatal(err)
	}
	client := jev.New(jev.Config{APIKey: os.Getenv("OPENROUTER_API_KEY"), Model: *model})
	if client == nil {
		log.Fatal("OPENROUTER_API_KEY is not set")
	}
	results := make([]caseResult, len(cases))
	slots := make(chan struct{}, max(*par, 1))
	var wg sync.WaitGroup
	for i, c := range cases {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			results[i] = run(client, c)
		}()
	}
	wg.Wait()
	rep := report{Model: *model, RanAt: time.Now().UTC(), Sets: summarize(results), Cases: results}
	out, _ := json.MarshalIndent(rep, "", " ")
	if *outPath == "" {
		_, _ = os.Stdout.Write(append(out, '\n'))
		return
	}
	if err := os.WriteFile(*outPath, out, 0o644); err != nil {
		log.Fatal(err)
	}
}

func run(client *jev.Client, c benchCase) caseResult {
	res := caseResult{Set: c.Set, ID: c.ID, Label: c.Label}
	if res.Set == "" {
		res.Set = c.Task
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	start := time.Now()
	switch c.Task {
	case "reply_stand":
		got, err := publisher.JevReplyReader{Client: client}.StandsByBehavior(ctx, c.Finding, c.Reply)
		res.Got = got && !publisher.Deferred(c.Reply)
		if err != nil {
			res.Error = err.Error()
		}
	case "duplicate":
		earlier := make([]publisher.EarlierComment, len(c.Earlier))
		for i, e := range c.Earlier {
			earlier[i] = publisher.EarlierComment{Source: e.Source, CommentID: int64(i + 1), File: e.File, Text: e.Text}
		}
		found, failed := publisher.DuplicateShadow(ctx, client, []payload.Finding{{ID: c.ID, File: c.New.File, Comment: c.New.Text}}, earlier)
		if failed > 0 {
			res.Error = "read failed"
		}
		if len(found) > 0 {
			res.Got, res.Score = true, found[0].Score
		}
	default:
		res.Error = "unknown task " + c.Task
	}
	res.Millis = time.Since(start).Milliseconds()
	return res
}

func summarize(results []caseResult) map[string]setReport {
	sets := map[string]setReport{}
	millis := map[string][]int64{}
	for _, r := range results {
		s := sets[r.Set]
		s.Cases++
		if r.Error != "" {
			s.Errors++
		}
		if r.Label {
			s.Positives++
		}
		switch {
		case r.Got && r.Label:
			s.TruePositives++
		case r.Got:
			s.FalsePositives++
		}
		sets[r.Set] = s
		millis[r.Set] = append(millis[r.Set], r.Millis)
	}
	for name, s := range sets {
		if s.Positives > 0 {
			s.Recall = float64(s.TruePositives) / float64(s.Positives)
		}
		if flagged := s.TruePositives + s.FalsePositives; flagged > 0 {
			s.Precision = float64(s.TruePositives) / float64(flagged)
		}
		m := millis[name]
		sort.Slice(m, func(i, j int) bool { return m[i] < m[j] })
		s.MedianMillis = m[len(m)/2]
		sets[name] = s
	}
	return sets
}
