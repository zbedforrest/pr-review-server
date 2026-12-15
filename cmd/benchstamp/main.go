// benchstamp restamps a finished run's findings sidecar offline with how a
// first publish round would post each finding: would_post, would_post_reason,
// suggestion_post, suggestion_start_line and suggestion_end_line. It runs the
// publisher's own selection and suggestion anchoring under
// publisher.DefaultPolicy() and makes no network call.
//
// Usage:
//
//	benchstamp --sidecar findings.json --diff snapshot.diff --out stamped.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"

	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
)

var stampKeys = []string{"would_post", "would_post_reason", "suggestion_post", "suggestion_start_line", "suggestion_end_line"}

func main() {
	sidecar := flag.String("sidecar", "", "findings sidecar JSON of the run")
	diff := flag.String("diff", "", "unified diff the run reviewed (base...head)")
	out := flag.String("out", "", "where to write the stamped copy")
	flag.Parse()
	if *sidecar == "" || *diff == "" || *out == "" {
		flag.Usage()
		os.Exit(2)
	}
	body, err := os.ReadFile(*sidecar)
	if err != nil {
		log.Fatal(err)
	}
	patch, err := os.ReadFile(*diff)
	if err != nil {
		log.Fatal(err)
	}
	stamped, err := stamp(body, string(patch))
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, stamped, 0o644); err != nil {
		log.Fatal(err)
	}
}

// stamp returns the sidecar with every finding restamped and every other
// field, known to this build or not, left as it was.
func stamp(sidecar []byte, diff string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(sidecar, &doc); err != nil {
		return nil, fmt.Errorf("decode sidecar: %w", err)
	}
	var findings []payload.Finding
	var raw []map[string]json.RawMessage
	if len(doc["findings"]) > 0 {
		if err := json.Unmarshal(doc["findings"], &findings); err != nil {
			return nil, fmt.Errorf("decode findings: %w", err)
		}
		if err := json.Unmarshal(doc["findings"], &raw); err != nil {
			return nil, fmt.Errorf("decode findings: %w", err)
		}
	}
	publisher.StampInlinePreview(findings, diff, publisher.DefaultPolicy())
	for i, f := range findings {
		fields, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		var typed map[string]json.RawMessage
		if err := json.Unmarshal(fields, &typed); err != nil {
			return nil, err
		}
		for _, key := range stampKeys {
			delete(raw[i], key)
			if value, ok := typed[key]; ok {
				raw[i][key] = value
			}
		}
	}
	if raw != nil {
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		doc["findings"] = encoded
	}
	return json.Marshal(doc)
}
