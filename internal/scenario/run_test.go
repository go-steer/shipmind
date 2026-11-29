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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/go-steer/shipmind/internal/judge"
)

var t0 = time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)

// world fakes the cluster, ax and the agent on a virtual clock: after
// incidentAt the incident task exists; after answerAt the agent has
// answered; once the workload is removed, the task suspends after
// suspendAfter.
type world struct {
	now          time.Time
	scenario     *Scenario
	name         string
	applied      []string
	deleted      []string
	tasksGone    []string
	incidentAt   time.Duration
	answerAt     time.Duration
	answer       string
	suspendAfter time.Duration
	removedAt    time.Time
	wokeStatus   string
	wokeEvents   int
	failApply    bool
	neverIdle    bool
	ops          []string
	leftover     bool
	axFlaky      int
	swept        []string
	onCleanup    func()
	failTasks    bool
	failDelete   bool
	failUsage    bool
	// calls are the agent's tool calls before its answer (nil: a read of
	// the pod and its logs).
	calls []string
	// A worker drain (#105): drainedAt is when the worker pod was deleted;
	// drainAfter later ax writes AutoSuspended with drainReason (never if
	// drainAfter < 0) and the task is Suspended until drainWake later, when
	// a request wakes it again (0: stays suspended).
	drainedAt   time.Time
	drainAfter  time.Duration
	drainWake   time.Duration
	drainReason string
	drainedPods []string
	// staleReason: AutoSuspended still says True with this reason, written
	// before the run (an earlier idle suspend, or an earlier drain).
	staleReason string
	// sharedWorker: another task, sb-triage-1, is on the incident task's
	// worker; neighbour is what happens to it after the drain: "drained",
	// "reverted", "idle" (idle-suspended at the same moment), "resumed"
	// (woken on another worker before a poll saw it suspended), "stuck"
	// (resumed but still on the drained worker), "failed", "gone" or ""
	// (nothing). secondDrained adds sb-triage-2, drained.
	sharedWorker  bool
	neighbour     string
	secondDrained bool
	// ownFailed: the incident task goes Failed after the drain.
	ownFailed bool
	// neverPlaced: the incident task never shows a worker.
	neverPlaced bool
	// deleteRefused: deleting the worker pod fails.
	deleteRefused bool
	// Storm correlation (#132):
	//   - stormNewAt >= 0: a brand-new storm task lookout-3333333333333333
	//     appears at stormNewAt containing w.name in representative_incidents
	//     (optionally carrying stormMemberSession as session_id).
	//   - stormAttachAt >= 0: the pre-existing Running storm task
	//     lookout-2222222222222222 receives a kind=storm.member for w.name
	//     at stormAttachAt.
	//   - bootingUntil > 0: lookout-0123456789abcdef returns a booting error
	//     from Sessions until bootingUntil.
	//   - wakeOnProbe: realistically transitions lookout-00000000000000aa from
	//     Suspended to Running whenever Sessions is called on it.
	//   - extraRunningOld: adds an unrelated pre-existing Running incident task
	//     lookout-4444444444444444 to verify per-run skip caching.
	//   - failedNewTask: adds a brand-new Failed task lookout-5555555555555555
	//     after Apply to verify Failed tasks never block fail-fast storm detection.
	//   - unrelatedNewAt >= 0: adds a brand-new unrelated incident task
	//     lookout-6666666666666666 (which suspends after 1m) to verify it is
	//     classified once and never re-probed or re-woken.
	//   - probedAfterApply records tasks passed to Sessions after Apply.
	stormNewAt         time.Duration
	stormAttachAt      time.Duration
	stormMemberSession string
	bootingUntil       time.Duration
	wakeOnProbe        bool
	oldWoken           bool
	extraRunningOld    bool
	failedNewTask      bool
	unrelatedNewAt     time.Duration
	probedAfterApply   map[string]int
}

// drainSuspended reports whether the drain has suspended the task (and no
// request has woken it since).
func (w *world) drainSuspended() bool {
	if w.drainedAt.IsZero() || w.drainAfter < 0 {
		return false
	}
	at := w.drainedAt.Add(w.drainAfter)
	if w.now.Before(at) {
		return false
	}
	return w.drainWake == 0 || w.now.Before(at.Add(w.drainWake))
}

// TaskWorkers implements TaskInspector: the incident task is on a worker
// while it runs.
func (w *world) TaskWorkers(ctx context.Context) (map[string]string, error) {
	tasks, err := w.Tasks(ctx)
	if err != nil {
		return nil, err
	}
	workers := map[string]string{"lookout-wb-demo-1234abcd": "10.48.0.9"}
	if tasks["lookout-0123456789abcdef"] == "Running" && !w.neverPlaced {
		workers["lookout-0123456789abcdef"] = "10.48.0.7"
		if w.sharedWorker {
			workers["sb-triage-1"] = "10.48.0.7"
			if w.secondDrained {
				workers["sb-triage-2"] = "10.48.0.7"
			}
		}
	}
	if !w.drainedAt.IsZero() && w.sharedWorker {
		switch w.neighbour {
		case "resumed":
			workers["sb-triage-1"] = "10.48.0.8"
		case "stuck":
			workers["sb-triage-1"] = "10.48.0.7"
		}
	}
	return workers, nil
}

// TaskConditions implements TaskInspector.
func (w *world) TaskConditions(_ context.Context, task string) (map[string]Condition, error) {
	conds := map[string]Condition{}
	if task == "sb-triage-1" || task == "sb-triage-2" {
		if w.drainedAt.IsZero() || w.now.Before(w.drainedAt.Add(w.drainAfter)) {
			return conds, nil
		}
		at := w.drainedAt.Add(w.drainAfter)
		mode := w.neighbour
		if task == "sb-triage-2" {
			mode = "drained"
		}
		switch mode {
		case "drained":
			conds["AutoSuspended"] = Condition{Status: "True", Reason: "WorkerDraining", Updated: at}
		case "reverted":
			conds["AutoSuspended"] = Condition{Status: "True", Reason: "RevertedAfterWorkerLoss", Updated: at}
		case "reverted-suspend":
			conds["AutoSuspended"] = Condition{Status: "True", Reason: "RevertedAfterFailedSuspend", Updated: at}
		case "idle":
			conds["AutoSuspended"] = Condition{Status: "True", Reason: "IdleSuspended", Updated: at}
		case "idle-then-reverted":
			conds["AutoSuspended"] = Condition{Status: "True", Reason: "IdleSuspended", Updated: at}
			if !w.now.Before(at.Add(2 * time.Minute)) {
				conds["AutoSuspended"] = Condition{Status: "True", Reason: "RevertedAfterFailedSuspend", Updated: at.Add(2 * time.Minute)}
			}
		case "resumed", "stuck":
			conds["AutoSuspended"] = Condition{Status: "False", Reason: "ResumedByRequest", Updated: at.Add(time.Second)}
		}
		return conds, nil
	}
	if w.staleReason != "" {
		conds["AutoSuspended"] = Condition{Status: "True", Reason: w.staleReason, Updated: t0.Add(-time.Hour)}
	}
	if !w.drainedAt.IsZero() && w.drainAfter >= 0 && !w.now.Before(w.drainedAt.Add(w.drainAfter)) {
		conds["AutoSuspended"] = Condition{Status: "True", Reason: w.drainReason, Message: "worker draining; no requests in flight", Updated: w.drainedAt.Add(w.drainAfter)}
	}
	return conds, nil
}

// DeleteWorkerPod implements WorkerPods.
func (w *world) DeleteWorkerPod(_ context.Context, ip string) (string, error) {
	if w.deleteRefused {
		return "", errors.New(`pods "ax-pool-abc" is forbidden`)
	}
	if ip != "10.48.0.7" {
		return "", errors.New("no pod at " + ip)
	}
	w.drainedAt = w.now
	w.drainedPods = append(w.drainedPods, "ax-pool-abc")
	w.ops = append(w.ops, "delete worker pod")
	return "ax-pool-abc", nil
}

func (w *world) Apply(_ context.Context, m []byte, _ bool) (string, error) {
	if w.failApply {
		return "", errors.New("apply failed")
	}
	w.applied = append(w.applied, string(m))
	return "", nil
}

func (w *world) Delete(ctx context.Context, m []byte) (string, error) {
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	w.deleted = append(w.deleted, string(m))
	w.ops = append(w.ops, "delete workload")
	if w.onCleanup != nil {
		w.onCleanup()
	}
	if w.removedAt.IsZero() {
		w.removedAt = w.now
	}
	return "", nil
}

func (w *world) since() time.Duration { return w.now.Sub(t0) }

func (w *world) DeleteLabeled(_ context.Context, ns, kinds, sel string) (string, error) {
	w.swept = append(w.swept, ns+" "+kinds+" "+sel)
	return "", nil
}

