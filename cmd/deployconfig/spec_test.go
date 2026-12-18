package main

import (
	"os"
	"strings"
	"testing"
)

const tmpl = `apiVersion: serving.knative.dev/v1
kind: Service
metadata:
  name: prism
spec:
  template:
    metadata:
      annotations:
        autoscaling.knative.dev/minScale: '1'
    spec:
      containers:
      - image: ${PRISM_IMAGE}
        env:
        - name: ORG
          value: ${PRISM_ORG}
        - name: PLAIN
          value: 'on'
`

func render(t *testing.T, vals map[string]string, tr Traffic) node {
	t.Helper()
	svc, err := Render([]byte(tmpl), vals, tr)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func TestRenderSubstitutesValuesThatWouldBreakTextTemplating(t *testing.T) {
	svc := render(t, map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": `it's: "x" ${y}`}, Traffic{})
	if got := envMap(svc)["ORG"]; got != `it's: "x" ${y}` {
		t.Fatalf("ORG = %q", got)
	}
	if imageOf(svc) != "img:1" {
		t.Fatalf("image = %q", imageOf(svc))
	}
}

func TestRenderRefusesUnsetOrEmptyPlaceholders(t *testing.T) {
	_, err := Render([]byte(tmpl), map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": ""}, Traffic{})
	if err == nil || !strings.Contains(err.Error(), "PRISM_ORG") {
		t.Fatalf("err = %v", err)
	}
}

func TestRenderCandidateKeepsTrafficOnThePinnedRevision(t *testing.T) {
	svc := render(t, map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": "o"},
		Traffic{Revision: "prism-new", PinRevision: "prism-old", Tag: "cand-abc"})
	traffic := svc["spec"].(node)["traffic"].([]any)
	old, cand := traffic[0].(node), traffic[1].(node)
	if old["revisionName"] != "prism-old" || old["percent"] != 100 || cand["revisionName"] != "prism-new" || cand["percent"] != 0 || cand["tag"] != "cand-abc" {
		t.Fatalf("traffic = %v", traffic)
	}
	if svc["spec"].(node)["template"].(node)["metadata"].(node)["name"] != "prism-new" {
		t.Fatal("revision name not set")
	}
}

func TestRenderRejectsATagWithoutAPin(t *testing.T) {
	if _, err := Render([]byte(tmpl), map[string]string{"PRISM_IMAGE": "i", "PRISM_ORG": "o"}, Traffic{Tag: "cand"}); err == nil {
		t.Fatal("want error")
	}
}

func TestRenderRejectsAPinWithoutACandidateRevision(t *testing.T) {
	if _, err := Render([]byte(tmpl), map[string]string{"PRISM_IMAGE": "i", "PRISM_ORG": "o"}, Traffic{PinRevision: "prism-old"}); err == nil {
		t.Fatal("rendered a zero-percent traffic entry with no revision name")
	}
}

func TestDiffNamesChangesWithoutPrintingValues(t *testing.T) {
	live := render(t, map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": "private-org"}, Traffic{})
	live["metadata"].(node)["annotations"] = node{"run.googleapis.com/urls": "x", "serving.knative.dev/creator": "y"}
	want := render(t, map[string]string{"PRISM_IMAGE": "img:2", "PRISM_ORG": "other-org"}, Traffic{Revision: "prism-x"})
	want["spec"].(node)["template"].(node)["metadata"].(node)["annotations"].(node)["autoscaling.knative.dev/minScale"] = "2"

	got := strings.Join(Diff(want, live), "\n")
	for _, line := range []string{"image: img:1 -> img:2", "env ORG: changed", "spec.template.metadata.annotations.autoscaling.knative.dev/minScale: changed"} {
		if !strings.Contains(got, line) {
			t.Errorf("missing %q in:\n%s", line, got)
		}
	}
	if strings.Contains(got, "private-org") || strings.Contains(got, "other-org") || strings.Contains(got, "urls") {
		t.Errorf("diff leaked a value or a volatile field:\n%s", got)
	}
}

func TestDiffOfIdenticalSpecsIsEmpty(t *testing.T) {
	vals := map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": "o"}
	if d := Diff(render(t, vals, Traffic{Revision: "a"}), render(t, vals, Traffic{})); len(d) != 0 {
		t.Fatalf("diff = %v", d)
	}
}

func TestRerollStartsAFreshRevisionWithAllTraffic(t *testing.T) {
	live := render(t, map[string]string{"PRISM_IMAGE": "img:1", "PRISM_ORG": "o"}, Traffic{Revision: "prism-new", PinRevision: "prism-old", Tag: "cand"})
	live["status"] = node{"latestReadyRevisionName": "prism-old"}
	got := Reroll(live, "prism-rb1")
	if _, ok := got["status"]; ok {
		t.Fatal("status kept")
	}
	if got["spec"].(node)["template"].(node)["metadata"].(node)["name"] != "prism-rb1" {
		t.Fatal("revision name not set")
	}
	traffic := got["spec"].(node)["traffic"].([]any)
	if len(traffic) != 1 || traffic[0].(node)["latestRevision"] != true {
		t.Fatalf("traffic = %v", traffic)
	}
	if imageOf(got) != "img:1" {
		t.Fatal("image changed")
	}
}

const optionalTmpl = tmpl + `        - name: EXTRA
          value: ${PRISM_REVIEW_EXTRA_TARGETS}
`

func TestRenderOptionalPlaceholderWithAValue(t *testing.T) {
	svc, err := Render([]byte(optionalTmpl), map[string]string{"PRISM_IMAGE": "i", "PRISM_ORG": "o", "PRISM_REVIEW_EXTRA_TARGETS": "acme/example"}, Traffic{})
	if err != nil {
		t.Fatal(err)
	}
	if got := envMap(svc)["EXTRA"]; got != "acme/example" {
		t.Fatalf("EXTRA = %q", got)
	}
}

func TestRenderDropsAnUnsetOrEmptyOptionalPlaceholder(t *testing.T) {
	for _, vals := range []map[string]string{
		{"PRISM_IMAGE": "i", "PRISM_ORG": "o"},
		{"PRISM_IMAGE": "i", "PRISM_ORG": "o", "PRISM_REVIEW_EXTRA_TARGETS": ""},
	} {
		svc, err := Render([]byte(optionalTmpl), vals, Traffic{})
		if err != nil {
			t.Fatal(err)
		}
		env := envMap(svc)
		if _, ok := env["EXTRA"]; ok {
			t.Fatalf("EXTRA rendered: %v", env)
		}
		if env["ORG"] != "o" || env["PLAIN"] != "on" {
			t.Fatalf("other env changed: %v", env)
		}
	}
}

func TestRenderTheServiceTemplateWithAndWithoutExtraTargets(t *testing.T) {
	raw, err := os.ReadFile("../../deploy/service.yaml")
	if err != nil {
		t.Fatal(err)
	}
	vals := map[string]string{}
	for _, name := range placeholder.FindAllStringSubmatch(string(raw), -1) {
		vals[name[1]] = "x"
	}
	svc, err := Render(raw, vals, Traffic{})
	if err != nil {
		t.Fatal(err)
	}
	env := envMap(svc)
	if env["REVIEW_EXTRA_TARGETS"] != "x" || env["USER_REVIEW_DAILY_CAP"] != "60" || env["MENTION_DAILY_CAP"] != "6" {
		t.Fatalf("env = %v", env)
	}

	delete(vals, "PRISM_REVIEW_EXTRA_TARGETS")
	svc, err = Render(raw, vals, Traffic{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := envMap(svc)["REVIEW_EXTRA_TARGETS"]; ok {
		t.Fatal("REVIEW_EXTRA_TARGETS rendered without a value")
	}
}
