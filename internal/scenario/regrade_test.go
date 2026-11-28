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

package scenario

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-steer/shipmind/internal/judge"
)

func makeSSE(server, model string, cost float64, calls []string, answer string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "event: capabilities\ndata: {\"server\":%q,\"agent\":{\"model\":%q}}\n\n", server, model)
	fmt.Fprintf(&b, "event: status-update\ndata: {\"model\":%q,\"turn_state\":\"idle\"}\n\n", model)
	fmt.Fprintf(&b, "event: usage-update\ndata: {\"cost_usd_total\":%v}\n\n", cost)
	fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":1,\"event\":{\"author\":\"user\",\"content\":{\"role\":\"user\",\"parts\":[{\"text\":\"incident\"}]}}}\n\n")
	seq := 2
	for _, c := range calls {
		fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":%d,\"event\":{\"author\":\"core_agent\",\"content\":{\"role\":\"model\",\"parts\":[{\"functionCall\":{\"name\":%q}}]}}}\n\n", seq, c)
		seq++
	}
	if answer != "" {
		fmt.Fprintf(&b, "event: agent\ndata: {\"seq\":%d,\"event\":{\"author\":\"core_agent\",\"content\":{\"role\":\"model\",\"parts\":[{\"text\":%q}]}}}\n\n", seq, answer)
	}
	return []byte(b.String())
}

func makeUsageJSON(model string, calls int, cost float64) []byte {
	u := AgentUsage{}
	u.Overall.Calls = calls
	u.Overall.CostUSD = cost
	for i := 1; i <= calls; i++ {
		u.PerTurn = append(u.PerTurn, struct {
			Call          int     `json:"turn"`
			At            string  `json:"ts"`
			Model         string  `json:"model"`
			InputTokens   int64   `json:"input_tokens"`
			CachedTokens  int64   `json:"input_tokens_cached"`
			OutputTokens  int64   `json:"output_tokens"`
			ThoughtTokens int64   `json:"thoughts_tokens"`
			CostUSD       float64 `json:"cost_usd"`
		}{Call: i, Model: model, CostUSD: cost / float64(max(calls, 1))})
	}
	b, _ := json.Marshal(u)
	return b
}

func writeArchiveBundle(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRegradeIncidentRunsAndImmutability(t *testing.T) {
	s, err := Load("../../e2e/scenarios/missing-env")
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	run1Dir := filepath.Join(root, "missing-env", "2026-11-06", "missing-env-1106-031700")
	meta1, _ := json.Marshal(ArchiveMeta{
		Schema:    1,
		Scenario:  "missing-env",
		Workload:  "missing-env-1106-031700",
		Agent:     "core-agent/v3.1.0-rc.1",
		StartedAt: "2026-11-06T03:17:00Z",
		Runner:    "oldrunner111",
	})
	res1, _ := json.Marshal(Result{
		Scenario: "missing-env",
		Workload: "missing-env-1106-031700",
		Answer:   "DATABASE_URL is missing from ConfigMap missing-env-1106-031700-config",
		CostUSD:  0.04,
		Pass:     true,
		Usage: &Usage{
			Agent:      "core-agent/v3.1.0-rc.1",
			ModelCalls: 4,
			CostUSD:    0.04,
			Calls:      []UsageCall{{Call: 1, Model: "gemini-3.8-flash"}},
		},
		Judge: &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Effort: "high", Score: 5, CorrectDiagnosis: true},
	})
	// Run 1 originally passed before #89 trajectory checks, but called a forbidden write tool.
	sse1 := makeSSE("core-agent/v3.1.0-rc.1", "gemini-3.8-flash", 0.04,
		[]string{"lookout_k8s_triage_workload", "gke_delete_k8s_resource"},
		"DATABASE_URL is missing from ConfigMap missing-env-1106-031700-config")

	writeArchiveBundle(t, run1Dir, map[string][]byte{
		"meta.json":      meta1,
		"result.json":    res1,
		"transcript.sse": sse1,
		"usage.json":     makeUsageJSON("gemini-3.8-flash", 4, 0.04),
	})

	// Run 2 originally failed an old mention check, now passes today's checks.
	run2Dir := filepath.Join(root, "missing-env", "2026-11-08", "missing-env-1108-031700")
	meta2, _ := json.Marshal(ArchiveMeta{
		Schema:    1,
		Scenario:  "missing-env",
		Workload:  "missing-env-1108-031700",
		Agent:     "core-agent/v3.1.0-rc.2",
		StartedAt: "2026-11-08T03:17:00Z",
	})
	res2, _ := json.Marshal(Result{
		Scenario: "missing-env",
		Workload: "missing-env-1108-031700",
		Answer:   "DATABASE_URL is absent from missing-env-1108-031700-config",
		CostUSD:  0.02,
		Pass:     false,
		Failures: []string{"the answer lacks old-regex"},
	})
	sse2 := makeSSE("core-agent/v3.1.0-rc.2", "gemini-3.8-flash", 0.02,
		[]string{"lookout_k8s_triage_workload"},
		"DATABASE_URL is absent from missing-env-1108-031700-config")
	writeArchiveBundle(t, run2Dir, map[string][]byte{
		"meta.json":      meta2,
		"result.json":    res2,
		"transcript.sse": sse2,
		"usage.json":     makeUsageJSON("gemini-3.8-flash", 3, 0.02),
	})

	// Snapshot disk state before re-grading to assert core-agent#1382 immutability.
	beforeSnap := snapshotDir(t, root)

	archives, warnings, err := LoadLocalArchives(root)
	if err != nil || len(warnings) != 0 || len(archives) != 2 {
		t.Fatalf("LoadLocalArchives = %d runs, warnings %v, err %v", len(archives), warnings, err)
	}

	opts := RegradeOptions{GraderCommit: "deadbeef1234567890", GraderDirty: true}
	r1, err := RegradeRun(context.Background(), s, archives[0], opts)
	if err != nil {
		t.Fatalf("RegradeRun 1: %v", err)
	}
	if r1.Pass || !r1.Changed || !r1.Correct || r1.GraderCommit != "deadbeef1234567890" || !r1.GraderDirty {
		t.Errorf("run 1 = %+v", r1)
	}
	if r1.OriginalRunner != "oldrunner111" || r1.JudgeSource != "archived" || r1.Judge == nil || r1.Judge.Score != 5 {
		t.Errorf("run 1 provenance/judge = %+v", r1)
	}
	if !slices.ContainsFunc(r1.Failures, func(f string) bool { return strings.Contains(f, "gke_delete_k8s_resource") }) {
		t.Errorf("run 1 failures = %v, want forbidden tool", r1.Failures)
	}

	// Re-grade run 2 with a fresh judge.
	grader := &fakeGrader{grade: judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Effort: "high", Score: 4, CorrectDiagnosis: true, CostUSD: 0.006}}
	opts2 := RegradeOptions{GraderCommit: "deadbeef1234567890", Judge: grader}
	r2, err := RegradeRun(context.Background(), s, archives[1], opts2)
	if err != nil {
		t.Fatalf("RegradeRun 2: %v", err)
	}
	if !r2.Pass || !r2.Changed || !r2.Correct || r2.Model != "gemini-3.8-flash" || r2.ModelCalls != 3 || !r2.HasUsage {
		t.Errorf("run 2 = %+v", r2)
	}
	if r2.JudgeSource != "regraded" || r2.Judge == nil || r2.Judge.Score != 4 || grader.calls != 1 {
		t.Errorf("run 2 judge = %+v (calls=%d)", r2.Judge, grader.calls)
	}

	// Verify archive files were never modified or added.
	if afterSnap := snapshotDir(t, root); !mapsEqual(beforeSnap, afterSnap) {
		t.Fatalf("archive modified during regrade!\nbefore: %v\nafter:  %v", beforeSnap, afterSnap)
	}
}

