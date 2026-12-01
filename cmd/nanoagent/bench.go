package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"time"

	"nanoagent/internal/bench"
)

func runBench(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	suite := fs.String("suite", "benchmarks/suites/mvp.yaml", "suite file")
	url := fs.String("base-url", "http://127.0.0.1:8080/v1", "OpenAI-compatible base URL")
	model := fs.String("model", "qwen3-4b", "model alias")
	regime := fs.String("regime", bench.RegimeWarmPrefix, "no_cache or warm_prefix")
	reps := fs.Int("reps", 10, "repetitions per case")
	timeout := fs.Duration("case-timeout", 60*time.Second, "deadline per case")
	extra := fs.String("extra", "", "JSON object merged into each request")
	label := fs.String("label", "", "free text describing hardware and backend")
	out := fs.String("out", "", "output file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *regime != bench.RegimeNoCache && *regime != bench.RegimeWarmPrefix {
		return fmt.Errorf("unknown regime %q", *regime)
	}
	if *reps < 1 {
		return errors.New("--reps must be at least 1")
	}
	s, err := bench.Load(*suite)
	if err != nil {
		return err
	}
	o := bench.Options{Model: *model, Regime: *regime, Reps: *reps, Temperature: 0.2, CaseTimeout: *timeout}
	if *extra != "" {
		if err := json.Unmarshal([]byte(*extra), &o.Extra); err != nil {
			return fmt.Errorf("--extra: %w", err)
		}
	}
	cl := &bench.Client{BaseURL: *url}
	started := time.Now().UTC().Format(time.RFC3339)
	var runs []bench.Run
	// Interleave cases inside each repetition so drift affects all of them.
	for rep := 0; rep < o.Reps; rep++ {
		for _, c := range s.Cases {
			if !bench.Runnable(c) {
				continue
			}
			r := bench.RunDirect(ctx, cl, s, c, rep, o)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			runs = append(runs, r)
			fmt.Fprintf(os.Stderr, "%s rep=%d ok=%v %.0fms %s%s\n", r.Case, rep, r.OK, r.TotalMS, r.Reason, r.Error)
		}
	}
	report := map[string]any{
		"kind": "direct-backend", "label": *label, "started_utc": started,
		"client_os": runtime.GOOS, "go": runtime.Version(), "model": *model, "regime": *regime,
		"reps": *reps, "extra": o.Extra, "ttft": "not measured (no streaming)",
		"groups": bench.Aggregate(runs), "runs": runs,
	}
	b, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	if *out == "" {
		_, err = os.Stdout.Write(append(b, '\n'))
		return err
	}
	return os.WriteFile(*out, append(b, '\n'), 0o644)
}
