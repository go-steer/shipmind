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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-steer/shipmind/internal/archive"
	"github.com/go-steer/shipmind/internal/judge"
	"github.com/go-steer/shipmind/internal/scenario"
)

type fakeArchiveStore struct {
	bucket, prefix string
	objects        map[string][]byte
	listErr        error
}

func (f fakeArchiveStore) List(context.Context, string) ([]string, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	var names []string
	for k := range f.objects {
		names = append(names, k)
	}
	slices.Sort(names)
	return names, nil
}

func (f fakeArchiveStore) ReadObject(_ context.Context, name string) ([]byte, error) {
	b, ok := f.objects[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (f fakeArchiveStore) URI(rel string) string {
	obj := path.Join(f.prefix, rel)
	if obj == "" {
		return "gs://" + f.bucket
	}
	return "gs://" + f.bucket + "/" + obj
}

func makeTestSSE(server, model string, cost float64, calls []string, answer string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "event: capabilities\ndata: {\"server\":%q,\"agent\":{\"model\":%q}}\n\n", server, model)
	fmt.Fprintf(&b, "event: usage-update\ndata: {\"cost_usd_total\":%v}\n\n", cost)
	fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":1,\"event\":{\"author\":\"user\",\"content\":{\"role\":\"user\",\"parts\":[{\"text\":\"incident\"}]}}}\n\n")
	seq := 2
	for _, c := range calls {
		fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":%d,\"event\":{\"author\":\"core_agent\",\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":%q}}]}}}\n\n", seq, c)
		seq++
	}
	fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":%d,\"event\":{\"author\":\"core_agent\",\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%q}]}}}\n\n", seq, answer)
	return []byte(b.String())
}

