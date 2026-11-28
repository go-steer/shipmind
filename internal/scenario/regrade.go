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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"github.com/go-steer/shipmind/internal/archive"
	"github.com/go-steer/shipmind/internal/judge"
)

// Compile-time guarantee that *archive.GCS satisfies ArchiveStore.
var _ ArchiveStore = (*archive.GCS)(nil)

// maxArchiveFileBytes bounds any single local file read while loading an
// archived run, matching archive.GCS's default read limit.
const maxArchiveFileBytes = 64 << 20

// GraderCommit returns the shipmind commit the binary was built from (and
// whether the working tree had uncommitted changes) from runnerRevision and
// Go's embedded VCS build info.
func GraderCommit() (commit string, dirty bool) {
	commit = runnerRevision()
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, kv := range bi.Settings {
			if kv.Key == "vcs.modified" {
				dirty = kv.Value == "true"
			}
		}
	}
	return commit, dirty
}

// ArchiveStore is the strictly read-only Cloud Storage surface re-grading uses
// (*archive.GCS satisfies it). It has no write methods so re-grading can never
// modify an archived bundle (core-agent#1382).
type ArchiveStore interface {
	List(ctx context.Context, dir string) ([]string, error)
	ReadObject(ctx context.Context, name string) ([]byte, error)
	URI(rel string) string
}

// ArchiveMeta is the parsed meta.json archived alongside a scenario run (#88).
type ArchiveMeta struct {
	Schema              int    `json:"schema"`
	Scenario            string `json:"scenario"`
	Workload            string `json:"workload"`
	Namespace           string `json:"namespace,omitempty"`
	Kind                string `json:"kind,omitempty"`
	Cluster             string `json:"cluster,omitempty"`
	Task                string `json:"task,omitempty"`
	Session             string `json:"session,omitempty"`
	Agent               string `json:"agent,omitempty"`
	StartedAt           string `json:"started_at,omitempty"`
	FinishedAt          string `json:"finished_at,omitempty"`
	Runner              string `json:"runner,omitempty"`
	TranscriptTruncated bool   `json:"transcript_truncated,omitempty"`
	Error               string `json:"error,omitempty"`
}

// ArchivedRun is an in-memory, read-only snapshot of one archived run bundle.
type ArchivedRun struct {
	Source      string
	Meta        *ArchiveMeta
	Result      *Result
	Transcript  []byte
	Usage       *AgentUsage
	Specialists map[string][]byte
	// Err records a malformed bundle encountered during loading so one corrupt
	// run can be reported without aborting a multi-run batch.
	Err error
}

// ScenarioName returns the archived run's scenario name.
func (a ArchivedRun) ScenarioName() string {
	if a.Meta != nil && a.Meta.Scenario != "" {
		return a.Meta.Scenario
	}
	if a.Result != nil {
		return a.Result.Scenario
	}
	return ""
}

// WorkloadName returns the archived run's workload name.
func (a ArchivedRun) WorkloadName() string {
	if a.Meta != nil && a.Meta.Workload != "" {
		return a.Meta.Workload
	}
	if a.Result != nil {
		return a.Result.Workload
	}
	return ""
}

// ClusterPath returns the archived run's target cluster path (for chat runs).
func (a ArchivedRun) ClusterPath() string {
	if a.Meta != nil && a.Meta.Cluster != "" {
		return a.Meta.Cluster
	}
	if a.Result != nil {
		return a.Result.Cluster
	}
	return ""
}

// StartedAt returns the archived run's RFC3339 start timestamp, if recorded.
func (a ArchivedRun) StartedAt() string {
	if a.Meta != nil {
		return a.Meta.StartedAt
	}
	return ""
}

