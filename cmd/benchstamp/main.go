// benchstamp restamps a finished run's findings sidecar offline with how a
// first publish round would post each finding: would_post, would_post_reason,
// suggestion_post, suggestion_start_line and suggestion_end_line. It runs the
// publisher's own selection and suggestion anchoring and makes no network
// call.
//
// A sidecar that records its settings under inline_preview is restamped under
// exactly those. An older one is restamped under publisher.DefaultPolicy()
// and the PUBLISH_* switches of this process, and when it already carries
// would_post stamps that this does not reproduce, benchstamp writes nothing
// and exits 1: its server ran with other switches, which the sidecar does not
// name. Set them in the environment, or pass --keep-would-post to keep the
// original would_post stamps and add only the suggestion ones.
//
// Usage:
//
//	benchstamp --sidecar findings.json --diff snapshot.diff --out stamped.json [--keep-would-post]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"

	"pr-review-server/pkg/publisher"
	"pr-review-server/pkg/reviewer/payload"
)

var (
	suggestionKeys = []string{"suggestion_post", "suggestion_start_line", "suggestion_end_line"}
	stampKeys      = append([]string{"would_post", "would_post_reason"}, suggestionKeys...)
)

func main() {
	sidecar := flag.String("sidecar", "", "findings sidecar JSON of the run")
	diff := flag.String("diff", "", "unified diff the run reviewed (base...head)")
	out := flag.String("out", "", "where to write the stamped copy")
	keep := flag.Bool("keep-would-post", false, "keep the sidecar's own would_post stamps and add only the suggestion stamps")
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
	stamped, err := stamp(body, string(patch), *keep)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, stamped, 0o644); err != nil {
		log.Fatal(err)
	}
}

// stamp returns the sidecar with every finding restamped and every other
// field, known to this build or not, left as it was. It sets the process
// switches a sidecar records.
func stamp(sidecar []byte, diff string, keepWouldPost bool) ([]byte, error) {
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
	policy := publisher.DefaultPolicy()
	recorded := len(doc["inline_preview"]) > 0
	if recorded {
		var settings payload.InlinePreviewSettings
		if err := json.Unmarshal(doc["inline_preview"], &settings); err != nil {
			return nil, fmt.Errorf("decode inline_preview: %w", err)
		}
		for name, on := range settings.Switches {
			if err := os.Setenv(name, strconv.FormatBool(on)); err != nil {
				return nil, err
			}
		}
		policy = publisher.PolicyFromPreviewSettings(settings)
	}
	before := append([]payload.Finding(nil), findings...)
	settings := publisher.StampInlinePreview(findings, diff, policy)
	if !recorded && !keepWouldPost {
		var lost []string
		for i, f := range findings {
			if old := before[i]; old.WouldPost != nil && (*old.WouldPost != *f.WouldPost || old.WouldPostReason != f.WouldPostReason) {
				lost = append(lost, f.ID)
			}
		}
		if len(lost) > 0 {
			return nil, fmt.Errorf("cannot reproduce the would_post stamps of %d of %d findings (%s): the sidecar does not record the publish switches its server ran with, so set that server's PUBLISH_* switches in the environment or pass --keep-would-post",
				len(lost), len(findings), strings.Join(lost, ", "))
		}
	}
	keys := stampKeys
	if keepWouldPost {
		keys = suggestionKeys
	}
	for i, f := range findings {
		fields, err := json.Marshal(f)
		if err != nil {
			return nil, err
		}
		var typed map[string]json.RawMessage
		if err := json.Unmarshal(fields, &typed); err != nil {
			return nil, err
		}
		for _, key := range keys {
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
	if !keepWouldPost {
		encoded, err := json.Marshal(settings)
		if err != nil {
			return nil, err
		}
		doc["inline_preview"] = encoded
	}
	return json.Marshal(doc)
}
