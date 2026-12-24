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

package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/go-steer/shipmind/internal/agent"
	"github.com/go-steer/shipmind/internal/cluster"
	"github.com/go-steer/shipmind/internal/env"
)

// Where switchboard's agent Secret lives, and what reads it: the
// Deployment in deploy/switchboard/slack mounts config.json and
// triage.yaml, takes token as the agent's bearer, and (when
// slack.alertChannel is set) takes ingress-token as its outbound HTTP
// ingress bearer, matching ate-credentials/switchboard-ingress.
const (
	SwitchboardNamespace     = "switchboard"
	Switchboard              = "switchboard"
	SwitchboardSecret        = "switchboard-agent"   // keys: config.json, triage.yaml, token[, ingress-token]
	CredentialsNamespace     = "ate-credentials"     // Substrate's kubernetes-secrets credential provider namespace
	SwitchboardIngressSecret = "switchboard-ingress" // key: token
)

// Where substrate-scope's attach token Secret lives, and what reads it:
// the Deployment in deploy/profiles/substrate/scope mounts key "token"
// (optionally) at /run/attach/token at startup to enable its attach
// proxy (Wake button and embedded mast-web UI).
const (
	ScopeNamespace    = "substrate-scope"
	Scope             = "substrate-scope"
	ScopeAttachSecret = "substrate-scope-attach" //nolint:gosec // G101: Kubernetes Secret name, not a credential (key: token)
)

// secretWrite is a Secret up writes because the cluster's copy is missing
// or differs: its data, and why. Deployments that read it only at startup
// are startup readers (readers), restarted when they run on an older copy.
type secretWrite struct {
	Namespace, Name string
	Data            map[string][]byte
	Why             string
}

func (w secretWrite) what() string { return "secret " + w.Namespace + "/" + w.Name }

