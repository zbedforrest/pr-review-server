// deployconfig renders deploy/service.yaml into a Cloud Run service spec and
// compares specs without printing values, so its output is safe in public
// workflow logs.
//
// Usage:
//
//	deployconfig render -template deploy/service.yaml -image IMG [-revision NAME] [-pin REV -tag TAG]
//	deployconfig diff -want rendered.yaml -live live.yaml
//	deployconfig reroll -live live.yaml -revision NAME
//
// Placeholders ${PRISM_X} take their values from the PRISM_X environment
// variable. The deploy workflow feeds them from environment secrets so the
// private values stay masked in logs. Every placeholder is required except
// PRISM_REVIEW_EXTRA_TARGETS, whose env entry is left out when it is unset or
// empty.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "render":
		err = runRender(os.Args[2:], os.Stdout)
	case "diff":
		err = runDiff(os.Args[2:], os.Stdout)
	case "reroll":
		err = runReroll(os.Args[2:], os.Stdout)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "deployconfig:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: deployconfig render|diff|reroll [flags]")
	os.Exit(2)
}

func runRender(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("render", flag.ContinueOnError)
	tmpl := fs.String("template", "deploy/service.yaml", "service template")
	image := fs.String("image", "", "container image reference")
	revision := fs.String("revision", "", "revision name for the new template")
	pin := fs.String("pin", "", "keep 100% of traffic on this revision and give the new one 0% (requires -revision)")
	tag := fs.String("tag", "", "traffic tag for the new revision (requires -pin and -revision)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *image == "" {
		return fmt.Errorf("-image is required")
	}
	vars := placeholderValues(os.Environ())
	vars["PRISM_IMAGE"] = *image
	raw, err := os.ReadFile(*tmpl)
	if err != nil {
		return err
	}
	svc, err := Render(raw, vars, Traffic{Revision: *revision, PinRevision: *pin, Tag: *tag})
	if err != nil {
		return err
	}
	return writeYAML(out, svc)
}

func runDiff(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	want := fs.String("want", "", "rendered spec")
	live := fs.String("live", "", "live spec from gcloud run services describe --format=export")
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := readYAML(*want)
	if err != nil {
		return err
	}
	l, err := readYAML(*live)
	if err != nil {
		return err
	}
	changes := Diff(w, l)
	if len(changes) == 0 {
		fmt.Fprintln(out, "no config changes")
		return nil
	}
	for _, c := range changes {
		fmt.Fprintln(out, c)
	}
	return nil
}

func runReroll(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("reroll", flag.ContinueOnError)
	live := fs.String("live", "", "spec saved before the failed deploy")
	revision := fs.String("revision", "", "name for the fresh revision")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *revision == "" {
		return fmt.Errorf("-revision is required")
	}
	l, err := readYAML(*live)
	if err != nil {
		return err
	}
	return writeYAML(out, Reroll(l, *revision))
}