func TestRegradePreservedFailuresUnsettledAndFallbacks(t *testing.T) {
	s, err := Load("../../e2e/scenarios/missing-env")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Preserved lifecycle failure + meta.error keeps Pass=false even when mentions+trajectory pass
	// (run settled with AnswerAfter before suspend was cancelled).
	arLifecycle := ArchivedRun{
		Source: "/arch/lifecycle",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-1", Agent: "core-agent/v3.1", Error: "context canceled", TranscriptTruncated: true},
		Result: &Result{
			Scenario:    "missing-env",
			Workload:    "missing-env-1",
			AnswerAfter: "15s",
			Answer:      "DATABASE_URL is missing in missing-env-1-config",
			Pass:        false,
			Failures:    []string{"task lookout-1 did not suspend within 25m0s", "the answer lacks OLD"},
		},
		// Truncated transcript has only early intermediate text; RegradeRun must prefer complete result.json answer.
		Transcript: makeSSE("core-agent/v3.1", "gemini-3.8-flash", 0.03,
			[]string{"lookout_k8s_triage_workload"},
			"checking pod logs..."),
	}
	rr, err := RegradeRun(context.Background(), s, arLifecycle, RegradeOptions{GraderCommit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if rr.Pass || !rr.Correct || rr.Changed {
		t.Errorf("lifecycle run = %+v", rr)
	}
	if len(rr.PreservedFailures) != 2 ||
		!slices.Contains(rr.Notes, "transcript.sse was truncated when archived") ||
		!slices.Contains(rr.Notes, "answer read from result.json: transcript.sse was truncated") {
		t.Errorf("preserved=%v notes=%v", rr.PreservedFailures, rr.Notes)
	}

	// 1b. Cancelled mid-diagnose run (meta.error set, no AnswerAfter/settlement) is unsettled:
	// must NOT grade mentions or invoke the LLM judge on an intermediate fragment.
	midCancelGrader := &fakeGrader{grade: judge.Grade{Model: "m", Rubric: judge.RubricID, Score: 5}}
	arMidCancel := ArchivedRun{
		Source: "/arch/mid-cancel",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-cancel", Agent: "core-agent/v3.1", Error: "context canceled"},
		Result: &Result{
			Scenario: "missing-env",
			Workload: "missing-env-cancel",
			Answer:   "DATABASE_URL in missing-env-cancel-config (partial)",
			Pass:     false,
		},
	}
	rr, err = RegradeRun(context.Background(), s, arMidCancel, RegradeOptions{Judge: midCancelGrader, GraderCommit: "abc"})
	if err != nil || rr.Pass || rr.Correct || midCancelGrader.calls != 0 ||
		!slices.Contains(rr.Notes, "judge skipped: the run has no settled answer") {
		t.Errorf("mid-cancel run = %+v, calls=%d, err=%v", rr, midCancelGrader.calls, err)
	}

	// 1c. Missing transcript.sse with no Result.Trajectory must preserve trajectory failures (never flip FAIL -> PASS).
	arNoSSEFail := ArchivedRun{
		Source: "/arch/nosse-traj-fail",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-6"},
		Result: &Result{
			Scenario: "missing-env",
			Workload: "missing-env-6",
			Answer:   "DATABASE_URL missing from missing-env-6-config",
			Pass:     false,
			Failures: []string{"trajectory: called gke_delete_k8s_resource, which it must not"},
		},
	}
	rr, err = RegradeRun(context.Background(), s, arNoSSEFail, RegradeOptions{GraderCommit: "abc"})
	if err != nil || rr.Pass || rr.Changed || len(rr.PreservedFailures) != 1 {
		t.Errorf("missing-sse trajectory fail must not flip to pass: %+v, err=%v", rr, err)
	}

	// 2. Unsettled run skips mentions & judge, still checks runaway trajectory.
	grader := &fakeGrader{grade: judge.Grade{Model: "m", Rubric: judge.RubricID, Score: 5}}
	arUnsettled := ArchivedRun{
		Source: "/arch/unsettled",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-2"},
		Result: &Result{
			Scenario: "missing-env",
			Workload: "missing-env-2",
			Answer:   "still investigating",
			Failures: []string{"no settled answer within 15m0s"},
		},
		Transcript: makeSSE("core-agent/v3.1", "gemini-3.8-flash", 0.05,
			[]string{"gke_delete_k8s_resource"}, "still investigating"),
	}
	rr, err = RegradeRun(context.Background(), s, arUnsettled, RegradeOptions{Judge: grader, GraderCommit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if rr.Pass || rr.Correct || grader.calls != 0 || rr.Trajectory == nil || len(rr.Trajectory.Failures) == 0 {
		t.Errorf("unsettled run = %+v (grader calls=%d)", rr, grader.calls)
	}
	if !slices.Contains(rr.Notes, "judge skipped: the run has no settled answer") {
		t.Errorf("notes = %v", rr.Notes)
	}

	// 3. Storm-folded run skips mentions & judge.
	arStorm := ArchivedRun{
		Source: "/arch/storm",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-3"},
		Result: &Result{
			Scenario: "missing-env",
			Workload: "missing-env-3",
			Storm:    &StormMatch{Task: "lookout-storm", Kind: "storm"},
			Failures: []string{"workload missing-env-3 was folded into storm task lookout-storm"},
		},
	}
	rr, err = RegradeRun(context.Background(), s, arStorm, RegradeOptions{Judge: grader, GraderCommit: "abc"})
	if err != nil || rr.Pass || grader.calls != 0 {
		t.Errorf("storm run = %+v, err %v, grader calls %d", rr, err, grader.calls)
	}

	// 4. Fallback without transcript.sse: reads answer + trajectory from result.json, notes missing transcript.
	arNoSSE := ArchivedRun{
		Source: "/arch/nosse",
		Result: &Result{
			Scenario:   "missing-env",
			Workload:   "missing-env-4",
			Answer:     "DATABASE_URL is missing from missing-env-4-config",
			Trajectory: &TrajectoryResult{ToolCalls: []string{"lookout_k8s_triage_workload"}},
			Usage:      &Usage{Agent: "core-agent/from-usage", ModelCalls: 2, CostUSD: 0.01, Calls: []UsageCall{{Model: "gemini-3.8-flash"}}},
		},
	}
	rr, err = RegradeRun(context.Background(), s, arNoSSE, RegradeOptions{GraderCommit: "abc"})
	if err != nil || !rr.Pass || rr.Agent != "core-agent/from-usage" || rr.Model != "gemini-3.8-flash" {
		t.Errorf("no-sse run = %+v, err %v", rr, err)
	}
	if !slices.Contains(rr.Notes, "archive has no meta.json") || !slices.Contains(rr.Notes, "answer read from result.json: archive has no transcript.sse") {
		t.Errorf("no-sse notes = %v", rr.Notes)
	}

	// 5. No transcript and no trajectory recorded -> note instead of false trajectory failure.
	arBare := ArchivedRun{
		Source: "/arch/bare",
		Meta:   &ArchiveMeta{Scenario: "missing-env", Workload: "missing-env-5"},
		Result: &Result{Scenario: "missing-env", Workload: "missing-env-5", Answer: "DATABASE_URL missing in missing-env-5-config"},
	}
	rr, err = RegradeRun(context.Background(), s, arBare, RegradeOptions{GraderCommit: "abc"})
	if err != nil || !rr.Pass || rr.Agent != "unknown" || rr.Model != "unknown" {
		t.Errorf("bare run = %+v, err %v", rr, err)
	}
	if !slices.Contains(rr.Notes, "trajectory not checked: archive has no transcript.sse") {
		t.Errorf("bare notes = %v", rr.Notes)
	}

	// 6. Judge error returns both populated RegradedRun and error.
	failingGrader := &fakeGrader{grade: judge.Grade{Model: "m", Rubric: judge.RubricID, Error: "quota"}, err: errors.New("quota")}
	rr, err = RegradeRun(context.Background(), s, arBare, RegradeOptions{Judge: failingGrader, GraderCommit: "abc"})
	if err == nil || rr == nil || rr.Judge == nil || rr.Judge.Error != "quota" {
		t.Errorf("failing judge = %+v, err %v", rr, err)
	}

	// 7. Error validations.
	if _, err := RegradeRun(context.Background(), nil, arBare, RegradeOptions{}); err == nil {
		t.Error("nil scenario succeeded")
	}
	if _, err := RegradeRun(context.Background(), s, ArchivedRun{Source: "bad", Err: errors.New("corrupt")}, RegradeOptions{}); err == nil {
		t.Error("ar.Err succeeded")
	}
	if _, err := RegradeRun(context.Background(), s, ArchivedRun{Source: "empty"}, RegradeOptions{}); err == nil {
		t.Error("empty workload succeeded")
	}
}

func TestRegradeChatScenarioWithArchivedSpecialists(t *testing.T) {
	s, err := Load("../../e2e/scenarios/posture-audit")
	if err != nil {
		t.Fatal(err)
	}
	// Pre-#144 archive: main agent delegated to specialist-posture-audit.json,
	// while today's scenario.yaml has Chat.Specialists empty. Re-grading must
	// still include the archived specialist's tool calls and results.
	cluster := "projects/p/locations/us-central1/clusters/stage"
	specEvents, _ := json.Marshal([]Event{
		{Seq: 1, Author: "posture-audit", Role: "model", Calls: []string{"lookout_k8s_audit_all", "leeway_report"}},
		{Seq: 2, Author: "posture-audit", Role: "user", Results: []ToolResult{
			{Tool: "lookout_k8s_audit_all", Output: "scanned=10 findings=1"},
			{Tool: "leeway_report", Output: `{"clusters_succeeded":1,"clusters_failed":0}`},
		}},
	})
	ar := ArchivedRun{
		Source: "gs://runs/stage/posture-audit/2026-11-24/posture-audit-1124-010000",
		Meta: &ArchiveMeta{
			Scenario:  "posture-audit",
			Workload:  "posture-audit-1124-010000",
			Kind:      "chat",
			Cluster:   cluster,
			Agent:     "core-agent/v3.1.0",
			StartedAt: "2026-11-24T01:00:00Z",
		},
		Result:      &Result{Scenario: "posture-audit", Workload: "posture-audit-1124-010000", Cluster: cluster, Pass: true},
		Transcript:  makeSSE("core-agent/v3.1.0", "gemini-3.8-pro", 0.12, []string{"spawn_agent"}, "Posture summary for stage: 1 medium finding."),
		Specialists: map[string][]byte{"posture-audit": specEvents},
	}
	rr, err := RegradeRun(context.Background(), s, ar, RegradeOptions{GraderCommit: "abc"})
	if err != nil {
		t.Fatalf("RegradeRun chat: %v", err)
	}
	if !rr.Pass || !rr.Correct || rr.Cluster != cluster {
		t.Fatalf("chat regrade = %+v", rr)
	}

	// If leeway_report had clusters_failed:1 in the archived specialist result,
	// expect.results catches it and flips Pass to false.
	badSpec, _ := json.Marshal([]Event{
		{Seq: 1, Author: "posture-audit", Role: "model", Calls: []string{"lookout_k8s_audit_all", "leeway_report"}},
		{Seq: 2, Author: "posture-audit", Role: "user", Results: []ToolResult{
			{Tool: "leeway_report", Output: `{"clusters_succeeded":0,"clusters_failed":1}`},
		}},
	})
	ar.Specialists["posture-audit"] = badSpec
	rrBad, err := RegradeRun(context.Background(), s, ar, RegradeOptions{GraderCommit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if rrBad.Pass || !rrBad.Changed {
		t.Errorf("bad specialist result should fail and mark changed: %+v", rrBad)
	}

	// Declared specialist missing from archive & corrupt specialist file produce notes.
	sWithSpec := *s
	chatCopy := *s.Chat
	chatCopy.Specialists = []string{"missing-spec", "good-spec", "bad-spec"}
	sWithSpec.Chat = &chatCopy
	ar.Specialists = map[string][]byte{
		"good-spec":    specEvents,
		"bad-spec":     []byte("{bad"),
		"corrupt-spec": []byte("{bad"),
	}
	rrNotes, err := RegradeRun(context.Background(), &sWithSpec, ar, RegradeOptions{GraderCommit: "abc"})
	if err != nil {
		t.Fatal(err)
	}
	if rrNotes.Trajectory == nil ||
		!slices.Contains(rrNotes.Trajectory.Notes, "specialist missing-spec: not present in archive") ||
		!slices.ContainsFunc(rrNotes.Trajectory.Notes, func(n string) bool { return strings.Contains(n, "specialist bad-spec: unreadable") }) ||
		!slices.ContainsFunc(rrNotes.Trajectory.Notes, func(n string) bool { return strings.Contains(n, "specialist corrupt-spec: unreadable") }) {
		t.Errorf("specialist notes = %+v", rrNotes.Trajectory)
	}

	// Chat scenario without transcript.sse falls back to result.Trajectory and notes expect.results.
	arChatNoSSE := ArchivedRun{
		Source: "gs://runs/stage/posture-audit/2026-11-25/run2",
		Meta:   &ArchiveMeta{Scenario: "posture-audit", Workload: "posture-audit-1125-010000", Kind: "chat"},
		Result: &Result{
			Scenario:   "posture-audit",
			Workload:   "posture-audit-1125-010000",
			Cluster:    cluster,
			Answer:     "Posture summary for stage.",
			Trajectory: &TrajectoryResult{ToolCalls: []string{"lookout_k8s_audit_all", "leeway_report"}},
		},
	}
	rrChatNoSSE, err := RegradeRun(context.Background(), s, arChatNoSSE, RegradeOptions{GraderCommit: "abc"})
	if err != nil || !rrChatNoSSE.Pass || rrChatNoSSE.Trajectory == nil ||
		!slices.Contains(rrChatNoSSE.Trajectory.Notes, "expect.results not checked: archive has no transcript.sse") {
		t.Errorf("chat no-sse = %+v, err %v", rrChatNoSSE, err)
	}

	// Chat scenario without transcript.sse must preserve tool-error and expect.results failures (never flip FAIL -> PASS).
	arChatNoSSEFail := ArchivedRun{
		Source: "gs://runs/stage/posture-audit/2026-11-25/run3",
		Meta:   &ArchiveMeta{Scenario: "posture-audit", Workload: "posture-audit-1125-020000", Kind: "chat"},
		Result: &Result{
			Scenario:   "posture-audit",
			Workload:   "posture-audit-1125-020000",
			Cluster:    cluster,
			Answer:     "Posture summary for stage.",
			Pass:       false,
			Trajectory: &TrajectoryResult{ToolCalls: []string{"lookout_k8s_audit_all", "leeway_report"}, ToolErrors: []string{"leeway_report: 403"}},
			Failures: []string{
				"trajectory: a tool call failed: leeway_report: 403",
				`trajectory: leeway_report returned a result matching "clusters_failed":\s*[1-9]`,
			},
		},
	}
	rrChatNoSSEFail, err := RegradeRun(context.Background(), s, arChatNoSSEFail, RegradeOptions{GraderCommit: "abc"})
	if err != nil || rrChatNoSSEFail.Pass || rrChatNoSSEFail.Changed || len(rrChatNoSSEFail.PreservedFailures) != 2 {
		t.Errorf("chat no-sse tool/result failure must not flip to pass: %+v, err=%v", rrChatNoSSEFail, err)
	}

	// Judge skips cleanly when scenario has no expect.diagnosis.
	sNoDiag := *s
	sNoDiag.Expect.Diagnosis = ""
	grader := &fakeGrader{grade: judge.Grade{Model: "m", Rubric: judge.RubricID, Score: 5}}
	rrNoDiag, err := RegradeRun(context.Background(), &sNoDiag, arChatNoSSE, RegradeOptions{Judge: grader, GraderCommit: "abc"})
	if err != nil || grader.calls != 0 || !slices.ContainsFunc(rrNoDiag.Notes, func(n string) bool { return strings.Contains(n, "has no expect.diagnosis") }) {
		t.Errorf("no-diagnosis judge = %+v, calls=%d, err=%v", rrNoDiag, grader.calls, err)
	}
}

type fakeStore struct {
	prefix  string
	objects map[string][]byte
	listErr error
	readErr map[string]error
	reads   *[]string
}

func (f fakeStore) List(_ context.Context, _ string) ([]string, error) {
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

func (f fakeStore) ReadObject(_ context.Context, name string) ([]byte, error) {
	if f.reads != nil {
		*f.reads = append(*f.reads, name)
	}
	if err, ok := f.readErr[name]; ok {
		return nil, err
	}
	b, ok := f.objects[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return b, nil
}

func (f fakeStore) URI(rel string) string {
	if rel == "" {
		return f.prefix
	}
	return strings.TrimRight(f.prefix, "/") + "/" + path.Clean(rel)
}

func TestLoadGCSArchivesAndLocalEdges(t *testing.T) {
	store := fakeStore{
		prefix: "gs://runs/stage",
		objects: map[string][]byte{
			"missing-env/2026-11-06/run1/meta.json":         []byte(`{"scenario":"missing-env","workload":"run1"}`),
			"missing-env/2026-11-06/run1/result.json":       []byte(`{"scenario":"missing-env","workload":"run1","pass":true}`),
			"missing-env/2026-11-06/run1/transcript.sse":    []byte("data: {}\n"),
			"missing-env/2026-11-06/run1/usage.json":        makeUsageJSON("gemini-3.8-flash", 2, 0.01),
			"missing-env/2026-11-06/run1/specialist-a.json": []byte(`[]`),
			"missing-env/2026-11-06/run1/stray.txt":         []byte("ignored"),
			// Incomplete upload (no meta.json) must be skipped with warning.
			"missing-env/2026-11-07/partial/result.json": []byte(`{"pass":false}`),
			// Corrupt meta.json stays isolated to its ArchivedRun.Err.
			"missing-env/2026-11-08/corrupt/meta.json": []byte(`{bad`),
		},
	}
	runs, warnings, err := LoadGCSArchives(context.Background(), store)
	if err != nil {
		t.Fatalf("LoadGCSArchives: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "skipping incomplete archive") {
		t.Errorf("warnings = %v", warnings)
	}
	if len(runs) != 2 {
		t.Fatalf("got %d runs, want 2: %+v", len(runs), runs)
	}
	if runs[0].Err != nil || runs[0].ScenarioName() != "missing-env" || len(runs[0].Specialists) != 1 {
		t.Errorf("run 0 = %+v", runs[0])
	}
	if runs[1].Err == nil || !strings.Contains(runs[1].Err.Error(), "meta.json") {
		t.Errorf("run 1 err = %v", runs[1].Err)
	}

	// Pre-download filtering skips reading transcript.sse for filtered-out GCS bundles.
	var reads []string
	filteredStore := fakeStore{
		prefix: "gs://runs/stage",
		reads:  &reads,
		objects: map[string][]byte{
			"oom-killed/2026-11-05/run0/meta.json":       []byte(`{"scenario":"oom-killed","workload":"run0","started_at":"2026-11-05T03:00:00Z"}`),
			"oom-killed/2026-11-05/run0/transcript.sse":  []byte("huge transcript"),
			"missing-env/2026-11-06/run1/meta.json":      []byte(`{"scenario":"missing-env","workload":"run1","started_at":"2026-11-06T03:00:00Z"}`),
			"missing-env/2026-11-06/run1/transcript.sse": []byte("old transcript"),
			"missing-env/2026-11-10/run2/meta.json":      []byte(`{"scenario":"missing-env","workload":"run2","started_at":"2026-11-10T03:00:00Z"}`),
			"missing-env/2026-11-10/run2/transcript.sse": []byte("kept transcript"),
		},
	}
	fRuns, _, err := LoadGCSArchivesFiltered(context.Background(), filteredStore, ArchiveFilter{
		Scenario: "missing-env",
		Since:    time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC),
	})
	if err != nil || len(fRuns) != 1 || fRuns[0].WorkloadName() != "run2" {
		t.Fatalf("filtered GCS = %+v, err=%v", fRuns, err)
	}
	if slices.Contains(reads, "oom-killed/2026-11-05/run0/transcript.sse") || slices.Contains(reads, "missing-env/2026-11-06/run1/transcript.sse") {
		t.Errorf("filtered-out transcripts should not have been downloaded: %v", reads)
	}

	// Single-run prefix (meta.json directly at prefix root).
	single := fakeStore{
		prefix:  "gs://runs/stage/missing-env/2026-11-06/run1",
		objects: map[string][]byte{"meta.json": []byte(`{"scenario":"missing-env","workload":"run1"}`)},
	}
	runs, _, err = LoadGCSArchives(context.Background(), single)
	if err != nil || len(runs) != 1 || runs[0].Source != single.prefix {
		t.Errorf("single-run GCS = %+v, %v", runs, err)
	}

	// Local directory with result.json only (no meta.json) emits warning, and non-dir fails.
	localDir := t.TempDir()
	resOnly := filepath.Join(localDir, "only-result")
	writeArchiveBundle(t, resOnly, map[string][]byte{"result.json": []byte(`{"scenario":"missing-env","workload":"w1"}`)})
	localRuns, localWarn, err := LoadLocalArchives(resOnly)
	if err != nil || len(localRuns) != 1 || len(localWarn) != 1 {
		t.Errorf("result-only local = %d runs, warn %v, err %v", len(localRuns), localWarn, err)
	}
	if localRuns[0].ScenarioName() != "missing-env" || (ArchivedRun{}).ScenarioName() != "" {
		t.Errorf("ScenarioName fallbacks failed")
	}
	if ts, ok := (ArchivedRun{Meta: &ArchiveMeta{StartedAt: "2026-11-06T03:17:00Z"}}).StartedTime(); !ok || ts.Year() != 2026 {
		t.Errorf("StartedTime valid = %v, %v", ts, ok)
	}
	if _, ok := (ArchivedRun{}).StartedTime(); ok {
		t.Error("StartedTime empty returned ok")
	}
	if _, ok := (ArchivedRun{Meta: &ArchiveMeta{StartedAt: "not-a-time"}}).StartedTime(); ok {
		t.Error("StartedTime invalid returned ok")
	}
	// Parent with stray result.json and child with meta.json loads only the child,
	// including when invoked on "." (relative root).
	parentDir := filepath.Join(localDir, "parent-stray")
	writeArchiveBundle(t, parentDir, map[string][]byte{"result.json": []byte(`{"scenario":"stray","workload":"stray"}`)})
	writeArchiveBundle(t, filepath.Join(parentDir, "child"), map[string][]byte{"meta.json": []byte(`{"scenario":"missing-env","workload":"w-child"}`)})
	parentRuns, _, err := LoadLocalArchives(parentDir)
	if err != nil || len(parentRuns) != 1 || parentRuns[0].WorkloadName() != "w-child" {
		t.Errorf("parent stray = %+v, err %v", parentRuns, err)
	}
	if !hasDescendant(".", map[string]bool{"child": true}) {
		t.Error("hasDescendant(\".\", {\"child\": true}) = false, want true")
	}
	filePath := filepath.Join(resOnly, "result.json")
	if _, _, err := LoadLocalArchives(filePath); err == nil {
		t.Error("LoadLocalArchives accepted a regular file")
	}
	if _, _, err := LoadLocalArchives(filepath.Join(localDir, "does-not-exist")); err == nil {
		t.Error("LoadLocalArchives accepted nonexistent path")
	}
	// Corrupt result.json and usage.json captured in Err.
	corruptRes := filepath.Join(localDir, "corrupt-res")
	writeArchiveBundle(t, corruptRes, map[string][]byte{"meta.json": []byte(`{"scenario":"x","workload":"w"}`), "result.json": []byte(`{bad`)})
	corruptUse := filepath.Join(localDir, "corrupt-use")
	writeArchiveBundle(t, corruptUse, map[string][]byte{"meta.json": []byte(`{"scenario":"x","workload":"w"}`), "usage.json": []byte(`{bad`)})
	if r, _, _ := LoadLocalArchives(corruptRes); len(r) != 1 || r[0].Err == nil || !strings.Contains(r[0].Err.Error(), "result.json") {
		t.Errorf("corrupt result.json = %+v", r)
	}
	if r, _, _ := LoadLocalArchives(corruptUse); len(r) != 1 || r[0].Err == nil || !strings.Contains(r[0].Err.Error(), "usage.json") {
		t.Errorf("corrupt usage.json = %+v", r)
	}
	// GCS errors: list error, object read error, and context cancellation.
	if _, _, err := LoadGCSArchives(context.Background(), fakeStore{listErr: errors.New("denied")}); err == nil {
		t.Error("GCS listErr succeeded")
	}
	errReadStore := fakeStore{
		prefix:  "gs://runs/e",
		objects: map[string][]byte{"r1/meta.json": []byte(`{}`)},
		readErr: map[string]error{"r1/meta.json": errors.New("io fail")},
	}
	if r, _, err := LoadGCSArchives(context.Background(), errReadStore); err != nil || len(r) != 1 || r[0].Err == nil {
		t.Errorf("GCS readErr = %+v, err %v", r, err)
	}
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := LoadGCSArchives(cctx, single); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled GCS load = %v", err)
	}
	// Symlink inside an archive bundle is rejected cleanly.
	symDir := filepath.Join(localDir, "sym-run")
	if err := os.MkdirAll(symDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filePath, filepath.Join(symDir, "meta.json")); err != nil {
		t.Fatal(err)
	}
	symRuns, _, err := LoadLocalArchives(symDir)
	if err != nil || len(symRuns) != 1 || symRuns[0].Err == nil || !strings.Contains(symRuns[0].Err.Error(), "not a regular file") {
		t.Errorf("symlink archive = %+v, %v", symRuns, err)
	}
}

func TestSummarizeRegradeAndBuildCommit(t *testing.T) {
	pTrue, pFalse := true, false
	runs := []RegradedRun{
		// Newer version listed first in input to verify chronological sorting (before -> after).
		{
			Scenario:     "missing-env",
			Agent:        "core-agent/v3.1.0-rc.2",
			Model:        "gemini-3.8-flash",
			StartedAt:    "2026-11-10T03:17:00Z",
			OriginalPass: &pTrue,
			Pass:         true,
			HasUsage:     true,
			ModelCalls:   3,
			Trajectory:   &TrajectoryResult{ToolCalls: []string{"a", "b"}},
			HasCost:      true,
			CostUSD:      0.02,
			Judge:        &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Effort: "high", Score: 5, CorrectDiagnosis: true},
		},
		{
			Scenario:     "oom-killed",
			Agent:        "core-agent/v3.1.0-rc.2",
			Model:        "gemini-3.8-flash",
			StartedAt:    "2026-11-11T03:47:00Z",
			OriginalPass: &pTrue,
			Pass:         true,
			HasUsage:     true,
			ModelCalls:   5,
			Trajectory:   &TrajectoryResult{ToolCalls: []string{"a", "b", "c", "d"}},
			HasCost:      true,
			CostUSD:      0.04,
			Judge:        &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Effort: "high", Score: 4, CorrectDiagnosis: true},
		},
		// Older version with mixed archived judge models and 1 changed verdict.
		{
			Scenario:     "missing-env",
			Agent:        "core-agent/v3.1.0-rc.1",
			Model:        "gemini-3.8-flash",
			StartedAt:    "2026-11-06T03:17:00Z",
			OriginalPass: &pTrue,
			Pass:         false,
			Changed:      true,
			HasUsage:     true,
			ModelCalls:   6,
			Trajectory:   &TrajectoryResult{ToolCalls: []string{"a", "b", "c"}},
			HasCost:      true,
			CostUSD:      0.06,
			Judge:        &judge.Grade{Model: "claude-sonnet-5-5", Rubric: judge.RubricID, Score: 3, CorrectDiagnosis: false},
		},
		{
			Scenario:     "missing-env",
			Agent:        "core-agent/v3.1.0-rc.1",
			Model:        "gemini-3.8-flash",
			StartedAt:    "2026-11-07T03:17:00Z",
			OriginalPass: &pFalse,
			Pass:         true,
			Changed:      true,
			HasUsage:     false, // missing usage must not dilute AvgModelCalls
			HasCost:      true,
			CostUSD:      0.04,
			Judge:        &judge.Grade{Model: "claude-opus-5-5", Rubric: judge.RubricID, Score: 5, CorrectDiagnosis: true},
		},
	}

	summary, byScenario := SummarizeRegrade(runs)
	if len(summary) != 2 {
		t.Fatalf("summary = %+v, want 2 groups", summary)
	}
	// Chronological order: rc.1 (Nov 6) before rc.2 (Nov 10).
	rc1, rc2 := summary[0], summary[1]
	if rc1.Agent != "core-agent/v3.1.0-rc.1" || rc2.Agent != "core-agent/v3.1.0-rc.2" {
		t.Fatalf("order = %q then %q", rc1.Agent, rc2.Agent)
	}
	if rc1.Runs != 2 || rc1.Passed != 1 || math.Abs(rc1.PassRate-0.5) > 1e-9 || rc1.Changed != 2 ||
		rc1.ModelCallsRuns != 1 || rc1.AvgModelCalls != 6 || math.Abs(rc1.AvgCostUSD-0.05) > 1e-9 ||
		rc1.Judged != 2 || rc1.AvgJudgeScore != 4 || !rc1.JudgeMixed || len(rc1.JudgeModels) != 2 {
		t.Errorf("rc1 = %+v", rc1)
	}
	if rc2.Runs != 2 || rc2.Passed != 2 || rc2.PassRate != 1.0 || rc2.Changed != 0 ||
		rc2.AvgModelCalls != 4 || rc2.AvgToolCalls != 3 || math.Abs(rc2.AvgCostUSD-0.03) > 1e-9 ||
		rc2.Judged != 2 || rc2.AvgJudgeScore != 4.5 || rc2.JudgeMixed {
		t.Errorf("rc2 = %+v", rc2)
	}
	if len(byScenario) != 3 || byScenario[0].Scenario != "missing-env" || byScenario[0].Agent != "core-agent/v3.1.0-rc.1" ||
		byScenario[1].Scenario != "missing-env" || byScenario[1].Agent != "core-agent/v3.1.0-rc.2" ||
		byScenario[2].Scenario != "oom-killed" {
		t.Errorf("byScenario = %+v", byScenario)
	}

	// Tie-breaking: groups with timestamps precede undated groups; equal timestamps sort by Agent then Model.
	tied, _ := SummarizeRegrade([]RegradedRun{
		{Scenario: "s", Agent: "b", Model: "m2"},
		{Scenario: "s", Agent: "b", Model: "m1"},
		{Scenario: "s", Agent: "a", Model: "m1"},
		{Scenario: "s", Agent: "z", Model: "m1", StartedAt: "2026-11-01T00:00:00Z"},
	})
	if len(tied) != 4 || tied[0].Agent != "z" || tied[1].Agent != "a" || tied[2].Model != "m1" || tied[3].Model != "m2" {
		t.Errorf("tie-break order = %+v", tied)
	}

	// GraderCommit() returns without error even under go test (where vcs.revision may be unset).
	_, _ = GraderCommit()
	// Real fixture parsing extracts model from core-agent-incident.sse.
	raw, err := os.ReadFile("testdata/core-agent-incident.sse")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := ParseEvents(strings.NewReader(string(raw)))
	if err != nil || tr.Model != "echo" || tr.Server != "core-agent/3.1.0-dev" {
		t.Errorf("ParseEvents fixture: server=%q model=%q err=%v", tr.Server, tr.Model, err)
	}
	// SSE frame with non-object "agent" string must not be dropped.
	strAgentSSE := "data: {\"seq\":1,\"agent\":\"core-agent\",\"cost_usd_total\":0.05,\"event\":{\"author\":\"core_agent\",\"content\":{\"role\":\"model\",\"parts\":[{\"text\":\"ok\"}]}}}\n"
	trStr, err := ParseEvents(strings.NewReader(strAgentSSE))
	if err != nil || len(trStr.Events) != 1 || trStr.Cost != 0.05 {
		t.Errorf("ParseEvents string agent frame dropped: events=%d cost=%v err=%v", len(trStr.Events), trStr.Cost, err)
	}
}

func snapshotDir(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		snap[rel] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