// diffData names the keys whose values differ between want and live,
// without a value: "missing", or "differs (keys a, b)". Empty if equal.
func diffData(live map[string][]byte, found bool, want map[string][]byte) string {
	if !found {
		return "missing"
	}
	var keys []string
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if !bytes.Equal(live[k], want[k]) {
			keys = append(keys, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(live)) {
		if _, ok := want[k]; !ok {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	return "differs (keys " + strings.Join(keys, ", ") + ")"
}

// managedSecrets reads every `secrets` entry from Secret Manager and
// returns the ones the cluster lacks or holds different values for.
func managedSecrets(ctx context.Context, p *Plan, c cluster.Cluster) ([]secretWrite, error) {
	if len(p.Env.Secrets) == 0 {
		return nil, nil
	}
	if p.Secrets == nil {
		return nil, errors.New("shipmind.yaml lists secrets, but nothing reads Secret Manager")
	}
	var out []secretWrite
	for _, m := range p.Env.Secrets {
		want, err := fromSecretManager(ctx, p, m)
		if err != nil {
			return nil, err
		}
		live, found, err := c.Secret(ctx, m.Namespace(), m.Name())
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", m.Secret, err)
		}
		if d := diffData(live, found, want); d != "" {
			out = append(out, secretWrite{Namespace: m.Namespace(), Name: m.Name(), Data: want,
				Why: d + " against Secret Manager"})
		}
	}
	return out, nil
}

func fromSecretManager(ctx context.Context, p *Plan, m env.ManagedSecret) (map[string][]byte, error) {
	project := m.Project
	if project == "" {
		project = p.Env.Agent.Project
	}
	data := map[string][]byte{}
	for _, k := range slices.Sorted(maps.Keys(m.Keys)) {
		v, err := p.Secrets.Access(ctx, project, m.Keys[k])
		if err != nil {
			return nil, fmt.Errorf("secret %s, key %s: %w", m.Secret, k, err)
		}
		data[k] = v
	}
	return data, nil
}

// ingressToken checks whether slack.alertChannel requires an outbound
// ingress token and reads ate-credentials/switchboard-ingress when
// present. If alertChannel is set without a switchboard Deployment in
// the render, it fails before any write.
func ingressToken(ctx context.Context, p *Plan, c cluster.Cluster) (token string, wanted, found bool, err error) {
	if p.Env.Slack == nil || p.Env.Slack.AlertChannel == "" {
		return "", false, false, nil
	}
	if _, ok := p.Objects.Find("Deployment", SwitchboardNamespace, Switchboard); !ok {
		return "", false, false, fmt.Errorf("slack.alertChannel is set, but the render has no Deployment %s/%s (include deploy/switchboard/slack)", SwitchboardNamespace, Switchboard)
	}
	data, ok, err := c.Secret(ctx, CredentialsNamespace, SwitchboardIngressSecret)
	if err != nil {
		return "", true, false, fmt.Errorf("secret %s/%s: %w", CredentialsNamespace, SwitchboardIngressSecret, err)
	}
	if !ok || len(data["token"]) == 0 {
		return "", true, false, nil
	}
	tok := string(data["token"])
	if err := (agent.Tokens{Attach: tok}).CheckAttach(); err != nil {
		return "", true, false, fmt.Errorf("secret %s/%s: ingress token: want 32 to 128 lowercase hex characters", CredentialsNamespace, SwitchboardIngressSecret)
	}
	return tok, true, true, nil
}

// switchboardSecret returns switchboard's agent Secret if the render runs
// switchboard and the cluster's copy is missing or differs: its
// configuration and the agent's task template for conversations (the
// chat bundle), rendered with the agent's tokens like lookout's, the
// attach token as its bearer, and (when ingressTok is non-empty) the
// outbound HTTP ingress bearer token.
func switchboardSecret(ctx context.Context, p *Plan, c cluster.Cluster, t agent.Tokens, ingressTok string) (*secretWrite, error) {
	if _, ok := p.Objects.Find("Deployment", SwitchboardNamespace, Switchboard); !ok {
		return nil, nil
	}
	cfg, err := agent.SwitchboardConfig(p.Root, p.Env)
	if err != nil {
		return nil, err
	}
	task, err := agent.ChatTask(p.Root, p.Env, t)
	if err != nil {
		return nil, err
	}
	want := map[string][]byte{"config.json": cfg, "triage.yaml": task, "token": []byte(t.Attach)}
	if ingressTok != "" {
		want["ingress-token"] = []byte(ingressTok)
	}
	live, found, err := c.Secret(ctx, SwitchboardNamespace, SwitchboardSecret)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", SwitchboardNamespace, SwitchboardSecret, err)
	}
	d := diffData(live, found, want)
	if d == "" {
		return nil, nil
	}
	return &secretWrite{Namespace: SwitchboardNamespace, Name: SwitchboardSecret, Data: want,
		Why: d + " against the render"}, nil
}

// scopeAttachSecret returns substrate-scope's attach token Secret if the
// render deploys substrate-scope and the cluster's copy is missing or
// differs from the agent's attach token.
func scopeAttachSecret(ctx context.Context, p *Plan, c cluster.Cluster, t agent.Tokens, haveTokens bool) (*secretWrite, error) {
	if _, ok := p.Objects.Find("Deployment", ScopeNamespace, Scope); !ok {
		return nil, nil
	}
	for _, m := range p.Env.Secrets {
		if m.Namespace() == ScopeNamespace && m.Name() == ScopeAttachSecret {
			return nil, fmt.Errorf("shipmind.yaml secrets lists %s/%s, which shipmind now mirrors from %s/%s; remove that secrets entry",
				ScopeNamespace, ScopeAttachSecret, Namespace, TokensSecret)
		}
	}
	want := map[string][]byte{"token": []byte("\x00")}
	if haveTokens {
		want["token"] = []byte(t.Attach)
	}
	live, found, err := c.Secret(ctx, ScopeNamespace, ScopeAttachSecret)
	if err != nil {
		return nil, fmt.Errorf("secret %s/%s: %w", ScopeNamespace, ScopeAttachSecret, err)
	}
	d := diffData(live, found, want)
	if d == "" {
		return nil, nil
	}
	return &secretWrite{
		Namespace: ScopeNamespace,
		Name:      ScopeAttachSecret,
		Data:      want,
		Why:       d + " against agent-tokens",
	}, nil
}

// secretStatus compares managed, ingress, switchboard, audit, and
// substrate-scope Secrets against the cluster and reports differences via add.
func secretStatus(ctx context.Context, p *Plan, c cluster.Cluster, t agent.Tokens, haveTokens bool, add func(what, detail string)) error {
	managed, err := managedSecrets(ctx, p, c)
	if err != nil {
		return err
	}
	for _, w := range managed {
		add(w.what(), w.Why)
	}
	ingTok, ingWanted, ingFound, err := ingressToken(ctx, p, c)
	if err != nil {
		return err
	}
	if ingWanted && !ingFound {
		add("secret "+CredentialsNamespace+"/"+SwitchboardIngressSecret, "missing (up generates switchboard's outbound ingress token)")
		ingTok = "\x00"
	}
	if haveTokens {
		sw, err := switchboardSecret(ctx, p, c, t, ingTok)
		if err != nil {
			return err
		}
		if sw != nil {
			add(sw.what(), sw.Why)
		}
	}
	if aud, err := auditSecret(ctx, p, c, t, haveTokens, ingTok); err != nil {
		return err
	} else if aud != nil {
		add(aud.what(), aud.Why)
	}
	if scopeSec, err := scopeAttachSecret(ctx, p, c, t, haveTokens); err != nil {
		return err
	} else if scopeSec != nil {
		add(scopeSec.what(), scopeSec.Why)
	}
	return nil
}

// writeSecrets applies each Secret, or in a dry run says it would; a
// Secret in a namespace the run creates can't be validated by a dry run.
func writeSecrets(ctx context.Context, c cluster.Cluster, ws []secretWrite, pending map[string]bool, dryRun bool, log func(string, ...any)) error {
	for _, w := range ws {
		if dryRun && pending[w.Namespace] {
			log("%s would be written (%s), in namespace %s, which the run creates (not validated; dry run)", w.what(), w.Why, w.Namespace)
			continue
		}
		if err := c.ApplySecret(ctx, cluster.SecretManifest(w.Namespace, w.Name, w.Data), dryRun); err != nil {
			return fmt.Errorf("%s: %w", w.what(), err)
		}
		log("%s written (%s)%s", w.what(), w.Why, dry(dryRun))
	}
	return nil
}

// readers returns every startup reader of p: the fixed ones, switchboard
// and substrate-scope when the render runs them, and the Deployments
// each managed Secret names under restart.
func readers(p *Plan) []startupReader {
	rs := slices.Clone(startupReaders)
	if _, ok := p.Objects.Find("Deployment", SwitchboardNamespace, Switchboard); ok {
		rs = append(rs, startupReader{Kind: "secret", Namespace: SwitchboardNamespace, Name: SwitchboardSecret,
			Deployment: Switchboard, What: "its configuration and agent template"})
	}
	if _, ok := p.Objects.Find("Deployment", ScopeNamespace, Scope); ok {
		rs = append(rs, startupReader{Kind: "secret", Namespace: ScopeNamespace, Name: ScopeAttachSecret,
			Deployment: Scope, What: "its attach token"})
	}
	for _, m := range p.Env.Secrets {
		for _, d := range m.Restart {
			rs = append(rs, startupReader{Kind: "secret", Namespace: m.Namespace(), Name: m.Name(),
				Deployment: d, What: "secret " + m.Name()})
		}
	}
	return rs
}