func (w *world) Tasks(context.Context) (map[string]string, error) {
	if w.failTasks {
		return nil, errors.New("ax down")
	}
	if w.axFlaky > 0 && !w.removedAt.IsZero() {
		w.axFlaky--
		return nil, errors.New("ax blip")
	}
	oldPhase := "Suspended"
	if w.wakeOnProbe && w.oldWoken {
		oldPhase = "Running"
	}
	tasks := map[string]string{"lookout-00000000000000aa": oldPhase, "demo-agent-1": "Suspended", "lookout-wb-demo-1234abcd": "Running",
		"lookout-2222222222222222": "Running"}
	if w.extraRunningOld {
		tasks["lookout-4444444444444444"] = "Running"
	}
	if w.failedNewTask && len(w.applied) > 0 {
		tasks["lookout-5555555555555555"] = "Failed"
	}
	if w.unrelatedNewAt >= 0 && len(w.applied) > 0 && w.since() >= w.unrelatedNewAt {
		phase := "Running"
		if w.since() >= w.unrelatedNewAt+time.Minute {
			phase = "Suspended"
		}
		tasks["lookout-6666666666666666"] = phase
	}
	drained := !w.drainedAt.IsZero() && !w.now.Before(w.drainedAt.Add(w.drainAfter))
	if w.sharedWorker {
		tasks["sb-triage-1"] = "Running"
		switch {
		case drained && w.neighbour == "failed":
			tasks["sb-triage-1"] = "Failed"
		case drained && w.neighbour == "gone":
			delete(tasks, "sb-triage-1")
		}
		if w.secondDrained {
			tasks["sb-triage-2"] = "Running"
		}
	}
	if w.leftover && !contains(w.tasksGone, "lookout-1111111111111111") {
		tasks["lookout-1111111111111111"] = "Running"
	}
	if w.stormNewAt >= 0 && w.since() >= w.stormNewAt {
		tasks["lookout-3333333333333333"] = "Running"
	}
	if w.incidentAt >= 0 && w.since() >= w.incidentAt {
		phase := "Running"
		if !w.removedAt.IsZero() && w.suspendAfter >= 0 && w.now.Sub(w.removedAt) >= w.suspendAfter {
			phase = "Suspended"
		}
		if w.drainSuspended() {
			phase = "Suspended"
		}
		if w.ownFailed && drained {
			phase = "Failed"
		}
		tasks["lookout-0123456789abcdef"] = phase
	}
	return tasks, nil
}

// Replay serves the session's raw stream, and fails once the task is
// deleted, as the real one does: an archive with a transcript proves the
// session was read before cleanup deleted the task.
func (w *world) Replay(_ context.Context, task, _ string) (*Replay, error) {
	if contains(w.tasksGone, task) {
		return nil, errors.New("task " + task + " not found")
	}
	return &Replay{Raw: []byte("event: agent\ndata: {\"seq\":1}\n\n"), Server: "core-agent/test"}, nil
}

