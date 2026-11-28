// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/go-steer/shipmind/internal/archive"
	"github.com/go-steer/shipmind/internal/judge"
	"github.com/go-steer/shipmind/internal/scenario"
)

// Test hooks for `shipmind scenario regrade`.
var (
	newArchiveStore = func(g *archive.GCS) scenario.ArchiveStore { return g }
	regradeCommit   = defaultRegradeCommit
	regradeNow      = time.Now
)

// runRegrade implements `shipmind scenario regrade`: apply today's checks
// (mentions, absent, trajectory, results, and optionally an LLM judge) to
// archived scenario runs (local directories or gs:// prefixes) without ever
// modifying the archived bundles (core-agent#1382), and report version/model
// trends (#91).
func runRegrade(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("shipmind scenario regrade", flag.ContinueOnError)
	fs.SetOutput(stderr)
	scenariosDir := fs.String("scenarios", "e2e/scenarios", "the scenario directories, by name")
	scenarioFilter := fs.String("scenario", "", "only re-grade runs of this scenario")
	sinceRaw := fs.String("since", "", "only re-grade runs started at or after this UTC date (YYYY-MM-DD or RFC3339)")
	jsonOut := fs.Bool("json", false, "print the full re-grade report as JSON")
	verbose := fs.Bool("v", false, "list every run's verdict in the text report (default: failed or changed runs only)")
	jf := addJudgeFlags(fs, "judge")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, scenarioUsage)
		return 2
	}
	if err := jf.check(); err != nil {
		fmt.Fprintf(stderr, "shipmind scenario regrade: %v\n", err)
		return 2
	}
	since, err := parseSince(*sinceRaw)
	if err != nil {
		fmt.Fprintf(stderr, "shipmind scenario regrade: %v\n", err)
		return 2
	}
	for _, target := range fs.Args() {
		if strings.HasPrefix(target, "gs://") {
			if _, err := archive.Parse(target); err != nil {
				fmt.Fprintf(stderr, "shipmind scenario regrade: %v\n", err)
				return 2
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	grader, err := jf.grader(ctx, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "shipmind scenario regrade: %v\n", err)
		return 2
	}

	filter := scenario.ArchiveFilter{Scenario: *scenarioFilter, Since: since}
	archives, loadErr := loadRegradeInputs(ctx, fs.Args(), filter, stderr)
	if len(archives) == 0 {
		if loadErr == 0 {
			fmt.Fprintln(stderr, "shipmind scenario regrade: no archived runs found")
			return 1
		}
		return loadErr
	}

	commit, dirty := regradeCommit(*scenariosDir)
	opts := scenario.RegradeOptions{
		Judge:        grader,
		GraderCommit: commit,
		GraderDirty:  dirty,
	}
	report := scenario.RegradeReport{
		Schema:       1,
		GradedAt:     regradeNow().UTC().Format(time.RFC3339),
		GraderCommit: commit,
		GraderDirty:  dirty,
		ScenariosDir: *scenariosDir,
		Sources:      append([]string(nil), fs.Args()...),
	}
	if grader != nil {
		report.JudgeModel = *jf.model
		report.JudgeEffort = *jf.effort
		report.JudgeRubric = judge.RubricID
	}

	status := loadErr
	loaded := map[string]*scenario.Scenario{}
	for _, ar := range archives {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "shipmind scenario regrade: stopped: %v\n", ctx.Err())
			return 1
		}
		if ar.Err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", ar.Source, ar.Err)
			status = 1
			continue
		}
		name := ar.ScenarioName()
		if name == "" || strings.ContainsAny(name, `/\`) || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
			fmt.Fprintf(stderr, "%s: invalid or missing scenario name %q\n", ar.Source, name)
			status = 1
			continue
		}
		s, ok := loaded[name]
		if !ok {
			s, err = scenario.Load(filepath.Join(*scenariosDir, name))
			if err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", ar.Source, err)
				status = 1
				continue
			}
			loaded[name] = s
		}
		rr, rerr := scenario.RegradeRun(ctx, s, ar, opts)
		if rerr != nil {
			fmt.Fprintf(stderr, "%s: %v\n", ar.Source, rerr)
			status = 1
		}
		if rr != nil {
			report.Runs = append(report.Runs, *rr)
		}
	}

	report.Summary, report.ByScenario = scenario.SummarizeRegrade(report.Runs)
	if *jsonOut {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "shipmind scenario regrade: %v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(b))
		return status
	}
	writeRegradeReport(stdout, report, *verbose)
	return status
}

func loadRegradeInputs(ctx context.Context, targets []string, filter scenario.ArchiveFilter, stderr io.Writer) ([]scenario.ArchivedRun, int) {
	var all []scenario.ArchivedRun
	status := 0
	for _, target := range targets {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "shipmind scenario regrade: stopped: %v\n", ctx.Err())
			return all, 1
		}
		var runs []scenario.ArchivedRun
		var warnings []string
		var err error
		if strings.HasPrefix(target, "gs://") {
			g, _ := archive.Parse(target)
			runs, warnings, err = scenario.LoadGCSArchivesFiltered(ctx, newArchiveStore(g), filter)
		} else {
			runs, warnings, err = scenario.LoadLocalArchivesFiltered(target, filter)
		}
		for _, w := range warnings {
			fmt.Fprintf(stderr, "regrade: %s\n", w)
		}
		if err != nil {
			fmt.Fprintf(stderr, "shipmind scenario regrade: %s: %v\n", target, err)
			status = 1
			continue
		}
		all = append(all, runs...)
	}
	return all, status
}

func parseSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse("2006-01-02", raw); err == nil {
		return t.UTC(), nil
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	return time.Time{}, fmt.Errorf("-since %q: want YYYY-MM-DD or RFC3339", raw)
}

func defaultRegradeCommit(scenariosDir string) (string, bool) {
	if commit, dirty := scenario.GraderCommit(); commit != "" {
		if info, err := os.Stat(scenariosDir); err == nil && info.IsDir() {
			if dirtyOut, ok := gitReadOnly(scenariosDir, "status", "--porcelain", "--", "."); ok && dirtyOut != "" {
				dirty = true
			} else if head, ok := gitReadOnly(scenariosDir, "rev-parse", "HEAD"); ok && head != "" && head != commit {
				dirty = true
			}
		}
		return commit, dirty
	}
	for _, dir := range []string{scenariosDir, "."} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		if commit, ok := gitReadOnly(dir, "rev-parse", "HEAD"); ok && commit != "" {
			dirtyOut, dirtyOK := gitReadOnly(dir, "status", "--porcelain")
			return commit, dirtyOK && dirtyOut != ""
		}
	}
	return "unknown", false
}

func gitReadOnly(dir string, args ...string) (string, bool) {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) //nolint:gosec // fixed git binary with read-only subcommands
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return strings.TrimSpace(out.String()), true
}

func writeRegradeReport(w io.Writer, report scenario.RegradeReport, verbose bool) {
	grader := shortCommit(report.GraderCommit)
	if report.GraderDirty {
		grader += "+dirty"
	}
	extra := ""
	if report.JudgeModel != "" {
		extra = fmt.Sprintf(", judge %s (%s)", report.JudgeModel, report.JudgeEffort)
	}
	fmt.Fprintf(w, "regrade: %d runs from %d source(s) (grader %s%s)\n\n",
		len(report.Runs), len(report.Sources), grader, extra)

	writeTrendTable(w, report.Summary, false)

	distinctScenarios := map[string]bool{}
	for _, g := range report.ByScenario {
		distinctScenarios[g.Scenario] = true
	}
	if len(distinctScenarios) > 1 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "BY SCENARIO")
		writeTrendTable(w, report.ByScenario, true)
	}

	mixed := false
	for _, g := range report.Summary {
		if g.JudgeMixed {
			mixed = true
			break
		}
	}
	if mixed {
		fmt.Fprintln(w, "\n* archived judge grades span multiple judge models/rubrics; pass -judge MODEL for comparable scores")
	}

	writeRunDetails(w, report.Runs, verbose)
}

func writeTrendTable(w io.Writer, groups []scenario.TrendGroup, withScenario bool) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if withScenario {
		fmt.Fprintln(tw, "SCENARIO\tAGENT\tMODEL\tRUNS\tPASS\tCHANGED\tMODEL CALLS\tAVG COST\tJUDGE")
	} else {
		fmt.Fprintln(tw, "AGENT\tMODEL\tRUNS\tPASS\tCHANGED\tMODEL CALLS\tAVG COST\tJUDGE")
	}
	for _, g := range groups {
		passCol := fmt.Sprintf("%d/%d (%.0f%%)", g.Passed, g.Runs, g.PassRate*100)
		callsCol := "-"
		if g.ModelCallsRuns > 0 {
			callsCol = fmt.Sprintf("%.1f", g.AvgModelCalls)
		}
		costCol := "-"
		if g.CostRuns > 0 {
			costCol = fmt.Sprintf("$%.4f", g.AvgCostUSD)
		}
		judgeCol := "-"
		if g.Judged > 0 {
			judgeCol = fmt.Sprintf("%.1f/5 (%d)", g.AvgJudgeScore, g.Judged)
			if g.JudgeMixed {
				judgeCol += "*"
			}
		}
		if withScenario {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%d\t%s\t%s\t%s\n",
				g.Scenario, g.Agent, g.Model, g.Runs, passCol, g.Changed, callsCol, costCol, judgeCol)
		} else {
			fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%d\t%s\t%s\t%s\n",
				g.Agent, g.Model, g.Runs, passCol, g.Changed, callsCol, costCol, judgeCol)
		}
	}
	_ = tw.Flush()
}

func writeRunDetails(w io.Writer, runs []scenario.RegradedRun, verbose bool) {
	var shown []scenario.RegradedRun
	for _, r := range runs {
		if verbose || !r.Pass || r.Changed || (r.Judge != nil && r.Judge.Error != "") {
			shown = append(shown, r)
		}
	}
	if len(shown) == 0 {
		return
	}
	fmt.Fprintln(w)
	if verbose {
		fmt.Fprintln(w, "RUNS")
	} else {
		fmt.Fprintln(w, "FAILED OR CHANGED RUNS")
	}
	for _, r := range shown {
		verdict := "PASS"
		if !r.Pass {
			verdict = "FAIL"
		}
		delta := ""
		if r.Changed && r.OriginalPass != nil {
			if *r.OriginalPass {
				delta = " (was PASS)"
			} else {
				delta = " (was FAIL)"
			}
		}
		judgeInfo := ""
		if r.Judge != nil {
			switch {
			case r.Judge.Error != "":
				judgeInfo = fmt.Sprintf(" judge=error(%s)", r.Judge.Error)
			case r.Judge.Score > 0:
				judgeInfo = fmt.Sprintf(" judge=%d/5(%s)", r.Judge.Score, r.JudgeSource)
			}
		}
		fmt.Fprintf(w, "  %s%s  %s/%s  agent=%s model=%s%s\n",
			verdict, delta, r.Scenario, r.Workload, r.Agent, r.Model, judgeInfo)
		for _, f := range r.Failures {
			fmt.Fprintf(w, "    fail: %s\n", f)
		}
		for _, n := range r.Notes {
			fmt.Fprintf(w, "    note: %s\n", n)
		}
	}
}

func shortCommit(c string) string {
	if len(c) > 12 {
		return c[:12]
	}
	return c
}