// StartedTime parses StartedAt into UTC time.
func (a ArchivedRun) StartedTime() (time.Time, bool) {
	raw := strings.TrimSpace(a.StartedAt())
	if raw == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// RegradeOptions configures RegradeRun.
type RegradeOptions struct {
	// Judge, when set, freshly grades every settled answer against the
	// scenario's expect.diagnosis (#90). When nil, archived judge grades (if
	// any) are carried forward read-only for trend reporting.
	Judge Grader
	// GraderCommit and GraderDirty identify the shipmind revision applying
	// today's checks (core-agent#1382 evidence contract).
	GraderCommit string
	GraderDirty  bool
}

// RegradedRun is one archived run's verdict under today's scenario checks.
type RegradedRun struct {
	Source         string `json:"source"`
	Scenario       string `json:"scenario"`
	Workload       string `json:"workload"`
	Cluster        string `json:"cluster,omitempty"`
	StartedAt      string `json:"started_at,omitempty"`
	Agent          string `json:"agent"`
	Model          string `json:"model"`
	OriginalRunner string `json:"original_runner,omitempty"`
	GraderCommit   string `json:"grader_commit"`
	GraderDirty    bool   `json:"grader_dirty,omitempty"`

	OriginalPass *bool    `json:"original_pass,omitempty"`
	Pass         bool     `json:"pass"`
	Changed      bool     `json:"changed"`
	Correct      bool     `json:"correct"`
	Missing      []string `json:"missing,omitempty"`
	Unwanted     []string `json:"unwanted,omitempty"`

	Trajectory *TrajectoryResult `json:"trajectory,omitempty"`
	ModelCalls int               `json:"model_calls,omitempty"`
	HasUsage   bool              `json:"has_usage"`
	CostUSD    float64           `json:"cost_usd"`
	HasCost    bool              `json:"has_cost"`

	Judge       *judge.Grade `json:"judge,omitempty"`
	JudgeSource string       `json:"judge_source,omitempty"`

	PreservedFailures []string `json:"preserved_failures,omitempty"`
	Failures          []string `json:"failures,omitempty"`
	Notes             []string `json:"notes,omitempty"`
}

// TrendGroup aggregates re-graded runs for one (agent, model) — or
// (scenario, agent, model) — slice to show before/after upgrade trends (#91).
type TrendGroup struct {
	Scenario       string   `json:"scenario,omitempty"`
	Agent          string   `json:"agent"`
	Model          string   `json:"model"`
	Runs           int      `json:"runs"`
	Passed         int      `json:"passed"`
	PassRate       float64  `json:"pass_rate"`
	OriginalPassed int      `json:"original_passed,omitempty"`
	Changed        int      `json:"changed"`
	AvgModelCalls  float64  `json:"avg_model_calls,omitempty"`
	ModelCallsRuns int      `json:"model_calls_runs,omitempty"`
	AvgToolCalls   float64  `json:"avg_tool_calls,omitempty"`
	ToolCallsRuns  int      `json:"tool_calls_runs,omitempty"`
	AvgCostUSD     float64  `json:"avg_cost_usd,omitempty"`
	TotalCostUSD   float64  `json:"total_cost_usd,omitempty"`
	CostRuns       int      `json:"cost_runs,omitempty"`
	AvgJudgeScore  float64  `json:"avg_judge_score,omitempty"`
	Judged         int      `json:"judged,omitempty"`
	JudgeCorrect   int      `json:"judge_correct,omitempty"`
	JudgeModels    []string `json:"judge_models,omitempty"`
	JudgeMixed     bool     `json:"judge_mixed,omitempty"`
	FirstRun       string   `json:"first_run,omitempty"`
	LastRun        string   `json:"last_run,omitempty"`
}

// RegradeReport is the complete JSON output of `shipmind scenario regrade`,
// recording the grader commit alongside the trend summary and per-run grades.
type RegradeReport struct {
	Schema       int           `json:"schema"`
	GradedAt     string        `json:"graded_at"`
	GraderCommit string        `json:"grader_commit"`
	GraderDirty  bool          `json:"grader_dirty,omitempty"`
	ScenariosDir string        `json:"scenarios_dir,omitempty"`
	JudgeModel   string        `json:"judge_model,omitempty"`
	JudgeEffort  string        `json:"judge_effort,omitempty"`
	JudgeRubric  string        `json:"judge_rubric,omitempty"`
	Sources      []string      `json:"sources"`
	Summary      []TrendGroup  `json:"summary"`
	ByScenario   []TrendGroup  `json:"by_scenario,omitempty"`
	Runs         []RegradedRun `json:"runs"`
}

// ArchiveFilter restricts which archived runs are loaded. Applied to meta.json
// before fetching larger artifacts (such as transcript.sse) so filtered GCS
// scans avoid downloading unrelated transcripts.
type ArchiveFilter struct {
	Scenario string
	Since    time.Time
}

func (f ArchiveFilter) isEmpty() bool {
	return f.Scenario == "" && f.Since.IsZero()
}

func (f ArchiveFilter) matchMeta(m *ArchiveMeta) bool {
	if f.Scenario != "" && m.Scenario != f.Scenario {
		return false
	}
	if !f.Since.IsZero() {
		ts, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(m.StartedAt))
		if err != nil || ts.UTC().Before(f.Since) {
			return false
		}
	}
	return true
}