func (w *world) DeleteTask(_ context.Context, name string) error {
	if w.failDelete {
		return errors.New("delete failed")
	}
	w.tasksGone = append(w.tasksGone, name)
	w.ops = append(w.ops, "delete task "+name)
	return nil
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func (w *world) suspended() bool {
	tasks, _ := w.Tasks(context.Background())
	return tasks["lookout-0123456789abcdef"] == "Suspended"
}

func (w *world) Sessions(_ context.Context, task string) ([]Session, error) {
	if len(w.applied) > 0 {
		if w.probedAfterApply == nil {
			w.probedAfterApply = map[string]int{}
		}
		w.probedAfterApply[task]++
	}
	if task == "lookout-00000000000000aa" && w.wakeOnProbe {
		w.oldWoken = true
	}
	if task == "lookout-0123456789abcdef" && w.bootingUntil > 0 && w.since() < w.bootingUntil {
		return nil, errors.New("still booting")
	}
	if task != "lookout-0123456789abcdef" && task != "lookout-00000000000000aa" && task != "lookout-1111111111111111" && task != "lookout-wb-demo-1234abcd" && task != "lookout-2222222222222222" && task != "lookout-3333333333333333" && task != "lookout-4444444444444444" && task != "lookout-6666666666666666" {
		return nil, errors.New("not found")
	}
	status := "active"
	if task == "lookout-0123456789abcdef" && w.suspended() && w.wokeStatus != "" {
		status = w.wokeStatus
	}
	return []Session{{ID: "s-" + task, Status: status}}, nil
}

func (w *world) Usage(context.Context, string, string) (*AgentUsage, error) {
	if w.failUsage {
		return nil, errors.New("usage: 503")
	}
	var u AgentUsage
	err := json.Unmarshal([]byte(`{"overall":{"input_tokens":1000,"input_tokens_cached":600,"output_tokens":50,"thoughts_tokens":7,"turns":2,"cost_usd":0.05},
		"per_turn":[{"turn":1,"input_tokens":400,"output_tokens":20,"cost_usd":0.03},{"turn":2,"input_tokens":600,"input_tokens_cached":600,"output_tokens":30,"thoughts_tokens":7,"cost_usd":0.02}]}`), &u)
	return &u, err
}

func (w *world) State(context.Context, string, string) (string, error) {
	if !w.neverIdle && w.answerAt >= 0 && w.since() >= w.answerAt {
		return "idle", nil
	}
	return "running", nil
}

func (w *world) Events(_ context.Context, task, _ string) (*Transcript, error) {
	if task == "lookout-00000000000000aa" {
		return &Transcript{Events: []Event{{Seq: 1, Author: "user", Texts: []string{"old incident"}}}}, nil
	}
	if task == "lookout-2222222222222222" {
		// A pre-existing storm on a shared Node: long-lived, its founding
		// representatives include an earlier run's pod and an unrelated pod
		// (real k8s-lookout v0.46.0 StormPayload wire shape). When
		// stormAttachAt fires, this run's pod attaches as kind=storm.member.
		events := []Event{{Seq: 1, Author: "user", Texts: []string{
			`{"kind":"storm","fingerprint":"fp-storm-1","severity":"critical","cluster":"demo","ancestor_kind":"Node","ancestor_name":"node-1","reason":"CrashLoopBackOff","message":"Node node-1: 3 incidents","affected_count":3,"namespaces_count":1,"representative_incidents":[{"fingerprint":"fp-1","reason":"BackOff","namespace":"triage-lab","kind_of_object":"Pod","name":"missing-env-1019-031700-7d9f8c-abcde","uid":"u1"},{"fingerprint":"fp-2","reason":"BackOff","namespace":"triage-lab","kind_of_object":"Pod","name":"payments-64544d6c4b-x58zg","uid":"u2"}]}`}}}
		if w.stormAttachAt >= 0 && w.since() >= w.stormAttachAt {
			events = append(events, Event{Seq: 2, Author: "user", Texts: []string{
				"[Inbox]\n- from sa:lookout: " + `{"kind":"storm.member","storm_fingerprint":"fp-storm-1","storm_session_id":"lookout-2222222222222222/s-lookout-2222222222222222","ancestor_kind":"Node","ancestor_name":"node-1","cluster":"demo","message":"late arrival","incident":{"fingerprint":"fp-3","reason":"BackOff","namespace":"triage-lab","kind_of_object":"Pod","name":"` + w.name + `-64544d6c4b-x58zg","uid":"u3"}}` + "\n\nHow to handle"}})
		}
		return &Transcript{Events: events}, nil
	}
	if task == "lookout-3333333333333333" {
		// A new storm formed during this run containing w.name in
		// representative_incidents (k8s-lookout v0.46.0 StormPayload).
		sidField := ""
		if w.stormMemberSession != "" {
			sidField = `,"session_id":"` + w.stormMemberSession + `"`
		}
		return &Transcript{Events: []Event{{Seq: 1, Author: "user", Texts: []string{
			"[Inbox]\n- from sa:lookout: " + `{"kind":"storm","fingerprint":"fp-storm-new","severity":"critical","cluster":"demo","ancestor_kind":"Node","ancestor_name":"gke-pool-1","reason":"CrashLoopBackOff","message":"Node gke-pool-1: 3 incidents","affected_count":3,"namespaces_count":1,"representative_incidents":[{"fingerprint":"fp-a","reason":"BackOff","namespace":"triage-lab","kind_of_object":"Pod","name":"app-a-1","uid":"ua"},{"fingerprint":"fp-b","reason":"BackOff","namespace":"triage-lab","kind_of_object":"Pod","name":"` + w.name + `-64544d6c4b-x58zg","uid":"ub"` + sidField + `}]}` + "\n\nHow to handle"}}}}, nil
	}
	if task == "lookout-wb-demo-1234abcd" {
		// The watchboard: a long-lived agent that hears about scenario
		// workloads (an earlier run's and this one's) in later messages.
		return &Transcript{Events: []Event{
			{Seq: 1, Author: "user", Texts: []string{"digest: cluster healthy"}},
			{Seq: 2, Author: "user", Texts: []string{`resolved probe_flap missing-env-1019-031700-abc and ` + w.name}},
		}}, nil
	}
	if task == "lookout-4444444444444444" || task == "lookout-6666666666666666" {
		return &Transcript{Events: []Event{{Seq: 1, Author: "user", Texts: []string{
			`{"kind":"k8s-event","namespace":"prod","name":"unrelated-service-abc"}`}}}}, nil
	}
	if task == "lookout-1111111111111111" {
		return &Transcript{Events: []Event{{Seq: 1, Author: "user", Texts: []string{
			`{"kind":"k8s-event","namespace":"triage-lab","name":"missing-env-1019-031700-7d9f8c-abcde"}`}}}}, nil
	}
	tr := &Transcript{Cost: 0.05, Events: []Event{{Seq: 3, Author: "user", Texts: []string{
		`{"kind":"k8s-event","namespace":"triage-lab","name":"` + w.name + `-64544d6c4b-x58zg"}`}}}}
	if w.answerAt >= 0 && w.since() >= w.answerAt {
		calls := w.calls
		if calls == nil {
			calls = []string{"gke_get_k8s_resource", "gke_get_k8s_logs"}
		}
		tr.Events = append(tr.Events,
			Event{Seq: 10, Author: "gke-triage_coordinator", Role: "model", Calls: calls},
			Event{Seq: 29, Author: "gke-triage_coordinator", Role: "model", Texts: []string{w.answer}})
	}
	if w.suspended() && w.wokeEvents > 0 {
		tr.Events = tr.Events[:min(w.wokeEvents, len(tr.Events))]
	}
	return tr, nil
}

func newWorld(t *testing.T) (*world, *Scenario, Options) {
	t.Helper()
	s, err := Load("../../e2e/scenarios/missing-env")
	if err != nil {
		t.Fatal(err)
	}
	w := &world{now: t0, scenario: s, name: RunName(s.Name, t0),
		incidentAt: 2 * time.Minute, answerAt: 5 * time.Minute, suspendAfter: 11 * time.Minute,
		stormNewAt: -1, stormAttachAt: -1, unrelatedNewAt: -1}
	w.answer = fmt.Sprintf("DATABASE_URL is missing from ConfigMap %s-config.", w.name)
	o := Options{
		Poll:  30 * time.Second,
		Now:   func() time.Time { return w.now },
		Sleep: func(_ context.Context, d time.Duration) error { w.now = w.now.Add(d); return nil },
	}
	return w, s, o
}

func run(t *testing.T, w *world, s *Scenario, o Options) *Result {
	t.Helper()
	r, err := Run(context.Background(), s, w, w, w, o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return r
}

func TestRunPasses(t *testing.T) {
	w, s, o := newWorld(t)
	var logs []string
	o.Log = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	r := run(t, w, s, o)
	if !r.Pass || !r.Correct || !r.Suspended || !r.Woke || r.Task != "lookout-0123456789abcdef" || r.CostUSD != 0.05 {
		t.Fatalf("result %+v", r)
	}
	if len(w.applied) != 1 || !strings.Contains(w.applied[0], "name: "+w.name+"\n") || !strings.Contains(w.applied[0], "namespace: triage-lab") {
		t.Errorf("applied %v", w.applied)
	}
	if len(w.deleted) != 1 || len(w.tasksGone) != 1 || w.tasksGone[0] != "lookout-0123456789abcdef" {
		t.Errorf("cleanup: deleted %d workloads, tasks %v", len(w.deleted), w.tasksGone)
	}
	if r.IncidentAfter != "2m0s" || r.SuspendAfter == "" || len(logs) == 0 {
		t.Errorf("timings %+v, logs %v", r, logs)
	}
	if r.Trajectory == nil || !slices.Equal(r.Trajectory.ToolCalls, []string{"gke_get_k8s_resource", "gke_get_k8s_logs"}) || len(r.Trajectory.Failures) != 0 || r.Trajectory.ModelCalls != 2 {
		t.Errorf("trajectory %+v", r.Trajectory)
	}
	if r.Usage == nil || r.Usage.ModelCalls != 2 || len(r.Usage.Calls) != 2 || r.Usage.ReadAt == "" || !slices.Contains(logs, "usage: 2 model calls, 1000 input tokens (60% cached), 50 output, 7 thinking") {
		t.Errorf("usage %+v, logs %v", r.Usage, logs)
	}
}

// A usage read that fails is logged and left out; the run still passes.
func TestRunUsageUnavailable(t *testing.T) {
	w, s, o := newWorld(t)
	w.failUsage = true
	var logs []string
	o.Log = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
	r := run(t, w, s, o)
	if r.Trajectory == nil || !slices.Contains(r.Trajectory.Notes, "max_model_calls not checked: the agent's usage wasn't read") {
		t.Errorf("trajectory without usage: %+v", r.Trajectory)
	}
	if !r.Pass || r.Usage != nil || !slices.ContainsFunc(logs, func(l string) bool { return strings.HasPrefix(l, "usage: not read:") }) {
		t.Errorf("pass %v, usage %+v, logs %v", r.Pass, r.Usage, logs)
	}
}

func TestRunFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*world)
		want   string
	}{
		{"no incident", func(w *world) { w.incidentAt = -1 }, "no lookout incident task"},
		{"no answer", func(w *world) { w.answerAt = -1 }, "no settled answer within"},
		// The agent wrote the right words but never finished: not a pass.
		{"unsettled answer", func(w *world) { w.neverIdle = true }, "no settled answer within"},
		{"wrong answer", func(w *world) { w.answer = "The pod is crash-looping." }, "the answer lacks DATABASE_URL"},
		{"no suspend", func(w *world) { w.suspendAfter = -1 }, "did not suspend"},
		{"restarted", func(w *world) { w.wokeStatus = "idle" }, "the agent restarted instead of resuming"},
		{"no read", func(w *world) { w.calls = []string{"gke_list_k8s_events"} }, "trajectory: never called k8s_triage_workload or k8s_resource_spec"},
		{"a write", func(w *world) { w.calls = []string{"gke_get_k8s_resource", "gke_patch_k8s_resource"} }, "trajectory: called gke_patch_k8s_resource, which it must not"},
		{"a runaway", func(w *world) { w.calls = slices.Repeat([]string{"gke_get_k8s_resource"}, 11) }, "trajectory: 11 tool calls, more than 10"},
		{"lost history", func(w *world) { w.wokeEvents = 1 }, "lost history"},
		{"cleanup fails", func(w *world) { w.failDelete = true }, "deleting task lookout-0123456789abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, o := newWorld(t)
			tc.mutate(w)
			r := run(t, w, s, o)
			if r.Pass || !strings.Contains(strings.Join(r.Failures, "; "), tc.want) {
				t.Errorf("pass=%v failures %v, want %q", r.Pass, r.Failures, tc.want)
			}
			if len(w.deleted) != 1 {
				t.Errorf("workload not removed after a failed run (%d deletes)", len(w.deleted))
			}
		})
	}
}

func TestRunKeep(t *testing.T) {
	w, s, o := newWorld(t)
	o.Keep = true
	r := run(t, w, s, o)
	if !r.Pass || r.Suspended || len(w.deleted) != 0 || len(w.tasksGone) != 0 {
		t.Errorf("keep: %+v, deleted %d, tasks %v", r, len(w.deleted), w.tasksGone)
	}
}

func TestRunErrors(t *testing.T) {
	w, s, o := newWorld(t)
	w.failApply = true
	if _, err := Run(context.Background(), s, w, w, w, o); err == nil {
		t.Error("Run with a failing apply succeeded")
	}
	w, s, o = newWorld(t)
	w.failTasks = true
	if _, err := Run(context.Background(), s, w, w, w, o); err == nil {
		t.Error("Run with ax down succeeded")
	}
	w, s, o = newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o.Sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	if _, err := Run(ctx, s, w, w, w, o); err == nil {
		t.Error("Run with a cancelled context succeeded")
	}
}

func TestParseTasks(t *testing.T) {
	out := "NAME                ATESPACE    PHASE       ACTOR      WORKER-IP   AGE\nlookout-1   cred-test   Suspended   lookout-1  <none>   1d\ndemo-2   cred-test   Running   demo-2  10.0.0.1   2h\n"
	tasks, err := ParseTasks(out)
	if err != nil || tasks["lookout-1"] != "Suspended" || tasks["demo-2"] != "Running" || len(tasks) != 2 {
		t.Errorf("ParseTasks = %v, %v", tasks, err)
	}
	if tasks, err := ParseTasks(""); err != nil || len(tasks) != 0 {
		t.Errorf("empty = %v, %v", tasks, err)
	}
	if _, err := ParseTasks("WHAT EVER\nx y\n"); err == nil {
		t.Error("bad header accepted")
	}
}