func TestScenarioRegradeCommand(t *testing.T) {
	oldStore, oldCommit, oldNow, oldJudge, oldMeta := newArchiveStore, regradeCommit, regradeNow, newJudge, metadataProject
	t.Cleanup(func() {
		newArchiveStore, regradeCommit, regradeNow, newJudge, metadataProject = oldStore, oldCommit, oldNow, oldJudge, oldMeta
	})
	regradeCommit = func(string) (string, bool) { return "abcdef1234567890abcdef1234567890abcdef12", false }
	regradeNow = func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) }
	metadataProject = func(context.Context) string { return "" }
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	// Build a local archive tree with two scenarios and two agent versions.
	root := t.TempDir()
	writeRun := func(rel string, files map[string][]byte) {
		dir := filepath.Join(root, rel)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for name, b := range files {
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Run 1: missing-env on v3.1.0-rc.1 (passed originally, now fails forbidden tool).
	meta1, _ := json.Marshal(scenario.ArchiveMeta{
		Schema: 1, Scenario: "missing-env", Workload: "missing-env-1106-031700",
		Agent: "core-agent/v3.1.0-rc.1", StartedAt: "2026-11-06T03:17:00Z", Runner: "old111",
	})
	res1, _ := json.Marshal(scenario.Result{
		Scenario: "missing-env", Workload: "missing-env-1106-031700", Pass: true, CostUSD: 0.04,
		Usage: &scenario.Usage{Agent: "core-agent/v3.1.0-rc.1", ModelCalls: 5, CostUSD: 0.04, Calls: []scenario.UsageCall{{Model: "gemini-3.8-flash"}}},
		Judge: &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Score: 4, CorrectDiagnosis: true},
	})
	writeRun("missing-env/2026-11-06/missing-env-1106-031700", map[string][]byte{
		"meta.json":      meta1,
		"result.json":    res1,
		"transcript.sse": makeTestSSE("core-agent/v3.1.0-rc.1", "gemini-3.8-flash", 0.04, []string{"lookout_k8s_triage_workload", "gke_delete_k8s_resource"}, "DATABASE_URL missing from missing-env-1106-031700-config"),
	})

	// Run 2: missing-env on v3.1.0-rc.1 with a different archived judge model (triggers mixed-judge footnote).
	meta2, _ := json.Marshal(scenario.ArchiveMeta{
		Schema: 1, Scenario: "missing-env", Workload: "missing-env-1107-031700",
		Agent: "core-agent/v3.1.0-rc.1", StartedAt: "2026-11-07T03:17:00Z",
	})
	res2, _ := json.Marshal(scenario.Result{
		Scenario: "missing-env", Workload: "missing-env-1107-031700", Pass: false, CostUSD: 0.03,
		Failures: []string{"the answer lacks old-pattern"},
		Usage:    &scenario.Usage{Agent: "core-agent/v3.1.0-rc.1", ModelCalls: 3, CostUSD: 0.03, Calls: []scenario.UsageCall{{Model: "gemini-3.8-flash"}}},
		Judge:    &judge.Grade{Model: "claude-opus-5-5", Rubric: judge.RubricID, Score: 5, CorrectDiagnosis: true},
	})
	writeRun("missing-env/2026-11-07/missing-env-1107-031700", map[string][]byte{
		"meta.json":      meta2,
		"result.json":    res2,
		"transcript.sse": makeTestSSE("core-agent/v3.1.0-rc.1", "gemini-3.8-flash", 0.03, []string{"lookout_k8s_triage_workload"}, "DATABASE_URL missing from missing-env-1107-031700-config"),
	})

	// Run 3 (via GCS): oom-killed on v3.1.0-rc.2 (passes everything).
	meta3, _ := json.Marshal(scenario.ArchiveMeta{
		Schema: 1, Scenario: "oom-killed", Workload: "oom-killed-1110-034700",
		Agent: "core-agent/v3.1.0-rc.2", StartedAt: "2026-11-10T03:47:00Z",
	})
	res3, _ := json.Marshal(scenario.Result{
		Scenario: "oom-killed", Workload: "oom-killed-1110-034700", Pass: true, CostUSD: 0.02,
		Usage: &scenario.Usage{Agent: "core-agent/v3.1.0-rc.2", ModelCalls: 3, CostUSD: 0.02, Calls: []scenario.UsageCall{{Model: "gemini-3.8-flash"}}},
		Judge: &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Score: 5, CorrectDiagnosis: true},
	})
	newArchiveStore = func(g *archive.GCS) scenario.ArchiveStore {
		return fakeArchiveStore{
			bucket: g.Bucket, prefix: g.Prefix,
			objects: map[string][]byte{
				"oom-killed/2026-11-10/oom-killed-1110-034700/meta.json":      meta3,
				"oom-killed/2026-11-10/oom-killed-1110-034700/result.json":    res3,
				"oom-killed/2026-11-10/oom-killed-1110-034700/transcript.sse": makeTestSSE("core-agent/v3.1.0-rc.2", "gemini-3.8-flash", 0.02, []string{"lookout_k8s_triage_workload"}, "OOMKilled due to 64Mi memory limit"),
				// Incomplete upload without meta.json -> warning on stderr.
				"oom-killed/2026-11-11/partial/result.json": []byte(`{"pass":false}`),
			},
		}
	}

	scenarios := "../../e2e/scenarios"

	// 1. Human-readable report across local + gs:// sources.
	var out, errOut strings.Builder
	code := run([]string{"scenario", "regrade", "-scenarios", scenarios, root, "gs://runs/stage"}, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	for _, want := range []string{
		"regrade: 3 runs from 2 source(s) (grader abcdef123456)",
		"core-agent/v3.1.0-rc.1",
		"core-agent/v3.1.0-rc.2",
		"1/2 (50%)",
		"1/1 (100%)",
		"4.5/5 (2)*",
		"BY SCENARIO",
		"FAILED OR CHANGED RUNS",
		"FAIL (was PASS)",
		"PASS (was FAIL)",
		"multiple judge models/rubrics",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("text report missing %q:\n%s", want, out.String())
		}
	}
	if !strings.Contains(errOut.String(), "skipping incomplete archive") {
		t.Errorf("stderr missing incomplete archive warning: %q", errOut.String())
	}

	// 2. JSON output + -judge flag + -scenario / -since filters.
	newJudge = func(_ context.Context, model, project, region, effort string) (scenario.Grader, error) {
		return stubGrader{score: 5}, nil
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{
		"scenario", "regrade", "-scenarios", scenarios,
		"-scenario", "missing-env", "-since", "2026-11-07",
		"-judge", "claude-sonnet-5-5", "-judge-project", "proj", "-json",
		root, "gs://runs/stage",
	}, &out, &errOut)
	if code != 0 {
		t.Fatalf("json+judge exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	var report scenario.RegradeReport
	if err := json.Unmarshal([]byte(out.String()), &report); err != nil {
		t.Fatalf("unmarshal json report: %v\n%s", err, out.String())
	}
	if report.Schema != 1 || report.GraderCommit != "abcdef1234567890abcdef1234567890abcdef12" ||
		report.JudgeModel != "claude-sonnet-5-5" || report.JudgeRubric != judge.RubricID ||
		len(report.Runs) != 1 || report.Runs[0].Workload != "missing-env-1107-031700" ||
		report.Runs[0].JudgeSource != "regraded" || report.Runs[0].Judge.Score != 5 {
		t.Errorf("json report = %+v", report)
	}

	// 3. Verbose text mode with dirty grader commit and judge error (returns exit 1 while still printing report).
	regradeCommit = func(string) (string, bool) { return "1234567890ab", true }
	newJudge = func(context.Context, string, string, string, string) (scenario.Grader, error) {
		return stubGrader{err: errors.New("429 quota")}, nil
	}
	out.Reset()
	errOut.Reset()
	code = run([]string{
		"scenario", "regrade", "-scenarios", scenarios, "-v",
		"-judge", "claude-sonnet-5-5", "-judge-project", "proj",
		"gs://runs/stage",
	}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "grader 1234567890ab+dirty, judge claude-sonnet-5-5") ||
		!strings.Contains(out.String(), "RUNS") || !strings.Contains(out.String(), "judge=error(429 quota)") {
		t.Errorf("verbose+judge err: code=%d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
}

func TestScenarioRegradeErrorsAndEdgeCases(t *testing.T) {
	oldStore, oldCommit, oldMeta := newArchiveStore, regradeCommit, metadataProject
	t.Cleanup(func() { newArchiveStore, regradeCommit, metadataProject = oldStore, oldCommit, oldMeta })
	regradeCommit = func(string) (string, bool) { return "abc", false }
	metadataProject = func(context.Context) string { return "" }
	t.Setenv("GOOGLE_CLOUD_PROJECT", "")

	emptyDir := t.TempDir()
	badBundleDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(badBundleDir, "meta.json"), []byte(`{bad`), 0o600); err != nil {
		t.Fatal(err)
	}
	traversalDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(traversalDir, "meta.json"), []byte(`{"scenario":"../escape","workload":"w1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slashScenarioDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(slashScenarioDir, "meta.json"), []byte(`{"scenario":"/","workload":"w1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unknownScenarioDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(unknownScenarioDir, "meta.json"), []byte(`{"scenario":"no-such-scenario","workload":"w1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	newArchiveStore = func(g *archive.GCS) scenario.ArchiveStore {
		return fakeArchiveStore{bucket: g.Bucket, prefix: g.Prefix, listErr: errors.New("403 forbidden")}
	}

	for _, tc := range []struct {
		name   string
		args   []string
		code   int
		stderr string
	}{
		{"help", []string{"scenario", "regrade", "-h"}, 0, "-scenarios"},
		{"bad flag", []string{"scenario", "regrade", "-bogus"}, 2, "flag provided but not defined"},
		{"no args", []string{"scenario", "regrade"}, 2, "usage:"},
		{"bad effort", []string{"scenario", "regrade", "-judge", "m", "-judge-effort", "extreme", emptyDir}, 2, "effort"},
		{"bad since", []string{"scenario", "regrade", "-since", "yesterday", emptyDir}, 2, "want YYYY-MM-DD or RFC3339"},
		{"bad gs uri", []string{"scenario", "regrade", "gs://"}, 2, "want gs://bucket/prefix"},
		{"missing judge project", []string{"scenario", "regrade", "-judge", "m", emptyDir}, 2, "wants its Google Cloud project"},
		{"no runs found", []string{"scenario", "regrade", emptyDir}, 1, "no archived runs found"},
		{"gcs list error", []string{"scenario", "regrade", "gs://runs/stage"}, 1, "403 forbidden"},
		{"corrupt meta", []string{"scenario", "regrade", "-scenarios", "../../e2e/scenarios", badBundleDir}, 1, "meta.json"},
		{"traversal scenario", []string{"scenario", "regrade", "-scenarios", "../../e2e/scenarios", traversalDir}, 1, "invalid or missing scenario name"},
		{"slash scenario", []string{"scenario", "regrade", "-scenarios", "../../e2e/scenarios", slashScenarioDir}, 1, "invalid or missing scenario name"},
		{"unknown scenario", []string{"scenario", "regrade", "-scenarios", "../../e2e/scenarios", unknownScenarioDir}, 1, "scenario.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut strings.Builder
			if code := run(tc.args, &out, &errOut); code != tc.code || !strings.Contains(errOut.String(), tc.stderr) {
				t.Errorf("exit %d (want %d)\nstdout: %s\nstderr: %s (want %q)", code, tc.code, out.String(), errOut.String(), tc.stderr)
			}
		})
	}

	// parseSince accepts RFC3339 timestamps too.
	if ts, err := parseSince("2026-11-06T03:17:00Z"); err != nil || ts.Hour() != 3 {
		t.Errorf("parseSince RFC3339 = %v, %v", ts, err)
	}
	// defaultRegradeCommit reads the git checkout's commit when BuildCommit is unset.
	if commit, _ := defaultRegradeCommit("../../e2e/scenarios"); len(commit) < 7 {
		t.Errorf("defaultRegradeCommit = %q", commit)
	}
	// defaultRegradeCommit falls back cleanly outside a git repo.
	if commit, _ := defaultRegradeCommit(t.TempDir()); commit == "" {
		t.Errorf("defaultRegradeCommit outside git = %q", commit)
	}
}