// LoadLocalArchives discovers and reads archived run bundles under root without
// modifying anything on disk. Directories containing meta.json are loaded as
// completed bundles; directories containing result.json with no meta.json in
// them or below them are also loaded with a warning.
func LoadLocalArchives(root string) ([]ArchivedRun, []string, error) {
	return LoadLocalArchivesFiltered(root, ArchiveFilter{})
}

// LoadLocalArchivesFiltered is LoadLocalArchives with pre-load meta.json
// filtering so filtered-out bundles skip reading transcript.sse and usage.json.
func LoadLocalArchivesFiltered(root string, filter ArchiveFilter) ([]ArchivedRun, []string, error) {
	clean := filepath.Clean(root)
	info, err := os.Stat(clean)
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("%s: want an archive directory or gs:// prefix", root)
	}
	withMeta := map[string]bool{}
	withResult := map[string]bool{}
	err = filepath.WalkDir(clean, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "meta.json":
			withMeta[filepath.Dir(p)] = true
		case "result.json":
			withResult[filepath.Dir(p)] = true
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	selected := map[string]bool{}
	for d := range withMeta {
		selected[d] = true
	}
	for d := range withResult {
		if selected[d] || hasDescendant(d, withMeta) {
			continue
		}
		selected[d] = true
	}
	dirs := slices.Sorted(maps.Keys(selected))
	var runs []ArchivedRun
	var warnings []string
	for _, d := range dirs {
		ar, matched := loadLocalBundle(d, filter)
		if !matched {
			continue
		}
		if ar.Meta == nil && ar.Err == nil {
			warnings = append(warnings, fmt.Sprintf("%s: no meta.json (loaded from result.json)", d))
		}
		runs = append(runs, ar)
	}
	return runs, warnings, nil
}

func hasDescendant(dir string, candidates map[string]bool) bool {
	for c := range candidates {
		rel, err := filepath.Rel(dir, c)
		if err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func loadLocalBundle(dir string, filter ArchiveFilter) (ArchivedRun, bool) {
	ar := ArchivedRun{Source: dir}
	entries, err := os.ReadDir(dir)
	if err != nil {
		ar.Err = err
		return ar, true
	}
	var names []string
	hasMeta := false
	for _, e := range entries {
		name := e.Name()
		if !isArchiveFile(name) {
			continue
		}
		if name == "meta.json" {
			hasMeta = true
		}
		names = append(names, name)
	}
	files := map[string][]byte{}
	if hasMeta {
		b, err := readLocalFile(filepath.Join(dir, "meta.json"), maxArchiveFileBytes)
		if err != nil {
			ar.Err = fmt.Errorf("%s/meta.json: %w", dir, err)
			return ar, true
		}
		var m ArchiveMeta
		if err := json.Unmarshal(b, &m); err != nil {
			ar.Err = fmt.Errorf("%s: meta.json: %w", ar.Source, err)
			return ar, true
		}
		ar.Meta = &m
		if !filter.isEmpty() && !filter.matchMeta(&m) {
			return ar, false
		}
	}
	for _, name := range names {
		if name == "meta.json" {
			continue
		}
		b, err := readLocalFile(filepath.Join(dir, name), maxArchiveFileBytes)
		if err != nil {
			ar.Err = fmt.Errorf("%s/%s: %w", dir, name, err)
			return ar, true
		}
		files[name] = b
	}
	populateArchivedRun(&ar, files)
	if !hasMeta && ar.Err == nil && !filter.isEmpty() {
		if filter.Scenario != "" && ar.ScenarioName() != filter.Scenario {
			return ar, false
		}
		if !filter.Since.IsZero() {
			return ar, false
		}
	}
	return ar, true
}

func readLocalFile(p string, limit int64) ([]byte, error) {
	info, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file")
	}
	f, err := os.Open(p) //nolint:gosec // read-only path discovered under operator's archive root
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("file exceeds %d-byte read limit", limit)
	}
	return b, nil
}

// LoadGCSArchives discovers and reads completed archived run bundles under
// store using strictly read-only operations. Because archive.GCS writes
// meta.json last as the completion marker, prefixes containing archive files
// without meta.json are skipped with a warning.
func LoadGCSArchives(ctx context.Context, store ArchiveStore) ([]ArchivedRun, []string, error) {
	return LoadGCSArchivesFiltered(ctx, store, ArchiveFilter{})
}