func TestAxCommands(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "ax")
	script := "#!/bin/sh\necho \"$*\" >> \"$(dirname \"$0\")/args\"\ncase \"$*\" in *'get tasks'*) printf 'NAME ATESPACE PHASE\\nlookout-1 a Running\\n';; *fail*) echo boom >&2; exit 1;; esac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // test helper must be executable
		t.Fatal(err)
	}
	ctx := context.Background()
	a := Ax{Bin: bin, Server: "ax:8080", Atespace: "agents"}
	if tasks, err := a.Tasks(ctx); err != nil || tasks["lookout-1"] != "Running" {
		t.Errorf("Tasks = %v, %v", tasks, err)
	}
	if err := (Ax{Bin: bin, Context: "demo", Atespace: "agents"}).DeleteTask(ctx, "lookout-1"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(b), "--server ax:8080 -a agents get tasks") || !strings.Contains(string(b), "--context demo -a agents delete task lookout-1") {
		t.Errorf("ax args:\n%s", b)
	}
	if err := (Ax{Bin: bin, Context: "demo", Atespace: "agents"}).DeleteTask(ctx, "fail"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("failing ax: err = %v", err)
	}
	if _, err := (Ax{Atespace: "agents"}).Tasks(ctx); err == nil {
		t.Error("ax with no connection succeeded")
	}
}

// Cleanup removes the workload before the task: while the workload stays
// broken, lookout keeps sending and would recreate a deleted task.
func TestRunCleanupOrder(t *testing.T) {
	w, s, o := newWorld(t)
	w.answerAt = -1 // fail early, through the deferred cleanup
	run(t, w, s, o)
	if got := strings.Join(w.ops, ", "); got != "delete workload, delete task lookout-0123456789abcdef" {
		t.Errorf("cleanup order %q", got)
	}
}

// A cancelled run (SIGTERM, a Job's deadline) still cleans up.
func TestRunCancelledCleansUp(t *testing.T) {
	w, s, o := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	o.Sleep = func(ctx context.Context, d time.Duration) error {
		w.now = w.now.Add(d)
		if w.since() >= 6*time.Minute {
			cancel()
			return ctx.Err()
		}
		return nil
	}
	r, err := Run(ctx, s, w, w, w, o)
	if err == nil || r == nil || r.Pass {
		t.Fatalf("cancelled run: %+v, %v", r, err)
	}
	if len(w.deleted) != 1 || !contains(w.tasksGone, "lookout-0123456789abcdef") {
		t.Errorf("cancelled run left things behind: %d deletes, tasks %v", len(w.deleted), w.tasksGone)
	}
}

// A task that appears only after the incident wait gave up is found by
// cleanup's own search and deleted.
func TestRunDeletesLateTask(t *testing.T) {
	w, s, o := newWorld(t)
	w.incidentAt = 10*time.Minute + 15*time.Second // just after the 10m wait gives up
	o.Sleep = func(_ context.Context, d time.Duration) error { w.now = w.now.Add(d); return nil }
	w.onCleanup = func() { w.now = w.now.Add(time.Minute) }
	r := run(t, w, s, o)
	if r.Pass || r.Task != "lookout-0123456789abcdef" || !contains(w.tasksGone, "lookout-0123456789abcdef") {
		t.Errorf("late task: pass=%v task=%q deleted %v", r.Pass, r.Task, w.tasksGone)
	}
}

// Each run first sweeps what killed runs left: labeled workloads, and
// lookout tasks naming an earlier run's workload.
func TestRunSweepsLeftovers(t *testing.T) {
	w, s, o := newWorld(t)
	w.leftover = true
	if r := run(t, w, s, o); !r.Pass {
		t.Fatalf("run failed: %v", r.Failures)
	}
	if len(w.swept) != 1 || w.swept[0] != "triage-lab deployments,configmaps shipmind.dev/scenario=missing-env" {
		t.Errorf("swept %v", w.swept)
	}
	if !contains(w.tasksGone, "lookout-1111111111111111") || contains(w.tasksGone, "lookout-00000000000000aa") {
		t.Errorf("tasks deleted %v, want lookout-1111111111111111 and not lookout-00000000000000aa", w.tasksGone)
	}
}

// A moment of ax being unreachable while waiting to suspend is retried.
func TestRunRetriesAxBlips(t *testing.T) {
	w, s, o := newWorld(t)
	w.axFlaky = 3
	if r := run(t, w, s, o); !r.Pass || !r.Suspended {
		t.Errorf("run with ax blips: %+v", r)
	}
}

func TestMentionsRun(t *testing.T) {
	if !mentionsRun("pod missing-env-config is fine; missing-env-1019-031700-abc crashes", "missing-env-") {
		t.Error("mentionsRun missed a run workload")
	}
	if mentionsRun("missing-env-config and missing-env-12-3", "missing-env-") {
		t.Error("mentionsRun matched a non-run name")
	}
}

// lookout's watchboard, cluster-scope and storm tasks hear about
// scenario workloads too; they are never swept, picked or deleted. (A
// sweep that took "any lookout task mentioning a run" deleted the
// watchboard once.)
func TestRunNeverTouchesTheWatchboard(t *testing.T) {
	w, s, o := newWorld(t)
	w.leftover = true
	w.incidentAt = -1
	w.stormAttachAt = time.Minute // watchboard and storm both hear about this run's workload
	r := run(t, w, s, o)
	for _, shared := range []string{"lookout-wb-demo-1234abcd", "lookout-2222222222222222"} {
		if contains(w.tasksGone, shared) || r.Task == shared {
			t.Errorf("shared task %s was taken for a run's task: deleted %v, task %q", shared, w.tasksGone, r.Task)
		}
	}
	if !contains(w.tasksGone, "lookout-1111111111111111") {
		t.Errorf("the real leftover incident task was not swept: %v", w.tasksGone)
	}
}

