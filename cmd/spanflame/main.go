package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"pr-review-server/internal/spanflame"
)

type cliOptions struct {
	OutHTML    string
	FoldedPath string
	Weight     string
	ValuesPath string
	Title      string
	Groups     []spanflame.GroupInput
	ShowHelp   bool
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "spanflame: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	opts, err := parseArgs(args)
	if err != nil {
		printUsage(stderr)
		return err
	}
	if opts.ShowHelp {
		printUsage(stdout)
		return nil
	}
	if opts.FoldedPath != "" {
		if _, err := spanflame.NormalizeWeight(opts.Weight); err != nil {
			return err
		}
	}

	var values []spanflame.ValueEntry
	if opts.ValuesPath != "" {
		values, err = spanflame.LoadValuesFile(opts.ValuesPath)
		if err != nil {
			return err
		}
	}

	report, err := spanflame.BuildReportWithWarnings(opts.Groups, values, opts.Title, stderr)
	if err != nil {
		return err
	}

	writeHTML := opts.OutHTML != "" || opts.FoldedPath == ""
	if writeHTML {
		var buf bytes.Buffer
		if err := spanflame.RenderHTML(&buf, report); err != nil {
			return fmt.Errorf("render html: %w", err)
		}
		if opts.OutHTML == "" || opts.OutHTML == "-" {
			if _, err := stdout.Write(buf.Bytes()); err != nil {
				return err
			}
		} else {
			if err := writeFileAtomically(opts.OutHTML, buf.Bytes()); err != nil {
				return err
			}
		}
	}

	if opts.FoldedPath != "" {
		var buf bytes.Buffer
		if err := spanflame.WriteFolded(&buf, report, opts.Weight); err != nil {
			return fmt.Errorf("write folded: %w", err)
		}
		if opts.FoldedPath == "-" {
			if _, err := stdout.Write(buf.Bytes()); err != nil {
				return err
			}
		} else {
			if err := writeFileAtomically(opts.FoldedPath, buf.Bytes()); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeFileAtomically(path string, content []byte) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".spanflame-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func parseArgs(args []string) (cliOptions, error) {
	opts := cliOptions{Weight: "seconds"}

	type pendingGroup struct {
		label string
		paths []string
	}
	var groups []pendingGroup
	var loosePaths []string
	endFlags := false

	takeValue := func(i int, inline string, hasInline bool, name string) (string, int, error) {
		if hasInline {
			return inline, i, nil
		}
		if i+1 >= len(args) {
			return "", i, fmt.Errorf("flag %s requires a value", name)
		}
		return args[i+1], i + 1, nil
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !endFlags && arg == "--" {
			endFlags = true
			continue
		}
		if !endFlags && strings.HasPrefix(arg, "-") && arg != "-" {
			raw := strings.TrimLeft(arg, "-")
			name, inline, hasInline := strings.Cut(raw, "=")
			switch name {
			case "h", "help":
				opts.ShowHelp = true
				return opts, nil
			case "o", "out":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				opts.OutHTML = val
				i = next
			case "values":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				opts.ValuesPath = val
				i = next
			case "folded":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				opts.FoldedPath = val
				i = next
			case "weight":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				opts.Weight = val
				i = next
			case "title":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				opts.Title = val
				i = next
			case "label":
				val, next, err := takeValue(i, inline, hasInline, arg)
				if err != nil {
					return opts, err
				}
				i = next
				g := pendingGroup{label: val}
				if lhs, rhs, ok := strings.Cut(val, "="); ok && lhs != "" && rhs != "" {
					if _, statErr := os.Stat(rhs); statErr == nil {
						g.label = lhs
						g.paths = append(g.paths, rhs)
					}
				}
				groups = append(groups, g)
			default:
				return opts, fmt.Errorf("unknown flag %q", arg)
			}
			continue
		}

		if len(groups) > 0 {
			groups[len(groups)-1].paths = append(groups[len(groups)-1].paths, arg)
		} else {
			loosePaths = append(loosePaths, arg)
		}
	}

	if len(groups) == 0 {
		if len(loosePaths) == 0 {
			return opts, errors.New("no input files or directories given")
		}
		opts.Groups = []spanflame.GroupInput{{Paths: loosePaths}}
		return opts, nil
	}

	// Support "--label A --label B dirA dirB" where all labels precede all paths.
	if len(groups) > 1 {
		emptyPrefix := true
		for i := range len(groups) - 1 {
			if len(groups[i].paths) > 0 {
				emptyPrefix = false
				break
			}
		}
		lastPaths := groups[len(groups)-1].paths
		if emptyPrefix && len(loosePaths) == 0 && len(lastPaths) == len(groups) {
			for i := range groups {
				groups[i].paths = []string{lastPaths[i]}
			}
		}
	}

	if len(loosePaths) > 0 {
		if len(groups) == 1 && len(groups[0].paths) == 0 {
			groups[0].paths = loosePaths
		} else {
			return opts, errors.New("paths appeared before the first --label; put each group's paths after its --label")
		}
	}

	for _, g := range groups {
		if len(g.paths) == 0 {
			return opts, fmt.Errorf("group %q has no input files or directories", g.label)
		}
		opts.Groups = append(opts.Groups, spanflame.GroupInput{Label: g.label, Paths: g.paths})
	}
	return opts, nil
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, "usage: spanflame [flags] [--label NAME] <file-or-dir>... [--label NAME <file-or-dir>...]")
	fmt.Fprintln(w, "flags:")
	fmt.Fprintln(w, "  -o, --out PATH       write self-contained HTML report to PATH (default stdout when --folded is unset)")
	fmt.Fprintln(w, "      --label NAME     label a group of sidecars (repeat to compare two groups)")
	fmt.Fprintln(w, "      --values PATH    optional JSON file: [{group?, sidecar, span_id, found, posted, lost}]")
	fmt.Fprintln(w, "      --folded PATH    write folded-stack text (stack;path weight) to PATH (- for stdout)")
	fmt.Fprintln(w, "      --weight METRIC  folded weight: seconds (ms), dollars (microdollars), input_tokens, output_tokens, reasoning_tokens")
	fmt.Fprintln(w, "      --title TEXT     custom page title")
}