// LoadGCSArchivesFiltered is LoadGCSArchives with pre-download meta.json
// filtering: meta.json is fetched first so excluded runs never download
// transcript.sse, result.json, usage.json, or specialist logs.
func LoadGCSArchivesFiltered(ctx context.Context, store ArchiveStore, filter ArchiveFilter) ([]ArchivedRun, []string, error) {
	names, err := store.List(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	byDir := map[string][]string{}
	for _, name := range names {
		dir := path.Dir(name)
		if dir == "." {
			dir = ""
		}
		base := path.Base(name)
		if isArchiveFile(base) {
			byDir[dir] = append(byDir[dir], base)
		}
	}
	dirs := slices.Sorted(maps.Keys(byDir))
	var runs []ArchivedRun
	var warnings []string
	for _, dir := range dirs {
		if err := ctx.Err(); err != nil {
			return nil, warnings, err
		}
		bases := byDir[dir]
		if !slices.Contains(bases, "meta.json") {
			warnings = append(warnings, fmt.Sprintf("skipping incomplete archive %s: no meta.json", store.URI(dir)))
			continue
		}
		ar, matched, ferr := loadGCSBundle(ctx, store, dir, bases, filter)
		if ferr != nil {
			return nil, warnings, ferr
		}
		if matched {
			runs = append(runs, ar)
		}
	}
	return runs, warnings, nil
}

func loadGCSBundle(ctx context.Context, store ArchiveStore, dir string, bases []string, filter ArchiveFilter) (ArchivedRun, bool, error) {
	ar := ArchivedRun{Source: store.URI(dir)}
	readObj := func(base string) ([]byte, error) {
		rel := base
		if dir != "" {
			rel = path.Join(dir, base)
		}
		return store.ReadObject(ctx, rel)
	}
	metaBytes, err := readObj("meta.json")
	if err != nil {
		if ctx.Err() != nil {
			return ar, false, ctx.Err()
		}
		ar.Err = err
		return ar, true, nil
	}
	var m ArchiveMeta
	if err := json.Unmarshal(metaBytes, &m); err != nil {
		ar.Err = fmt.Errorf("%s: meta.json: %w", ar.Source, err)
		return ar, true, nil
	}
	ar.Meta = &m
	if !filter.isEmpty() && !filter.matchMeta(&m) {
		return ar, false, nil
	}
	files := map[string][]byte{}
	for _, base := range bases {
		if base == "meta.json" {
			continue
		}
		b, err := readObj(base)
		if err != nil {
			if ctx.Err() != nil {
				return ar, false, ctx.Err()
			}
			ar.Err = err
			return ar, true, nil
		}
		files[base] = b
	}
	populateArchivedRun(&ar, files)
	return ar, true, nil
}

func isArchiveFile(base string) bool {
	switch base {
	case "meta.json", "result.json", "transcript.sse", "usage.json":
		return true
	}
	return strings.HasPrefix(base, "specialist-") && strings.HasSuffix(base, ".json")
}

func populateArchivedRun(ar *ArchivedRun, files map[string][]byte) {
	if b, ok := files["meta.json"]; ok {
		var m ArchiveMeta
		if err := json.Unmarshal(b, &m); err != nil {
			ar.Err = fmt.Errorf("%s: meta.json: %w", ar.Source, err)
			return
		}
		ar.Meta = &m
	}
	if b, ok := files["result.json"]; ok {
		var r Result
		if err := json.Unmarshal(b, &r); err != nil {
			ar.Err = fmt.Errorf("%s: result.json: %w", ar.Source, err)
			return
		}
		ar.Result = &r
	}
	if b, ok := files["usage.json"]; ok {
		var u AgentUsage
		if err := json.Unmarshal(b, &u); err != nil {
			ar.Err = fmt.Errorf("%s: usage.json: %w", ar.Source, err)
			return
		}
		ar.Usage = &u
	}
	if b, ok := files["transcript.sse"]; ok {
		ar.Transcript = b
	}
	for name, b := range files {
		if sp, ok := strings.CutPrefix(name, "specialist-"); ok {
			if sp, ok = strings.CutSuffix(sp, ".json"); ok && sp != "" {
				if ar.Specialists == nil {
					ar.Specialists = map[string][]byte{}
				}
				ar.Specialists[sp] = b
			}
		}
	}
}

// RegradeRun applies today's scenario checks (mentions, absent, trajectory,
// tool errors, results, and optionally the LLM judge) to one read-only
// ArchivedRun using the exact same grading functions as Run and RunChat (#SM-5).
// The archived bundle is never modified. If opts.Judge is set and a judge API
// call fails, RegradeRun returns the populated RegradedRun (with Judge.Error)
// alongside the judge error.
func RegradeRun(ctx context.Context, s *Scenario, ar ArchivedRun, opts RegradeOptions) (*RegradedRun, error) {
	if ar.Err != nil {
		return nil, ar.Err
	}
	if s == nil {
		return nil, fmt.Errorf("%s: scenario is nil", ar.Source)
	}
	workload := ar.WorkloadName()
	if workload == "" {
		return nil, fmt.Errorf("%s: archive has no workload field", ar.Source)
	}
	cluster := ar.ClusterPath()
	gradedScenario := s
	if s.Chat != nil && cluster != "" {
		gradedScenario = s.ForCluster(cluster)
	}
	var tr *Transcript
	if len(ar.Transcript) > 0 {
		var err error
		if tr, err = ParseEvents(bytes.NewReader(ar.Transcript)); err != nil {
			return nil, fmt.Errorf("%s: transcript.sse: %w", ar.Source, err)
		}
	}
	agent := resolveAgent(ar, tr)
	usage := resolveUsage(ar, agent)
	model := resolveModel(ar, tr)
	modelCalls, hasUsage := -1, false
	if usage != nil {
		modelCalls, hasUsage = usage.ModelCalls, true
	}
	costUSD, hasCost := resolveCost(ar, usage, tr)

	out := &RegradedRun{
		Source:       ar.Source,
		Scenario:     s.Name,
		Workload:     workload,
		Cluster:      cluster,
		StartedAt:    ar.StartedAt(),
		Agent:        agent,
		Model:        model,
		GraderCommit: opts.GraderCommit,
		GraderDirty:  opts.GraderDirty,
		ModelCalls:   max(modelCalls, 0),
		HasUsage:     hasUsage,
		CostUSD:      costUSD,
		HasCost:      hasCost,
	}
	if ar.Meta != nil {
		out.OriginalRunner = ar.Meta.Runner
		if ar.Meta.TranscriptTruncated {
			out.Notes = append(out.Notes, "transcript.sse was truncated when archived")
		}
	} else {
		out.Notes = append(out.Notes, "archive has no meta.json")
	}
	if ar.Result != nil {
		orig := ar.Result.Pass
		out.OriginalPass = &orig
	}

	preserved := preservedFailures(ar.Result, ar.Meta, tr)
	out.PreservedFailures = preserved

	answer, answerNote := resolveAnswer(ar, tr)
	if answerNote != "" {
		out.Notes = append(out.Notes, answerNote)
	}
	unsettled := isUnsettledRun(ar.Result, ar.Meta, preserved, answer)
	if !unsettled {
		missing, unwanted, ansFailures, err := gradedScenario.GradeAnswer(answer, workload)
		if err != nil {
			return nil, fmt.Errorf("%s: grading answer: %w", ar.Source, err)
		}
		out.Missing, out.Unwanted = missing, unwanted
		out.Correct = len(ansFailures) == 0
		out.Failures = append(out.Failures, ansFailures...)
	} else if len(preserved) == 0 {
		out.Failures = append(out.Failures, NoSettledAnswer)
	}

	regradeTrajectory(gradedScenario, ar, tr, modelCalls, workload, out)
	out.Failures = append(out.Failures, preserved...)
	out.Pass = len(out.Failures) == 0
	if out.OriginalPass != nil {
		out.Changed = out.Pass != *out.OriginalPass
	}

	judgeErr := regradeJudge(ctx, gradedScenario, ar, answer, workload, unsettled, opts.Judge, out)
	return out, judgeErr
}

func regradeTrajectory(s *Scenario, ar ArchivedRun, tr *Transcript, modelCalls int, workload string, out *RegradedRun) {
	if tr != nil {
		specialists, specNotes := archivedSpecialists(s, ar.Specialists)
		path := s.GradeTrajectory(tr, specialists, specNotes, modelCalls, workload)
		if path != nil {
			out.Trajectory = path
			for _, f := range path.Failures {
				out.Failures = append(out.Failures, "trajectory: "+f)
			}
		}
		return
	}
	if ar.Result != nil && ar.Result.Trajectory != nil && s.Expect.Trajectory != nil {
		path := &TrajectoryResult{
			ToolCalls:  append([]string(nil), ar.Result.Trajectory.ToolCalls...),
			ModelCalls: max(modelCalls, 0),
		}
		path.Failures, path.Notes = s.Expect.Trajectory.Check(path.ToolCalls, modelCalls)
		path.Notes = append(path.Notes, "trajectory graded from result.json: archive has no transcript.sse")
		if s.Chat != nil && len(s.Expect.Results) > 0 {
			path.Notes = append(path.Notes, "expect.results not checked: archive has no transcript.sse")
		}
		out.Trajectory = path
		for _, f := range path.Failures {
			out.Failures = append(out.Failures, "trajectory: "+f)
		}
		return
	}
	if s.Expect.Trajectory != nil {
		out.Notes = append(out.Notes, "trajectory not checked: archive has no transcript.sse")
	}
}

func archivedSpecialists(s *Scenario, raw map[string][]byte) ([]*Transcript, []string) {
	if s.Chat == nil {
		return nil, nil
	}
	var transcripts []*Transcript
	var notes []string
	seen := map[string]bool{}
	for _, sp := range s.Chat.Specialists {
		seen[sp] = true
		b, ok := raw[sp]
		if !ok {
			notes = append(notes, fmt.Sprintf("specialist %s: not present in archive", sp))
			continue
		}
		st, err := ParseSpecialistEvents(b)
		if err != nil {
			notes = append(notes, fmt.Sprintf("specialist %s: unreadable archive: %v", sp, err))
			continue
		}
		transcripts = append(transcripts, st)
	}
	// Include any archived specialist files from older runs before a specialist
	// was folded into the main agent (#144) so pre-upgrade runs remain comparable.
	for _, sp := range slices.Sorted(maps.Keys(raw)) {
		if seen[sp] {
			continue
		}
		st, err := ParseSpecialistEvents(raw[sp])
		if err != nil {
			notes = append(notes, fmt.Sprintf("specialist %s: unreadable archive: %v", sp, err))
			continue
		}
		transcripts = append(transcripts, st)
	}
	return transcripts, notes
}

func regradeJudge(ctx context.Context, s *Scenario, ar ArchivedRun, answer, workload string, unsettled bool, grader Grader, out *RegradedRun) error {
	if grader == nil {
		if ar.Result != nil && ar.Result.Judge != nil {
			cp := *ar.Result.Judge
			out.Judge = &cp
			out.JudgeSource = "archived"
		}
		return nil
	}
	if unsettled {
		out.Notes = append(out.Notes, "judge skipped: the run has no settled answer")
		return nil
	}
	expected, err := s.Diagnosis(workload)
	if err != nil {
		return fmt.Errorf("%s: expect.diagnosis: %w", ar.Source, err)
	}
	if expected == "" {
		out.Notes = append(out.Notes, fmt.Sprintf("judge skipped: scenario %s has no expect.diagnosis", s.Name))
		return nil
	}
	jctx, cancel := context.WithTimeout(ctx, judgeTimeout)
	defer cancel()
	g, err := grader.Grade(jctx, expected, answer)
	out.Judge = &g
	out.JudgeSource = "regraded"
	return err
}

func resolveAgent(ar ArchivedRun, tr *Transcript) string {
	if ar.Meta != nil && strings.TrimSpace(ar.Meta.Agent) != "" {
		return strings.TrimSpace(ar.Meta.Agent)
	}
	if ar.Result != nil && ar.Result.Usage != nil && strings.TrimSpace(ar.Result.Usage.Agent) != "" {
		return strings.TrimSpace(ar.Result.Usage.Agent)
	}
	if tr != nil && strings.TrimSpace(tr.Server) != "" {
		return strings.TrimSpace(tr.Server)
	}
	return "unknown"
}

func resolveUsage(ar ArchivedRun, agent string) *Usage {
	if ar.Result != nil && ar.Result.Usage != nil {
		return ar.Result.Usage
	}
	if ar.Usage != nil {
		return ar.Usage.Normalize(agent, time.Time{})
	}
	return nil
}

func resolveModel(ar ArchivedRun, tr *Transcript) string {
	seen := map[string]bool{}
	if ar.Result != nil && ar.Result.Usage != nil {
		for _, c := range ar.Result.Usage.Calls {
			if m := strings.TrimSpace(c.Model); m != "" {
				seen[m] = true
			}
		}
	}
	if len(seen) == 0 && ar.Usage != nil {
		for _, c := range ar.Usage.PerTurn {
			if m := strings.TrimSpace(c.Model); m != "" {
				seen[m] = true
			}
		}
	}
	if len(seen) == 0 && tr != nil {
		if m := strings.TrimSpace(tr.Model); m != "" {
			seen[m] = true
		}
	}
	if len(seen) == 0 {
		return "unknown"
	}
	return strings.Join(slices.Sorted(maps.Keys(seen)), ",")
}

func resolveCost(ar ArchivedRun, usage *Usage, tr *Transcript) (float64, bool) {
	if ar.Result != nil && ar.Result.CostUSD > 0 {
		return ar.Result.CostUSD, true
	}
	if usage != nil && (usage.CostUSD > 0 || usage.ModelCalls > 0) {
		return usage.CostUSD, true
	}
	if tr != nil && tr.Cost > 0 {
		return tr.Cost, true
	}
	if ar.Result != nil && ar.Result.Usage != nil {
		return ar.Result.Usage.CostUSD, true
	}
	return 0, false
}

func resolveAnswer(ar ArchivedRun, tr *Transcript) (answer, note string) {
	if ar.Meta != nil && ar.Meta.TranscriptTruncated && ar.Result != nil && strings.TrimSpace(ar.Result.Answer) != "" {
		return ar.Result.Answer, "answer read from result.json: transcript.sse was truncated"
	}
	if tr != nil {
		if ans, _ := tr.Answer(); strings.TrimSpace(ans) != "" {
			return ans, ""
		}
	}
	if ar.Result != nil && strings.TrimSpace(ar.Result.Answer) != "" {
		if tr == nil {
			return ar.Result.Answer, "answer read from result.json: archive has no transcript.sse"
		}
		return ar.Result.Answer, ""
	}
	return "", ""
}

// isTrajectoryCheckFailure reports whether f is one of the four failure formats
// emitted by Trajectory.Check (which can be re-evaluated from ToolCalls +
// ModelCalls alone even when transcript.sse is absent).
func isTrajectoryCheckFailure(f string) bool {
	body, ok := strings.CutPrefix(f, "trajectory: ")
	if !ok {
		return false
	}
	return strings.HasPrefix(body, "never called ") ||
		(strings.HasPrefix(body, "called ") && strings.HasSuffix(body, ", which it must not")) ||
		strings.Contains(body, " tool calls, more than ") ||
		strings.Contains(body, " model calls, more than ")
}

func isRegradableFailure(f string, res *Result, tr *Transcript) bool {
	if strings.HasPrefix(f, "the answer lacks ") || strings.HasPrefix(f, "the answer says ") {
		return true
	}
	if !strings.HasPrefix(f, "trajectory: ") {
		return false
	}
	if tr != nil {
		return true
	}
	// Without transcript.sse, only Trajectory.Check failures can be re-evaluated
	// (when result.json recorded Trajectory.ToolCalls). Chat tool-error and
	// expect.results failures, or any trajectory failure with no recorded calls,
	// cannot be re-verified offline and must be preserved.
	return res != nil && res.Trajectory != nil && isTrajectoryCheckFailure(f)
}

func preservedFailures(res *Result, meta *ArchiveMeta, tr *Transcript) []string {
	var out []string
	if res != nil {
		for _, f := range res.Failures {
			if !isRegradableFailure(f, res, tr) {
				out = append(out, f)
			}
		}
	}
	if meta != nil && strings.TrimSpace(meta.Error) != "" {
		msg := "run error: " + strings.TrimSpace(meta.Error)
		if !slices.Contains(out, msg) {
			out = append(out, msg)
		}
	}
	return out
}

func isUnsettledRun(res *Result, meta *ArchiveMeta, preserved []string, answer string) bool {
	if res != nil && res.Storm != nil {
		return true
	}
	if slices.ContainsFunc(preserved, func(f string) bool { return strings.HasPrefix(f, NoSettledAnswer) }) {
		return true
	}
	if meta != nil && strings.TrimSpace(meta.Error) != "" {
		settled := res != nil && (res.AnswerAfter != "" || res.Correct || len(res.Missing) > 0 || len(res.Unwanted) > 0 || res.Trajectory != nil)
		if !settled {
			return true
		}
	}
	return strings.TrimSpace(answer) == ""
}

// SummarizeRegrade groups runs by (agent, model) for overall trend reporting
// and by (scenario, agent, model) for per-scenario breakdowns, ordered
// chronologically by each group's earliest run so upgrades read before -> after.
func SummarizeRegrade(runs []RegradedRun) (summary, byScenario []TrendGroup) {
	return aggregateTrends(runs, false), aggregateTrends(runs, true)
}

type trendKey struct {
	scenario, agent, model string
}

type trendAcc struct {
	group      TrendGroup
	modelCalls int
	toolCalls  int
	judgeScore int
	judgeSet   map[string]bool
	firstTime  time.Time
	lastTime   time.Time
}

func aggregateTrends(runs []RegradedRun, includeScenario bool) []TrendGroup {
	accs := map[trendKey]*trendAcc{}
	for _, r := range runs {
		k := trendKey{agent: r.Agent, model: r.Model}
		if includeScenario {
			k.scenario = r.Scenario
		}
		acc := accs[k]
		if acc == nil {
			acc = &trendAcc{
				group:    TrendGroup{Scenario: k.scenario, Agent: k.agent, Model: k.model},
				judgeSet: map[string]bool{},
			}
			accs[k] = acc
		}
		acc.add(r)
	}
	list := make([]*trendAcc, 0, len(accs))
	for _, acc := range accs {
		acc.finalize()
		list = append(list, acc)
	}
	slices.SortFunc(list, func(a, b *trendAcc) int {
		if c := strings.Compare(a.group.Scenario, b.group.Scenario); c != 0 {
			return c
		}
		switch {
		case !a.firstTime.IsZero() && !b.firstTime.IsZero():
			if !a.firstTime.Equal(b.firstTime) {
				if a.firstTime.Before(b.firstTime) {
					return -1
				}
				return 1
			}
		case !a.firstTime.IsZero():
			return -1
		case !b.firstTime.IsZero():
			return 1
		}
		if c := strings.Compare(a.group.Agent, b.group.Agent); c != 0 {
			return c
		}
		return strings.Compare(a.group.Model, b.group.Model)
	})
	out := make([]TrendGroup, len(list))
	for i, acc := range list {
		out[i] = acc.group
	}
	return out
}

func (a *trendAcc) add(r RegradedRun) {
	a.group.Runs++
	if r.Pass {
		a.group.Passed++
	}
	if r.OriginalPass != nil && *r.OriginalPass {
		a.group.OriginalPassed++
	}
	if r.Changed {
		a.group.Changed++
	}
	if r.HasUsage {
		a.modelCalls += r.ModelCalls
		a.group.ModelCallsRuns++
	}
	if r.Trajectory != nil {
		a.toolCalls += len(r.Trajectory.ToolCalls)
		a.group.ToolCallsRuns++
	}
	if r.HasCost {
		a.group.TotalCostUSD += r.CostUSD
		a.group.CostRuns++
	}
	if r.Judge != nil && r.Judge.Score > 0 && r.Judge.Error == "" {
		a.judgeScore += r.Judge.Score
		a.group.Judged++
		if r.Judge.CorrectDiagnosis {
			a.group.JudgeCorrect++
		}
		a.judgeSet[judgeSignature(*r.Judge)] = true
	}
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(r.StartedAt)); err == nil {
		t = t.UTC()
		if a.firstTime.IsZero() || t.Before(a.firstTime) {
			a.firstTime = t
		}
		if a.lastTime.IsZero() || t.After(a.lastTime) {
			a.lastTime = t
		}
	}
}