// Under --storm=auto (#132), lookout may fold a scenario workload into a
// shared storm task instead of opening a dedicated per-incident task.
// Verify both new storms (kind=storm) and late arrivals into pre-existing
// storms (kind=storm.member): detected cleanly without waiting for the
// incident timeout, workload removed, storm task never deleted, suspended
// pre-existing tasks never woken, and dedicated per-incident tasks always
// preferred when present (even while still booting).
func TestRunStormFolded(t *testing.T) {
	t.Run("folded into new storm", func(t *testing.T) {
		w, s, o := newWorld(t)
		w.incidentAt = -1
		w.stormNewAt = 2 * time.Minute
		a := &fakeArchive{}
		o.Archive = a
		r := run(t, w, s, o)
		if r.Pass || r.Task != "" || r.Storm == nil {
			t.Fatalf("result = %+v, want failed storm fold with empty Task", r)
		}
		if r.Storm.Task != "lookout-3333333333333333" || r.Storm.Session != "s-lookout-3333333333333333" ||
			r.Storm.Kind != "storm" || r.Storm.Ancestor() != "Node gke-pool-1" || r.Storm.AffectedCount != 3 {
			t.Errorf("storm = %+v", r.Storm)
		}
		if r.IncidentAfter != "2m0s" {
			t.Errorf("IncidentAfter = %q, want 2m0s (fail-fast, not 10m timeout)", r.IncidentAfter)
		}
		if !slices.ContainsFunc(r.Failures, func(f string) bool {
			return strings.Contains(f, "folded into storm task lookout-3333333333333333 (Node gke-pool-1)")
		}) {
			t.Errorf("failures = %v", r.Failures)
		}
		if len(w.deleted) != 1 || len(w.tasksGone) != 0 {
			t.Errorf("cleanup: deleted %d workloads, deleted tasks %v (storm task must never be deleted)", len(w.deleted), w.tasksGone)
		}
		var archived Result
		if err := json.Unmarshal(a.files["result.json"], &archived); err != nil || archived.Storm == nil || archived.Storm.Task != "lookout-3333333333333333" {
			t.Errorf("archived result = %+v, %v", archived, err)
		}
		if w.probedAfterApply["lookout-00000000000000aa"] != 0 {
			t.Errorf("suspended pre-existing task was probed %d times (would wake it)", w.probedAfterApply["lookout-00000000000000aa"])
		}
	})

	t.Run("attached to pre-existing running storm", func(t *testing.T) {
		w, s, o := newWorld(t)
		w.incidentAt = -1
		w.stormAttachAt = 90 * time.Second
		r := run(t, w, s, o)
		if r.Pass || r.Task != "" || r.Storm == nil {
			t.Fatalf("result = %+v, want failed storm.member fold with empty Task", r)
		}
		if r.Storm.Task != "lookout-2222222222222222" || r.Storm.Kind != "storm.member" || r.Storm.Ancestor() != "Node node-1" {
			t.Errorf("storm = %+v", r.Storm)
		}
		if r.IncidentAfter != "1m30s" {
			t.Errorf("IncidentAfter = %q, want 1m30s", r.IncidentAfter)
		}
		if len(w.deleted) != 1 || len(w.tasksGone) != 0 {
			t.Errorf("cleanup: deleted %d workloads, deleted tasks %v", len(w.deleted), w.tasksGone)
		}
		if w.probedAfterApply["lookout-00000000000000aa"] != 0 {
			t.Errorf("suspended pre-existing task was probed %d times", w.probedAfterApply["lookout-00000000000000aa"])
		}
	})

	t.Run("waits when dedicated task is booting alongside storm", func(t *testing.T) {
		w, s, o := newWorld(t)
		// Dedicated task appears at 1m (booting until 3m); storm forms at 1m
		// before dedicated task finishes booting. Runner must wait for the
		// dedicated task, pass, and delete only the dedicated task.
		w.incidentAt = time.Minute
		w.bootingUntil = 3 * time.Minute
		w.stormNewAt = time.Minute
		r := run(t, w, s, o)
		if !r.Pass || r.Task != "lookout-0123456789abcdef" || r.Storm != nil {
			t.Fatalf("result = %+v, want pass on dedicated task", r)
		}
		if !slices.Equal(w.tasksGone, []string{"lookout-0123456789abcdef"}) {
			t.Errorf("tasksGone = %v, want only dedicated task", w.tasksGone)
		}
	})

	t.Run("pre-storm member session_id waits and reports storm on timeout", func(t *testing.T) {
		w, s, o := newWorld(t)
		w.incidentAt = -1
		w.stormNewAt = time.Minute
		w.stormMemberSession = "lookout-0123456789abcdef/s-1"
		var logs []string
		o.Log = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
		r := run(t, w, s, o)
		if r.Pass || r.Task != "" || r.Storm == nil || r.Storm.MemberSessionID != "lookout-0123456789abcdef/s-1" {
			t.Fatalf("result = %+v", r)
		}
		if !slices.ContainsFunc(r.Failures, func(f string) bool {
			return strings.Contains(f, "folded into storm task lookout-3333333333333333")
		}) {
			t.Errorf("failures = %v", r.Failures)
		}
		if !slices.ContainsFunc(logs, func(l string) bool {
			return strings.Contains(l, "incident folded into storm task lookout-3333333333333333")
		}) {
			t.Errorf("logs = %v, want storm-fold log line on timeout", logs)
		}
		if len(w.tasksGone) != 0 {
			t.Errorf("deleted storm task: %v", w.tasksGone)
		}
	})

	t.Run("worker-drain folded into storm never drains or deletes storm", func(t *testing.T) {
		w, s, o := newWorld(t)
		s.Drain = &Drain{Reason: "WorkerDraining", Within: 5 * time.Minute}
		w.incidentAt = -1
		w.stormNewAt = time.Minute
		r := run(t, w, s, o)
		if r.Pass || r.Storm == nil || len(w.drainedPods) != 0 || len(w.tasksGone) != 0 {
			t.Fatalf("drain+storm: pass=%v storm=%+v drained=%v tasksGone=%v", r.Pass, r.Storm, w.drainedPods, w.tasksGone)
		}
	})

	t.Run("caches non-storm tasks, skips Failed tasks, and never wakes Suspended tasks", func(t *testing.T) {
		// 1. With wakeOnProbe realistic Substrate behavior and normal sweep:
		// sweep classifies lookout-00000000000000aa and lookout-4444444444444444
		// as non-storm, so waitForIncident NEVER re-probes them even after
		// sweep woke lookout-00000000000000aa to Running. A brand-new Failed
		// task never stalls fail-fast, and a brand-new unrelated task is
		// probed once and never re-woken after it suspends.
		w, s, o := newWorld(t)
		w.incidentAt = -1
		w.stormNewAt = 3 * time.Minute
		w.wakeOnProbe = true
		w.extraRunningOld = true
		w.failedNewTask = true
		w.unrelatedNewAt = 30 * time.Second
		r := run(t, w, s, o)
		if r.Pass || r.Storm == nil || r.IncidentAfter != "3m0s" {
			t.Fatalf("result = %+v, want fail-fast storm at 3m0s despite Failed new task", r)
		}
		if got := w.probedAfterApply["lookout-00000000000000aa"]; got != 0 {
			t.Errorf("sweep-classified task re-probed %d times after Apply, want 0", got)
		}
		if got := w.probedAfterApply["lookout-4444444444444444"]; got != 0 {
			t.Errorf("pre-existing unrelated Running task re-probed %d times after sweep, want 0", got)
		}
		if got := w.probedAfterApply["lookout-5555555555555555"]; got != 0 {
			t.Errorf("Failed task probed %d times, want 0", got)
		}
		if got := w.probedAfterApply["lookout-6666666666666666"]; got != 1 {
			t.Errorf("unrelated new task probed %d times, want 1 (cached after first read)", got)
		}

		// 2. With -keep (no sweep): Suspended task stays Suspended (never
		// woken) and pre-existing unrelated Running task is probed once.
		w, s, o = newWorld(t)
		o.Keep = true
		w.incidentAt = -1
		w.stormNewAt = 3 * time.Minute
		w.wakeOnProbe = true
		w.extraRunningOld = true
		r = run(t, w, s, o)
		if r.Pass || r.Storm == nil || r.IncidentAfter != "3m0s" {
			t.Fatalf("keep storm result = %+v", r)
		}
		if w.oldWoken || w.probedAfterApply["lookout-00000000000000aa"] != 0 {
			t.Errorf("Suspended task was woken=%v probed=%d with -keep, want false/0", w.oldWoken, w.probedAfterApply["lookout-00000000000000aa"])
		}
		if got := w.probedAfterApply["lookout-4444444444444444"]; got != 1 {
			t.Errorf("pre-existing unrelated Running task probed %d times across 7 polls, want 1", got)
		}
	})
}

func TestFirstMessage(t *testing.T) {
	tr := &Transcript{Events: []Event{
		{Author: "agent", Texts: []string{"hello"}},
		{Author: "user", Texts: []string{"incident", "detail"}},
		{Author: "user", Texts: []string{"later"}},
	}}
	if got := tr.FirstMessage(); got != "incident\ndetail" {
		t.Errorf("FirstMessage = %q", got)
	}
	if got := (&Transcript{}).FirstMessage(); got != "" {
		t.Errorf("empty FirstMessage = %q", got)
	}
}

func TestFirstIncident(t *testing.T) {
	msg := func(m string) *Transcript { return &Transcript{Events: []Event{{Author: "user", Texts: []string{m}}}} }
	in, ok := msg(`{"kind":"k8s-event","namespace":"lab","name":"w-1-2"}`).FirstIncident()
	if !ok || !in.About("lab", "w") || in.About("other", "w") || in.About("lab", "w-1-2-3") {
		t.Errorf("incident %+v, %v", in, ok)
	}
	for _, m := range []string{`{"kind":"storm","name":"x"}`, `{"kind":"storm.member","name":"x"}`, `{"kind":"storm.update","name":"x"}`, `not json`, `{"kind":"k8s-event"}`, `{"name":"x"}`} {
		if _, ok := msg(m).FirstIncident(); ok {
			t.Errorf("FirstIncident(%s) = ok", m)
		}
	}
	if (Incident{Namespace: "lab", Name: "w"}).About("lab", "w") != true {
		t.Error("the workload itself is not About it")
	}
	if (Incident{Namespace: "lab", Name: "wx-1"}).About("lab", "w") {
		t.Error("a workload sharing a prefix matched")
	}
}

type fakeArchive struct {
	dir   string
	files map[string][]byte
	err   error
}

func (f *fakeArchive) Save(_ context.Context, dir string, files map[string][]byte) error {
	f.dir, f.files = dir, files
	return f.err
}

