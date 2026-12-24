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

// Package env reads an environment's shipmind.yaml: the values a
// deployment needs that kustomize can't carry, next to the overlay's
// kustomization.yaml.
//
// An environment is an overlay directory holding a kustomization.yaml
// (which references a shipmind profile at a full commit SHA) and a
// shipmind.yaml (this package): the kube context every command runs
// against, the agent's settings for the ax task template and Workspace,
// the environment's Slack app names, and the changes `shipmind status`
// should expect.
package env

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// FileName is the environment file's name inside an overlay directory.
const FileName = "shipmind.yaml"

// Env is a parsed shipmind.yaml.
type Env struct {
	// Context is the kube context every command passes explicitly. The
	// current context is never used.
	Context string `yaml:"context"`
	// Agent configures the ax task template and Workspace.
	Agent Agent `yaml:"agent"`
	// Substrate, when set, says which Substrate build the cluster should
	// run; status checks its workloads against it.
	Substrate *Substrate `yaml:"substrate,omitempty"`
	// Slack, when set, names the environment's Slack app, which
	// `shipmind slack-app` prints switchboard's app manifest for.
	Slack *Slack `yaml:"slack,omitempty"`
	// Audits, when set, configures scheduled `lookout audit` and
	// `leeway report` posture sweeps on the substrate profile (#127).
	Audits *Audits `yaml:"audits,omitempty"`
	// Secrets are Kubernetes Secrets whose values live in Secret Manager:
	// `shipmind up` copies them in, and `status` compares them, never
	// printing a value.
	Secrets []ManagedSecret `yaml:"secrets,omitempty"`
	// Expect lists changes `shipmind status` reports as expected rather
	// than as drift, each with the reason: Kubernetes objects by the ID
	// kubectl diff gives them ("apps.v1.Deployment.ax-system.ax-redis"),
	// and the agent's objects as status names them ("secret
	// lookout-ax/lookout-ax-agent", "workspace <atespace>/<name>",
	// "deployment lookout-ax/lookout-ax", "substrate
	// DaemonSet/ate-system/atelet").
	Expect []Expected `yaml:"expect,omitempty"`

	// Dir is the overlay directory the file was read from.
	Dir string `yaml:"-"`
}

// Agent holds the values the agent's ax objects are rendered with.
type Agent struct {
	// Atespace is the ax atespace the Workspace and every task live in.
	Atespace string `yaml:"atespace"`
	// Project is the Google Cloud project the agent's Google calls bill to.
	Project string `yaml:"project"`
	// Workspace names the ax Workspace mounted into every task.
	Workspace string `yaml:"workspace"`
	// IncidentImage is the core-agent image (images/agent), pinned by
	// digest, that lookout's incidents run.
	IncidentImage string `yaml:"incidentImage"`
	// ChatImage, when set, is the core-agent image (images/agent),
	// pinned by digest, that switchboard's threads run. Required when
	// deploying switchboard, running a canary, or enabling chat VCS.
	ChatImage string `yaml:"chatImage,omitempty"`
	// Model, when set, is the default model ID passed to core-agent
	// (--model) across all tasks (incidents, watchboard, chat, and
	// audit) when a role-specific override is unset. Empty defaults to
	// DefaultModel (gemini-helium).
	Model string `yaml:"model,omitempty"`
	// IncidentModel, when set, overrides Model for lookout's
	// per-incident gke-triage-f tasks.
	IncidentModel string `yaml:"incidentModel,omitempty"`
	// ChatModel, when set, overrides Model for switchboard's gke-chat
	// threads and scheduled audit auto-PR tasks.
	ChatModel string `yaml:"chatModel,omitempty"`
	// WatchboardModel, when set, overrides Model for lookout's
	// per-cluster gke-watchboard tasks.
	WatchboardModel string `yaml:"watchboardModel,omitempty"`
	// IdleSuspendAfter is how long a task may go without requests before
	// ax suspends it (its spec.idle.suspendAfter), as a Go duration from 1m
	// to 20m; empty is DefaultIdleSuspendAfter (10m). Shorter frees worker
	// slots sooner, at the cost of more suspend and resume cycles (a warm
	// resume takes about two seconds). ax counts only requests, so a turn
	// must not outlast it with nothing connected: the incident profile caps a
	// turn at 150s (max_wallclock_seconds), raised to 240s when
	// agent.vcs.incidentAutoPR is true (which requires idleSuspendAfter >= 5m),
	// and switchboard holds its event stream open through a chat turn, which
	// counts. The 20m ceiling keeps the scenarios' 25m limits.suspend
	// reachable. It reaches new tasks only: a task keeps the template it was
	// created from.
	IdleSuspendAfter string `yaml:"idleSuspendAfter,omitempty"`
	// Clusters configures the agent's home cluster context and live cluster
	// discovery scope (#104).
	Clusters Clusters `yaml:"clusters"`
	// VCS, when set, enables core-agent's vcs_* tools and the
	// propose-change GitOps specialist on the chat agent (when
	// agent.chatImage is set) and, when incidentAutoPR is true, on
	// autonomous lookout incidents, with the GitHub credential injected
	// at Substrate's egress gateway from ate-credentials/<Secret>.
	VCS *VCS `yaml:"vcs,omitempty"`
}