func (a *trendAcc) finalize() {
	if a.group.Runs > 0 {
		a.group.PassRate = float64(a.group.Passed) / float64(a.group.Runs)
	}
	if a.group.ModelCallsRuns > 0 {
		a.group.AvgModelCalls = float64(a.modelCalls) / float64(a.group.ModelCallsRuns)
	}
	if a.group.ToolCallsRuns > 0 {
		a.group.AvgToolCalls = float64(a.toolCalls) / float64(a.group.ToolCallsRuns)
	}
	if a.group.CostRuns > 0 {
		a.group.AvgCostUSD = a.group.TotalCostUSD / float64(a.group.CostRuns)
	}
	if a.group.Judged > 0 {
		a.group.AvgJudgeScore = float64(a.judgeScore) / float64(a.group.Judged)
		a.group.JudgeModels = slices.Sorted(maps.Keys(a.judgeSet))
		a.group.JudgeMixed = len(a.group.JudgeModels) > 1
	}
	if !a.firstTime.IsZero() {
		a.group.FirstRun = a.firstTime.Format(time.RFC3339)
		a.group.LastRun = a.lastTime.Format(time.RFC3339)
	}
}

func judgeSignature(g judge.Grade) string {
	sig := g.Model
	if g.Rubric != "" {
		sig += "@" + g.Rubric
	}
	if g.Effort != "" {
		sig += " (" + g.Effort + ")"
	}
	return sig
}