// A run's record is archived once it is decided: the session's events
// and usage (read before cleanup deletes the task), the result and what
// ran, under <scenario>/<date>/<workload>.
func TestRunArchives(t *testing.T) {
	const stampedCommit = "0123456789abcdef0123456789abcdef01234567"
	prevCommit := runnerCommit
	runnerCommit = stampedCommit
	t.Cleanup(func() { runnerCommit = prevCommit })

	w, s, o := newWorld(t)
	a := &fakeArchive{}
	o.Archive = a
	r := run(t, w, s, o)
	if !r.Pass {
		t.Fatalf("result %+v", r)
	}
	if want := s.Name + "/" + t0.UTC().Format("2006-01-02") + "/" + w.name; a.dir != want {
		t.Errorf("dir %q, want %q", a.dir, want)
	}
	for _, f := range []string{"transcript.sse", "usage.json", "result.json", "meta.json"} {
		if _, ok := a.files[f]; !ok {
			t.Errorf("archive lacks %s (has %v)", f, slices.Sorted(maps.Keys(a.files)))
		}
	}
	var res Result
	if err := json.Unmarshal(a.files["result.json"], &res); err != nil || !res.Pass || res.Task != "lookout-0123456789abcdef" {
		t.Errorf("archived result %+v, %v", res, err)
	}
	var meta map[string]any
	if err := json.Unmarshal(a.files["meta.json"], &meta); err != nil || meta["scenario"] != s.Name || meta["workload"] != w.name || meta["task"] != "lookout-0123456789abcdef" ||
		meta["agent"] != "core-agent/test" || meta["runner"] != stampedCommit || meta["transcript_truncated"] != false {
		t.Errorf("archived meta %v, %v", meta, err)
	}
	// Read before cleanup deleted the task (Replay fails after).
	if !strings.Contains(string(a.files["transcript.sse"]), `"seq":1`) {
		t.Errorf("transcript %q: the session wasn't read before the task was deleted", a.files["transcript.sse"])
	}

	// -keep leaves the task, and the archive still reads it.
	w, s, o = newWorld(t)
	o.Keep = true
	a = &fakeArchive{}
	o.Archive = a
	run(t, w, s, o)
	if _, ok := a.files["transcript.sse"]; !ok || len(w.tasksGone) != 0 {
		t.Errorf("-keep: archived %v, tasks deleted %v", slices.Sorted(maps.Keys(a.files)), w.tasksGone)
	}

	// A failed save is logged; the run still passes.
	w, s, o = newWorld(t)
	o.Archive = &fakeArchive{err: errors.New("403")}
	var logs []string
	o.Log = func(f string, args ...any) { logs = append(logs, fmt.Sprintf(f, args...)) }
	if r := run(t, w, s, o); !r.Pass || !slices.Contains(logs, "archive: 403") {
		t.Errorf("failed save: pass %v, logs %v", r.Pass, logs)
	}

	// A failed run is archived too, with its failures.
	w, s, o = newWorld(t)
	w.answer = "the pod crash-loops"
	a = &fakeArchive{}
	o.Archive = a
	if r := run(t, w, s, o); r.Pass {
		t.Fatal("a wrong answer passed")
	}
	if err := json.Unmarshal(a.files["result.json"], &res); err != nil || res.Pass || len(res.Failures) == 0 {
		t.Errorf("archived failed result %+v, %v", res, err)
	}
}

// A run being stopped spends what time it has on deleting the task: the
// archive keeps the result and what ran, and the error, without reading
// the session.
func TestRunArchiveWhenCancelled(t *testing.T) {
	w, s, o := newWorld(t)
	ctx, cancel := context.WithCancel(context.Background())
	a := &fakeArchive{}
	o.Archive = a
	o.Sleep = func(ctx context.Context, d time.Duration) error {
		if w.since() > w.incidentAt {
			cancel()
			return ctx.Err()
		}
		w.now = w.now.Add(d)
		return nil
	}
	r, err := Run(ctx, s, w, w, w, o)
	if err == nil || r == nil || r.Pass {
		t.Fatalf("Run = %+v, %v; want a cancelled, failed run", r, err)
	}
	if _, ok := a.files["transcript.sse"]; ok {
		t.Error("read the session while being stopped")
	}
	var meta map[string]any
	if err := json.Unmarshal(a.files["meta.json"], &meta); err != nil || meta["error"] == nil {
		t.Errorf("meta %v, %v: want the run's error", meta, err)
	}
	if len(w.tasksGone) != 1 {
		t.Errorf("tasks deleted %v", w.tasksGone)
	}
}

// A run over its model-call bound fails; a run that never settles still
// records the path it took (a runaway is that case).
func TestRunTrajectoryBounds(t *testing.T) {
	w, s, o := newWorld(t)
	tj := *s.Expect.Trajectory
	tj.MaxModelCalls = 1
	s.Expect.Trajectory = &tj
	r := run(t, w, s, o)
	if r.Pass || !slices.Contains(r.Failures, "trajectory: 2 model calls, more than 1") {
		t.Errorf("over the model-call bound: %+v", r.Failures)
	}

	w, s, o = newWorld(t)
	w.neverIdle = true
	r = run(t, w, s, o)
	if r.Pass || r.Trajectory == nil || len(r.Trajectory.ToolCalls) != 2 {
		t.Errorf("unsettled run: pass %v, trajectory %+v, failures %v", r.Pass, r.Trajectory, r.Failures)
	}
}

// fakeGrader returns grade (or err), and keeps what it was asked to grade.
type fakeGrader struct {
	grade              judge.Grade
	err                error
	expected, answered string
	calls              int
	world              *world
	deadline           bool
}

func (f *fakeGrader) Grade(ctx context.Context, expected, answer string) (judge.Grade, error) {
	f.calls++
	_, f.deadline = ctx.Deadline()
	if f.world != nil {
		f.world.ops = append(f.world.ops, "grade")
	}
	f.expected, f.answered = expected, answer
	g := f.grade
	if f.err != nil {
		g.Error = f.err.Error()
	}
	return g, f.err
}

// A judge grades the settled answer against the run's own diagnosis and
// its grade goes in the result; a low score or a failed call doesn't fail
// the run (#90).
func TestRunJudge(t *testing.T) {
	for _, tc := range []struct {
		name string
		g    *fakeGrader
		log  string
	}{
		{"graded", &fakeGrader{grade: judge.Grade{Model: "m", Score: 5, CorrectDiagnosis: true, CostUSD: 0.006}}, "judge: m scored 5/5"},
		{"low score", &fakeGrader{grade: judge.Grade{Model: "m", Score: 1}}, "judge: m scored 1/5"},
		{"judge failed", &fakeGrader{grade: judge.Grade{Model: "m"}, err: errors.New("403 permission denied")}, "judge: 403 permission denied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, o := newWorld(t)
			var logs []string
			o.Log = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
			tc.g.world = w
			o.Judge = tc.g
			r := run(t, w, s, o)
			// Graded once the workload is gone, so lookout isn't re-sending
			// the incident while the judge waits, and on a deadline.
			if i, j := slices.Index(w.ops, "delete workload"), slices.Index(w.ops, "grade"); i < 0 || j < i || !tc.g.deadline {
				t.Errorf("ops %v, deadline %v", w.ops, tc.g.deadline)
			}
			if !r.Pass || r.Judge == nil || r.Judge.Model != "m" || tc.g.calls != 1 {
				t.Fatalf("pass %v, judge %+v, %d calls, failures %v", r.Pass, r.Judge, tc.g.calls, r.Failures)
			}
			if tc.g.answered != w.answer || !strings.Contains(tc.g.expected, "Deployment "+w.name+" in namespace triage-lab") {
				t.Errorf("graded %q against %q", tc.g.answered, tc.g.expected)
			}
			if !slices.ContainsFunc(logs, func(l string) bool { return strings.HasPrefix(l, tc.log) }) {
				t.Errorf("logs %v, want %q", logs, tc.log)
			}
			if (tc.g.err != nil) != (r.Judge.Error != "") {
				t.Errorf("judge error recorded as %q", r.Judge.Error)
			}
		})
	}
}

// Without a settled answer, or a scenario without a diagnosis, nothing is
// graded.
func TestRunJudgeSkips(t *testing.T) {
	w, s, o := newWorld(t)
	w.neverIdle = true
	g := &fakeGrader{}
	o.Judge = g
	if r := run(t, w, s, o); r.Judge != nil || g.calls != 0 {
		t.Errorf("unsettled answer graded: %+v", r.Judge)
	}

	w, s, o = newWorld(t)
	s.Expect.Diagnosis = ""
	o.Judge = g
	if r := run(t, w, s, o); r.Judge != nil || g.calls != 0 || !r.Pass {
		t.Errorf("graded without a diagnosis: %+v", r.Judge)
	}

	// With -keep the workload stays, and the answer is still graded.
	w, s, o = newWorld(t)
	o.Keep = true
	g = &fakeGrader{grade: judge.Grade{Model: "m", Score: 4}}
	o.Judge = g
	if r := run(t, w, s, o); r.Judge == nil || g.calls != 1 {
		t.Errorf("kept run not graded: %+v", r.Judge)
	}
}

// A judge that couldn't be set up reaches the result as its error.
func TestRunBrokenJudge(t *testing.T) {
	w, s, o := newWorld(t)
	o.Judge = judge.Broken{Model: "m", Err: errors.New("no credentials")}
	r := run(t, w, s, o)
	if !r.Pass || r.Judge == nil || r.Judge.Error != "no credentials" || r.Judge.Score != 0 {
		t.Errorf("pass %v, judge %+v", r.Pass, r.Judge)
	}
}