// VCS configures the agent's GitHub repositories, egress-injected
// credential Secret, whether lookout incidents open pull requests
// autonomously, and whether Slack chat opens pull requests without
// interactive approval prompts.
type VCS struct {
	// Secret is the Secret name in ate-credentials carrying keys "bearer"
	// (injected on api.github.com) and "basic" (injected on github.com).
	Secret string `yaml:"secret"`
	// IncidentAutoPR, when true, equips autonomous lookout incident
	// tasks with propose-change so concrete GitOps manifest fixes open
	// pull requests automatically.
	IncidentAutoPR bool `yaml:"incidentAutoPR,omitempty"`
	// ChatAutoApprove, when true (with agent.chatImage), allowlists
	// vcs_publish and vcs_propose in chat-config.json so the Slack agent
	// pushes topic branches and opens pull requests without interactive
	// Slack approval prompts.
	ChatAutoApprove bool `yaml:"chatAutoApprove,omitempty"`
	// Repositories lists the GitHub repositories ("<owner>/<repo>") the
	// propose-change specialist may clone, commit, push a branch to and
	// open a pull request on.
	Repositories []Repository `yaml:"repositories"`
}

// Repository is one GitHub repository in Agent.VCS.
type Repository struct {
	Repository string `yaml:"repository"`
	BaseBranch string `yaml:"baseBranch,omitempty"`
}

// Base is the repository's base branch, defaulting to "main".
func (r Repository) Base() string {
	if r.BaseBranch == "" {
		return "main"
	}
	return r.BaseBranch
}

// Substrate describes the installed Substrate build. Substrate's
// installer applies it, not a render, so kubectl diff never sees it;
// status checks it against this instead.
type Substrate struct {
	// Images is the repository Substrate's own images come from, and Tag
	// the tag they all carry (Substrate's installer installs one tag).
	Images string `yaml:"images"`
	Tag    string `yaml:"tag"`
	// Digests pins each of Substrate's own images by name ("atelet"):
	// a tag can be republished, a digest can't.
	Digests map[string]string `yaml:"digests"`
	// Namespaces are where its workloads run.
	Namespaces []string `yaml:"namespaces"`
	// Workloads lists every workload those namespaces must hold, as
	// "<Kind>/<namespace>/<name>". A missing one, or one not listed, is
	// drift.
	Workloads []string `yaml:"workloads"`
}

// Slack names an environment's Slack app. Each environment gets its own
// app, so several can share one workspace.
type Slack struct {
	// App is the app's name and its bot's display name.
	App string `yaml:"app"`
	// Command is the app's slash command. switchboard ignores the
	// command word, but two apps in one workspace can't share it.
	Command string `yaml:"command"`
	// Description, when set, replaces switchboard's description of the
	// app.
	Description string `yaml:"description,omitempty"`
	// AlertChannel, when set, is the Slack channel ID ("C..." or "G...")
	// where autonomous lookout incidents and posture audits post their
	// diagnosis (and pull request URL, when opened) through
	// switchboard's outbound HTTP ingress.
	AlertChannel string `yaml:"alertChannel,omitempty"`
}

// ManagedSecret is a Kubernetes Secret copied from Secret Manager.
type ManagedSecret struct {
	// Secret is the Kubernetes Secret, "<namespace>/<name>".
	Secret string `yaml:"secret"`
	// Project holds the Secret Manager secrets; empty means agent.project.
	Project string `yaml:"project,omitempty"`
	// Keys maps each of the Secret's keys to a Secret Manager secret,
	// whose latest version is its value.
	Keys map[string]string `yaml:"keys"`
	// Restart names Deployments in the Secret's namespace that read it
	// only at startup (as environment variables), restarted when up
	// changes it.
	Restart []string `yaml:"restart,omitempty"`
}

// Namespace and Name split Secret.
func (m ManagedSecret) Namespace() string { ns, _, _ := strings.Cut(m.Secret, "/"); return ns }
func (m ManagedSecret) Name() string      { _, n, _ := strings.Cut(m.Secret, "/"); return n }

// DefaultModel is the model ID rendered into core-agent task templates when
// neither agent.model nor a role-specific model override is set.
const DefaultModel = "gemini-helium"

// EffectiveModel returns agent.model, or DefaultModel when unset.
func (a Agent) EffectiveModel() string {
	if a.Model == "" {
		return DefaultModel
	}
	return a.Model
}

// EffectiveIncidentModel returns the model ID for gke-triage-f incident tasks:
// agent.incidentModel, falling back to agent.model, then DefaultModel.
func (a Agent) EffectiveIncidentModel() string {
	if a.IncidentModel != "" {
		return a.IncidentModel
	}
	return a.EffectiveModel()
}

// EffectiveChatModel returns the model ID for gke-chat (and audit) tasks:
// agent.chatModel, falling back to agent.model, then DefaultModel.
func (a Agent) EffectiveChatModel() string {
	if a.ChatModel != "" {
		return a.ChatModel
	}
	return a.EffectiveModel()
}

// EffectiveWatchboardModel returns the model ID for gke-watchboard tasks:
// agent.watchboardModel, falling back to agent.model, then DefaultModel.
func (a Agent) EffectiveWatchboardModel() string {
	if a.WatchboardModel != "" {
		return a.WatchboardModel
	}
	return a.EffectiveModel()
}

// ValidModelID reports whether s is a well-formed model identifier safe to
// pass as --model=<id> and render into YAML task templates.
func ValidModelID(s string) bool {
	return modelIDRE.MatchString(s)
}

// DefaultIdleSuspendAfter is a task's idle timeout when agent.idleSuspendAfter
// is unset.
const DefaultIdleSuspendAfter = "10m"

// IdleSuspend is the task idle timeout to render: agent.idleSuspendAfter, or
// the default.
func (a Agent) IdleSuspend() string {
	if a.IdleSuspendAfter == "" {
		return DefaultIdleSuspendAfter
	}
	return a.IdleSuspendAfter
}

// Expected is a change `shipmind status` should not count as drift.
type Expected struct {
	Object string `yaml:"object"`
	Reason string `yaml:"reason"`
}