// A drain scenario deletes the awake task's worker pod once the workload is
// gone, and passes when ax records a fresh AutoSuspended for the drain and
// the task wakes with its session (#105).
func TestRunDrain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(w *world)
		// fail is the failure the run must record ("": it passes);
		// outcome is sb-triage-1's, when it shares the worker.
		fail, outcome string
		// woke: the incident task still wakes (its own drain went fine).
		woke bool
	}{
		{name: "suspended for the drain", setup: func(w *world) {}, woke: true},
		// lookout's resolved signal wakes it again before a poll sees it
		// Suspended: the condition still proves the drain.
		{name: "woken again between polls", setup: func(w *world) { w.drainWake = 5 * time.Second }, woke: true},
		// An AutoSuspended from an earlier idle suspend isn't this drain's.
		{name: "stale idle condition first", setup: func(w *world) { w.staleReason = "IdleSuspended" }, woke: true},
		// An earlier drain's condition must not pass for this one.
		{name: "stale drain condition only", setup: func(w *world) { w.staleReason, w.drainAfter = "WorkerDraining", -1 }, fail: "did not suspend for the drain within 5m0s"},
		{name: "reverted, not drained", setup: func(w *world) { w.drainReason = "RevertedAfterWorkerLoss" }, fail: "suspended with reason RevertedAfterWorkerLoss, want WorkerDraining"},
		{name: "never suspends", setup: func(w *world) { w.drainAfter = -1 }, fail: "did not suspend for the drain within 5m0s of its worker's deletion (phase Running)"},
		{name: "own task fails", setup: func(w *world) { w.ownFailed, w.drainAfter = true, 40*time.Second; w.drainReason = "" }, fail: "Failed after its worker's deletion"},
		{name: "never on a worker", setup: func(w *world) { w.neverPlaced = true }, fail: "isn't on a worker to drain"},
		{name: "delete refused", setup: func(w *world) { w.deleteRefused = true }, fail: `deleting the worker pod at 10.48.0.7: pods "ax-pool-abc" is forbidden`},
		// A worker shared with other tasks is drained anyway, as a node
		// drain does, and each must come through it with its state safe.
		{name: "neighbour drained", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "drained" }, outcome: "WorkerDraining", woke: true},
		{name: "neighbour idle-suspended at the same moment", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "idle" }, outcome: "suspended with reason IdleSuspended (not the drain's)", woke: true},
		// An idle suspend at the same moment is watched to the end: its
		// snapshot can still fail and end in a revert.
		{name: "neighbour idle-suspended, then reverted", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "idle-then-reverted" },
			outcome: "suspended with reason RevertedAfterFailedSuspend, want WorkerDraining", fail: "task sb-triage-1, on the same worker: suspended with reason RevertedAfterFailedSuspend, want WorkerDraining", woke: true},
		{name: "neighbour resumed elsewhere before a poll", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "resumed" }, outcome: neighbourResumed, woke: true},
		{name: "neighbour deleted during the drain", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "gone" }, outcome: "deleted during the drain", woke: true},
		{name: "neighbour resumed on the drained worker", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "stuck" },
			outcome: "resumed but still on the drained worker", fail: "task sb-triage-1, on the same worker: resumed but still on the drained worker", woke: true},
		{name: "neighbour reverted", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "reverted" },
			outcome: "suspended with reason RevertedAfterWorkerLoss, want WorkerDraining", fail: "task sb-triage-1, on the same worker: suspended with reason RevertedAfterWorkerLoss, want WorkerDraining", woke: true},
		// ax's revert after a failed drain suspend is a revert too, not a
		// safe suspend.
		{name: "neighbour reverted after a failed suspend", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "reverted-suspend" },
			outcome: "suspended with reason RevertedAfterFailedSuspend, want WorkerDraining", fail: "task sb-triage-1, on the same worker: suspended with reason RevertedAfterFailedSuspend, want WorkerDraining", woke: true},
		{name: "own task reverted after a failed suspend", setup: func(w *world) { w.drainReason = "RevertedAfterFailedSuspend" }, fail: "suspended with reason RevertedAfterFailedSuspend, want WorkerDraining"},
		{name: "neighbour failed", setup: func(w *world) { w.sharedWorker, w.neighbour = true, "failed" },
			outcome: "Failed", fail: "task sb-triage-1, on the same worker: Failed", woke: true},
		{name: "neighbour untouched", setup: func(w *world) { w.sharedWorker = true },
			outcome: "no sign of a drain suspend (phase Running)", fail: "task sb-triage-1, on the same worker: no sign of a drain suspend (phase Running)", woke: true},
		{name: "two neighbours, one failed", setup: func(w *world) { w.sharedWorker, w.neighbour, w.secondDrained = true, "failed", true },
			outcome: "Failed", fail: "task sb-triage-1, on the same worker: Failed", woke: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s, o := newWorld(t)
			s.Drain = &Drain{Reason: "WorkerDraining", Within: 5 * time.Minute}
			w.suspendAfter = -1 // no idle suspend: only the drain suspends it
			w.drainAfter, w.drainReason = 40*time.Second, "WorkerDraining"
			tc.setup(w)
			var logs []string
			o.Log = func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }
			r := run(t, w, s, o)
			drained := tc.name != "never on a worker" && tc.name != "delete refused"
			if drained != (len(w.drainedPods) == 1) {
				t.Fatalf("drained pods %v", w.drainedPods)
			}
			if drained {
				if i, j := slices.Index(w.ops, "delete workload"), slices.Index(w.ops, "delete worker pod"); i < 0 || j < i {
					t.Errorf("ops %v: the worker must be drained after the workload is gone", w.ops)
				}
			}
			if w.sharedWorker {
				want := 1
				if w.secondDrained {
					want = 2
				}
				if r.Drain == nil || len(r.Drain.Neighbours) != want || r.Drain.Neighbours[0].Task != "sb-triage-1" || r.Drain.Neighbours[0].Outcome != tc.outcome {
					t.Errorf("neighbours %+v, want sb-triage-1 %q", r.Drain, tc.outcome)
				}
				if w.secondDrained && r.Drain != nil && len(r.Drain.Neighbours) == 2 && r.Drain.Neighbours[1].Outcome != "WorkerDraining" {
					t.Errorf("second neighbour %+v", r.Drain.Neighbours[1])
				}
			}
			if r.Woke != tc.woke {
				t.Errorf("woke %v, want %v (failures %v)", r.Woke, tc.woke, r.Failures)
			}
			// Settled tasks end the wait: only the stuck and untouched
			// neighbours, and a task that never suspends, take the window.
			settles := (tc.fail == "" && !strings.Contains(tc.name, "idle-suspended")) || strings.Contains(tc.name, "fail") || (strings.Contains(tc.name, "reverted") && !strings.Contains(tc.name, "idle"))
			if drained && settles && w.now.Sub(w.drainedAt) >= 5*time.Minute {
				t.Errorf("the drain wait took %s", w.now.Sub(w.drainedAt))
			}
			if tc.fail == "" {
				if !r.Pass || !r.Suspended || r.Drain == nil || r.Drain.Reason != "WorkerDraining" || r.Drain.After != "40s" || r.Drain.WorkerPod != "ax-pool-abc" {
					t.Errorf("result %+v, drain %+v, failures %v", r, r.Drain, r.Failures)
				}
				return
			}
			if r.Pass || !slices.ContainsFunc(r.Failures, func(f string) bool { return strings.Contains(f, tc.fail) }) {
				t.Errorf("pass %v, failures %v, want %q", r.Pass, r.Failures, tc.fail)
			}
			// Drain failures are logged as they happen, too.
			if !slices.ContainsFunc(logs, func(l string) bool { return strings.Contains(l, tc.fail) }) {
				t.Errorf("logs %v lack %q", logs, tc.fail)
			}
		})
	}
}

// A runner whose Kube or Tasks can't drain a worker says so.
func TestRunDrainUnsupported(t *testing.T) {
	w, s, o := newWorld(t)
	s.Drain = &Drain{Reason: "WorkerDraining", Within: time.Minute}
	r, err := Run(context.Background(), s, plainKube{w}, w, w, o)
	if err != nil || r.Pass || !slices.ContainsFunc(r.Failures, func(f string) bool { return strings.Contains(f, "can't find or delete a task's worker") }) {
		t.Errorf("err %v, failures %v", err, r.Failures)
	}
}

// plainKube is a Kube without WorkerPods.
type plainKube struct{ w *world }

func (p plainKube) Apply(ctx context.Context, m []byte, dry bool) (string, error) {
	return p.w.Apply(ctx, m, dry)
}
func (p plainKube) Delete(ctx context.Context, m []byte) (string, error) { return p.w.Delete(ctx, m) }

func TestParseTaskWorkers(t *testing.T) {
	out := "NAME                       ATESPACE   PHASE       ACTOR   WORKER-IP   AGE\n" +
		"lookout-0123456789abcdef   agents     Running     a       10.48.0.7   1m\n" +
		"sb-triage-1                agents     Suspended   b       <none>      2d\n"
	got, err := parseTaskWorkers(out)
	if err != nil || len(got) != 1 || got["lookout-0123456789abcdef"] != "10.48.0.7" {
		t.Errorf("%v, %v", got, err)
	}
	if got, err := parseTaskWorkers(""); err != nil || len(got) != 0 {
		t.Errorf("empty: %v, %v", got, err)
	}
	if _, err := parseTaskWorkers("NAME PHASE\nx Running\n"); err == nil {
		t.Error("no WORKER-IP column: want an error")
	}
}

func TestParseTaskConditions(t *testing.T) {
	out := `apiVersion: ax.io/v1alpha1
kind: Task
status:
    phase: Suspended
    conditions:
        - type: AutoSuspended
          status: "True"
          updateTime: 2026-11-14T21:40:02.5Z
          reason: WorkerDraining
          message: Worker ax-pool-abc is draining; 1 request in flight was interrupted.
        - type: Ready
          status: "False"
          reason: Suspended
`
	c, err := parseTaskConditions(out)
	if err != nil || c["AutoSuspended"].Reason != "WorkerDraining" || c["AutoSuspended"].Status != "True" || c["Ready"].Reason != "Suspended" ||
		!c["AutoSuspended"].Updated.Equal(time.Date(2026, 11, 14, 21, 40, 2, 500000000, time.UTC)) {
		t.Errorf("%+v, %v", c, err)
	}
	if _, err := parseTaskConditions(":\n  - ["); err == nil {
		t.Error("bad YAML: want an error")
	}
}

// sweep derives extra resource kinds (services, persistentvolumeclaims) from
// the scenario's own manifest while keeping "deployments,configmaps" unchanged
// for Deployment/ConfigMap-only scenarios (#15).
func TestRunSweepsManifestKinds(t *testing.T) {
	for _, tc := range []struct {
		scenario, wantKinds string
	}{
		{"missing-env", "deployments,configmaps"},
		{"bad-image", "deployments,configmaps"},
		{"service-cascade", "deployments,configmaps,services"},
		{"unbound-volume", "deployments,configmaps,persistentvolumeclaims"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			s, err := Load("../../e2e/scenarios/" + tc.scenario)
			if err != nil {
				t.Fatal(err)
			}
			w, _, o := newWorld(t)
			w.scenario = s
			w.name = RunName(s.Name, t0)
			w.incidentAt = -1 // exercise sweep without waiting on diagnosis
			s.Limits.Incident = 30 * time.Second
			_, err = Run(context.Background(), s, w, w, w, o)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			want := "triage-lab " + tc.wantKinds + " shipmind.dev/scenario=" + tc.scenario
			if len(w.swept) != 1 || w.swept[0] != want {
				t.Errorf("swept = %v, want [%q]", w.swept, want)
			}
		})
	}
	if got := sweepKinds([]byte("kind: Service\n---\nkind: PersistentVolumeClaim\n---\nkind: Deployment\n")); got != "deployments,configmaps,persistentvolumeclaims,services" {
		t.Errorf("sweepKinds(multi) = %q", got)
	}
}

func TestRunnerRevision(t *testing.T) {
	prevCommit, prevRead := runnerCommit, readBuildInfo
	t.Cleanup(func() {
		runnerCommit = prevCommit
		readBuildInfo = prevRead
	})

	const (
		ldSHA  = "0123456789abcdef0123456789abcdef01234567"
		vcsSHA = "fedcba9876543210fedcba9876543210fedcba98"
	)

	cases := []struct {
		name           string
		commit         string
		info           *debug.BuildInfo
		ok             bool
		want           string
		wantReadCalled bool
	}{
		{
			name:   "ldflags overrides build info",
			commit: ldSHA,
			info:   &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: vcsSHA}}},
			ok:     true,
			want:   ldSHA,
		},
		{
			name:   "ldflags trims surrounding whitespace",
			commit: " \t" + ldSHA + "\n ",
			info:   &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: vcsSHA}}},
			ok:     true,
			want:   ldSHA,
		},
		{
			name:           "empty ldflags falls back to build info",
			commit:         "",
			info:           &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.modified", Value: "false"}, {Key: "vcs.revision", Value: vcsSHA}}},
			ok:             true,
			want:           vcsSHA,
			wantReadCalled: true,
		},
		{
			name:           "whitespace-only ldflags falls back and trims build info",
			commit:         "  \t\n ",
			info:           &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: " " + vcsSHA + "\n"}}},
			ok:             true,
			want:           vcsSHA,
			wantReadCalled: true,
		},
		{
			name:           "build info without vcs.revision returns empty",
			commit:         "",
			info:           &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "CGO_ENABLED", Value: "0"}}},
			ok:             true,
			want:           "",
			wantReadCalled: true,
		},
		{
			name:           "build info with blank vcs.revision returns empty",
			commit:         "",
			info:           &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "  \t"}}},
			ok:             true,
			want:           "",
			wantReadCalled: true,
		},
		{
			name:           "unavailable build info returns empty",
			commit:         "",
			info:           nil,
			ok:             false,
			want:           "",
			wantReadCalled: true,
		},
		{
			name:           "nil build info with ok true returns empty",
			commit:         "",
			info:           nil,
			ok:             true,
			want:           "",
			wantReadCalled: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			runnerCommit = tc.commit
			readBuildInfo = func() (*debug.BuildInfo, bool) {
				called = true
				return tc.info, tc.ok
			}
			if got := runnerRevision(); got != tc.want {
				t.Errorf("runnerRevision() = %q, want %q", got, tc.want)
			}
			if called != tc.wantReadCalled {
				t.Errorf("readBuildInfo called = %v, want %v", called, tc.wantReadCalled)
			}
		})
	}
}

// images/e2e-runner/Dockerfile and .github/workflows/images.yml stay wired
// to the real internal/scenario.runnerCommit linker symbol so archived
// meta.json records the runner's commit in cluster runs (#92).
func TestE2ERunnerCommitWiring(t *testing.T) {
	wantSym := reflect.TypeFor[Result]().PkgPath() + ".runnerCommit"

	dfRaw, err := os.ReadFile("../../images/e2e-runner/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	df := string(dfRaw)
	start := strings.Index(df, "AS shipmind")
	if start < 0 {
		t.Fatal("images/e2e-runner/Dockerfile lacks AS shipmind stage")
	}
	stage := df[start:]
	if next := strings.Index(stage, "\nFROM "); next >= 0 {
		stage = stage[:next]
	}

	copyIdx := strings.Index(stage, "COPY internal ./internal")
	argIdx := strings.Index(stage, `ARG RUNNER_COMMIT=""`)
	buildIdx := strings.Index(stage, "go build ")
	if copyIdx < 0 || argIdx <= copyIdx || buildIdx <= argIdx {
		t.Errorf("shipmind stage must declare optional ARG RUNNER_COMMIT=\"\" after COPY internal and before go build:\n%s", stage)
	}
	wantFlag := `ldflags="$ldflags -X '` + wantSym + `=${RUNNER_COMMIT}'"`
	if !strings.Contains(stage, wantFlag) {
		t.Errorf("shipmind stage lacks %q:\n%s", wantFlag, stage)
	}
	if !strings.Contains(stage[buildIdx:], `-ldflags "$ldflags"`) {
		t.Errorf("shipmind stage go build must pass -ldflags \"$ldflags\":\n%s", stage[buildIdx:])
	}
	if strings.Contains(stage, `test -n "$RUNNER_COMMIT"`) {
		t.Errorf("RUNNER_COMMIT must be optional so local builds without it succeed:\n%s", stage)
	}

	wfRaw, err := os.ReadFile("../../.github/workflows/images.yml")
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				ID   string            `yaml:"id"`
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(wfRaw, &wf); err != nil {
		t.Fatalf("parse images.yml: %v", err)
	}
	job, ok := wf.Jobs["e2e-runner"]
	if !ok {
		t.Fatal("images.yml lacks e2e-runner job")
	}
	var buildWith map[string]string
	for _, step := range job.Steps {
		if step.ID == "build" {
			buildWith = step.With
			break
		}
	}
	if buildWith == nil {
		t.Fatal("images.yml e2e-runner job lacks build step")
	}
	if buildWith["file"] != "images/e2e-runner/Dockerfile" {
		t.Errorf("e2e-runner build file = %q, want images/e2e-runner/Dockerfile", buildWith["file"])
	}
	var argLines []string
	for line := range strings.SplitSeq(buildWith["build-args"], "\n") {
		if s := strings.TrimSpace(line); s != "" {
			argLines = append(argLines, s)
		}
	}
	for _, want := range []string{"${{ steps.args.outputs.list }}", "RUNNER_COMMIT=${{ github.sha }}"} {
		if !slices.Contains(argLines, want) {
			t.Errorf("e2e-runner build-args %q lacks %q", argLines, want)
		}
	}
}