var (
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	projectRE   = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	clusterPath = regexp.MustCompile(`^projects/[a-z][a-z0-9-]{4,28}[a-z0-9]/locations/[a-z]+-[a-z]+[0-9]+(-[a-z])?/clusters/[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	digestRef   = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	digestOnly  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	kubectlID   = regexp.MustCompile(`^[A-Za-z0-9.-]+\.[A-Za-z0-9]+\.[A-Za-z0-9-.]*\.[a-z0-9.-]+$`)
	secretKey   = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)
	smName      = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,255}$`)
	slackApp    = regexp.MustCompile(`^[^\x00-\x1f]{1,35}$`)
	slashCmd    = regexp.MustCompile(`^/[a-z0-9][a-z0-9_-]{0,30}$`)
	slackChanRE = regexp.MustCompile(`^[CG][A-Z0-9]{6,20}$`)
	agentID     = regexp.MustCompile(`^((secret|workspace|deployment) [a-z0-9-]+/[a-z0-9.-]+|(substrate|rollout) [A-Za-z]+/[a-z0-9-]+/[a-z0-9.-]+|scope (access|project/[a-z][a-z0-9-]{4,28}[a-z0-9](/[a-z]+-[a-z]+[0-9]+(-[a-z])?)?|fleet/[a-z][a-z0-9-]{4,28}[a-z0-9]))$`)
	repoSegRE   = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9_.-]*$`)
	branchRE    = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	modelIDRE   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

func validGitHubRepo(s string) bool {
	owner, repo, ok := strings.Cut(s, "/")
	if !ok || strings.Contains(repo, "/") || !repoSegRE.MatchString(owner) || !repoSegRE.MatchString(repo) {
		return false
	}
	if owner == "." || owner == ".." || repo == "." || repo == ".." {
		return false
	}
	if strings.HasSuffix(strings.ToLower(repo), ".git") {
		return false
	}
	switch strings.ToLower(owner) {
	case "github.com", "www.github.com", "ssh.github.com", "api.github.com":
		return false
	}
	return true
}

func validBranch(s string) bool {
	return branchRE.MatchString(s) &&
		!strings.HasPrefix(s, "/") &&
		!strings.HasPrefix(s, "-") &&
		!strings.HasSuffix(s, "/") &&
		!strings.HasSuffix(s, ".lock") &&
		!strings.Contains(s, "//") &&
		!strings.Contains(s, "..")
}

// Load reads dir/shipmind.yaml and checks it.
func Load(dir string) (*Env, error) {
	p := filepath.Join(dir, FileName)
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	e, err := Parse(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if err := checkAuditFiles(dir, e); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	e.Dir = dir
	return e, nil
}

// Parse decodes and checks one shipmind.yaml document.
func Parse(r io.Reader) (*Env, error) {
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	var e Env
	if err := dec.Decode(&e); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("empty document")
		}
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one document")
	}
	if err := e.check(); err != nil {
		return nil, err
	}
	return &e, nil
}

func (e *Env) check() error {
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	if strings.TrimSpace(e.Context) == "" || strings.ContainsAny(e.Context, " \t\n") {
		fail("context %q: want a kube context name", e.Context)
	}
	a := e.Agent
	if !dnsLabel.MatchString(a.Atespace) {
		fail("agent.atespace %q: want a DNS label", a.Atespace)
	}
	if !projectRE.MatchString(a.Project) {
		fail("agent.project %q: want a Google Cloud project ID", a.Project)
	}
	if !dnsLabel.MatchString(a.Workspace) {
		fail("agent.workspace %q: want a DNS label", a.Workspace)
	}
	if !digestRef.MatchString(a.IncidentImage) {
		fail("agent.incidentImage %q: want an image pinned by digest", a.IncidentImage)
	}
	if a.ChatImage != "" && !digestRef.MatchString(a.ChatImage) {
		fail("agent.chatImage %q: want an image pinned by digest", a.ChatImage)
	}
	for _, m := range []struct {
		field, val string
	}{
		{"agent.model", a.Model},
		{"agent.incidentModel", a.IncidentModel},
		{"agent.chatModel", a.ChatModel},
		{"agent.watchboardModel", a.WatchboardModel},
	} {
		if m.val != "" && !ValidModelID(m.val) {
			fail("%s %q: want a model ID (letters, digits, '.', '_' or '-', starting with a letter or digit)", m.field, m.val)
		}
	}
	idleSuspend := 10 * time.Minute
	if a.IdleSuspendAfter != "" {
		d, err := time.ParseDuration(a.IdleSuspendAfter)
		if err != nil || d < time.Minute || d > 20*time.Minute {
			fail("agent.idleSuspendAfter %q: want a duration from 1m to 20m", a.IdleSuspendAfter)
		} else {
			idleSuspend = d
		}
	}
	checkClusters(a.Clusters, fail)
	e.checkVCS(idleSuspend, fail)
	e.checkAudits(idleSuspend, fail)
	if sub := e.Substrate; sub != nil {
		last := sub.Images[strings.LastIndex(sub.Images, "/")+1:]
		if sub.Images == "" || !strings.Contains(sub.Images, "/") || strings.ContainsAny(sub.Images, "@ \t") || strings.Contains(last, ":") {
			fail("substrate.images %q: want an image repository (a registry port is fine) with no tag or digest", sub.Images)
		}
		if len(sub.Digests) == 0 {
			fail("substrate.digests: want each of Substrate's images pinned by digest")
		}
		for name, d := range sub.Digests {
			if !dnsLabel.MatchString(name) || !digestOnly.MatchString(d) {
				fail("substrate.digests: %q: %q, want <image name>: sha256:<64 hex>", name, d)
			}
		}
		if len(sub.Workloads) == 0 {
			fail("substrate.workloads: want the workloads Substrate's namespaces must hold")
		}
		for i, w := range sub.Workloads {
			parts := strings.Split(w, "/")
			if len(parts) != 3 || !slices.Contains([]string{"Deployment", "DaemonSet", "StatefulSet"}, parts[0]) ||
				!slices.Contains(sub.Namespaces, parts[1]) || !dnsLabel.MatchString(parts[2]) {
				fail("substrate.workloads[%d] %q: want Deployment|DaemonSet|StatefulSet/<one of substrate.namespaces>/<name>", i, w)
			}
		}
		if sub.Tag == "" || strings.ContainsAny(sub.Tag, "@/: \t") {
			fail("substrate.tag %q: want an image tag", sub.Tag)
		}
		if len(sub.Namespaces) == 0 {
			fail("substrate.namespaces: want at least one namespace")
		}
		for i, ns := range sub.Namespaces {
			if !dnsLabel.MatchString(ns) {
				fail("substrate.namespaces[%d] %q: want a namespace name", i, ns)
			}
		}
	}
	if sl := e.Slack; sl != nil {
		if !slackApp.MatchString(sl.App) || strings.TrimSpace(sl.App) != sl.App {
			fail("slack.app %q: want a Slack app name (1 to 35 characters, no surrounding spaces)", sl.App)
		}
		if !slashCmd.MatchString(sl.Command) {
			fail("slack.command %q: want a slash command (/ then up to 31 lowercase letters, digits, - or _)", sl.Command)
		}
		if len([]rune(sl.Description)) > 140 || strings.ContainsAny(sl.Description, "\n\r") {
			fail("slack.description: want one line of at most 140 characters")
		}
		if sl.AlertChannel != "" && !slackChanRE.MatchString(sl.AlertChannel) {
			fail("slack.alertChannel %q: want a Slack channel ID (C... or G...)", sl.AlertChannel)
		}
	}
	managed := map[string]bool{}
	for i, m := range e.Secrets {
		ns, name, ok := strings.Cut(m.Secret, "/")
		if !ok || !dnsLabel.MatchString(ns) || !dnsLabel.MatchString(name) {
			fail("secrets[%d].secret %q: want <namespace>/<name>", i, m.Secret)
		}
		if managed[m.Secret] {
			fail("secrets: %q listed twice", m.Secret)
		}
		managed[m.Secret] = true
		if m.Project != "" && !projectRE.MatchString(m.Project) {
			fail("secrets[%d].project %q: want a Google Cloud project ID", i, m.Project)
		}
		if len(m.Keys) == 0 {
			fail("secrets[%d] (%s): want at least one key", i, m.Secret)
		}
		for k, v := range m.Keys {
			if !secretKey.MatchString(k) || !smName.MatchString(v) {
				fail("secrets[%d] (%s): key %q: %q, want <Secret key>: <Secret Manager secret name>", i, m.Secret, k, v)
			}
		}
		for _, d := range m.Restart {
			if !dnsLabel.MatchString(d) {
				fail("secrets[%d] (%s): restart %q: want a Deployment name", i, m.Secret, d)
			}
		}
	}
	objs := map[string]bool{}
	for i, x := range e.Expect {
		if !kubectlID.MatchString(x.Object) && !agentID.MatchString(x.Object) {
			fail("expect[%d].object %q: want a kubectl diff object ID like apps.v1.Deployment.ns.name, \"secret|workspace|deployment <namespace>/<name>\", \"substrate|rollout <Kind>/<namespace>/<name>\", or \"scope access|project/<project>[/<location>]|fleet/<project>\"", i, x.Object)
		}
		if objs[x.Object] {
			fail("expect: %q listed twice", x.Object)
		}
		objs[x.Object] = true
		if strings.TrimSpace(x.Reason) == "" {
			fail("expect[%d] (%s): say why the change is expected", i, x.Object)
		}
	}
	return errors.Join(errs...)
}

// Expected reports whether a change to the object with this kubectl diff
// ID is expected, and why.
func (e *Env) Expected(id string) (string, bool) {
	for _, x := range e.Expect {
		if x.Object == id {
			return x.Reason, true
		}
	}
	return "", false
}
