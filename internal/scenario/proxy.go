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
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	// defaultProxyStartTimeout bounds waiting for `kubectl ate proxy actor` to
	// mint its router client certificate (Substrate's PodCertificateRequest
	// wait is 2m) and print its listening address.
	defaultProxyStartTimeout = 150 * time.Second
	// defaultMaxProxies caps how many concurrent per-actor proxies stay open at
	// once so inspecting historical tasks on a busy cluster stays bounded.
	defaultMaxProxies = 8
	// proxyStopGrace bounds waiting for SIGTERM before SIGKILL on shutdown.
	proxyStopGrace = 2 * time.Second
	// proxyErrWait bounds waiting for the stderr scanner goroutine to read a
	// CONNECT rejection line that kubectl-ate wrote right before closing TCP.
	proxyErrWait = 100 * time.Millisecond
	// proxyActorPort maps an ephemeral local loopback port to port 80 inside
	// the actor, where ax-task-runner serves HTTP pass-through to core-agent.
	proxyActorPort = "0:80"
	// maxProxyStartupLines caps stderr lines retained if proxy startup fails.
	maxProxyStartupLines = 20
)

var errProxyClosed = errors.New("actor proxy closed")

// ProxyHandle is one running per-actor `kubectl ate proxy actor` tunnel.
type ProxyHandle struct {
	// Base is the local plain-HTTP URL ("http://127.0.0.1:<port>").
	Base string
	// Close stops the proxy and waits for it to exit. Safe to call repeatedly.
	Close func() error
	// Done, if non-nil, is closed once the proxy process has exited.
	Done <-chan struct{}
	// LastErrorSince, if non-nil, returns the most recent stderr line the proxy
	// logged at or after since (for example a router CONNECT denial), waiting
	// briefly for any in-flight stderr pipe read if needed.
	LastErrorSince func(ctx context.Context, since time.Time) string
}

// ProxyStarter starts one `kubectl ate proxy actor` tunnel for actor in
// atespace against kubeContext.
type ProxyStarter func(ctx context.Context, kubeContext, atespace, actor string) (*ProxyHandle, error)

// ActorProxy manages per-actor `kubectl ate proxy actor` tunnels for
// workstation scenario runs, starting a tunnel on demand once an actor's task
// name is known and shutting every tunnel down on Close.
type ActorProxy struct {
	// Context is the kubeconfig context (required; shipmind never uses the
	// current context).
	Context string
	// Atespace is the agents' ax atespace (required).
	Atespace string
	// Bin is the kubectl binary; empty means "kubectl".
	Bin string
	// StartTimeout bounds waiting for one proxy to report ready (default 2m30s).
	StartTimeout time.Duration
	// MaxProxies bounds concurrent open actor proxies (default 8).
	MaxProxies int
	// Start overrides launching one proxy subprocess; tests replace it.
	Start ProxyStarter
	// Log receives lifecycle lines when proxies start or stop.
	Log func(format string, args ...any)

	mu         sync.Mutex
	closed     bool
	baseCtx    context.Context
	baseCancel context.CancelFunc
	proxies    map[string]*proxyEntry
	order      []string
	startWG    sync.WaitGroup
}

type proxyEntry struct {
	starting chan struct{}
	ready    bool
	handle   *ProxyHandle
	err      error
}

func (p *ActorProxy) ensureInitLocked() {
	if p.baseCtx == nil {
		p.baseCtx, p.baseCancel = context.WithCancel(context.Background())
	}
	if p.proxies == nil {
		p.proxies = map[string]*proxyEntry{}
	}
}

func (p *ActorProxy) startTimeout() time.Duration {
	if p.StartTimeout > 0 {
		return p.StartTimeout
	}
	return defaultProxyStartTimeout
}

func (p *ActorProxy) maxProxies() int {
	if p.MaxProxies > 0 {
		return p.MaxProxies
	}
	return defaultMaxProxies
}

func (p *ActorProxy) logf(format string, args ...any) {
	if p.Log != nil {
		p.Log(format, args...)
	}
}

func handleAlive(h *ProxyHandle) bool {
	if h == nil {
		return false
	}
	if h.Done == nil {
		return true
	}
	select {
	case <-h.Done:
		return false
	default:
		return true
	}
}

func closeHandle(h *ProxyHandle) error {
	if h == nil || h.Close == nil {
		return nil
	}
	return h.Close()
}

func (p *ActorProxy) touchOrderLocked(task string) {
	p.order = slices.DeleteFunc(p.order, func(s string) bool { return s == task })
	p.order = append(p.order, task)
}

func (p *ActorProxy) removeOrderLocked(task string) {
	p.order = slices.DeleteFunc(p.order, func(s string) bool { return s == task })
}

// BaseFor returns the local plain-HTTP base URL for task (whose Substrate actor
// shares the task's name), starting a `kubectl ate proxy actor` tunnel on first
// use or after an unexpected exit.
func (p *ActorProxy) BaseFor(ctx context.Context, task string) (string, error) {
	if p.Context == "" {
		return "", errors.New("actor proxy: kube context is required")
	}
	if p.Atespace == "" {
		return "", errors.New("actor proxy: atespace is required")
	}
	if task == "" {
		return "", errors.New("actor proxy: actor name is required")
	}

	var stale *ProxyHandle
	defer func() {
		_ = closeHandle(stale)
	}()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return "", errProxyClosed
	}
	p.ensureInitLocked()

	entry, ok := p.proxies[task]
	if ok && entry.ready {
		if handleAlive(entry.handle) {
			p.touchOrderLocked(task)
			base := entry.handle.Base
			p.mu.Unlock()
			return base, nil
		}
		delete(p.proxies, task)
		p.removeOrderLocked(task)
		stale = entry.handle
		ok = false
	}

	if !ok {
		entry = &proxyEntry{starting: make(chan struct{})}
		p.proxies[task] = entry
		p.startWG.Add(1)
		baseCtx := p.baseCtx
		starter := p.Start
		if starter == nil {
			starter = p.startKubectlAteProxy
		}
		go p.runStart(baseCtx, starter, task, entry)
	}
	p.mu.Unlock()

	select {
	case <-entry.starting:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if entry.err != nil {
		return "", entry.err
	}
	return entry.handle.Base, nil
}

// runStart executes one single-flight proxy startup decoupled from any single
// caller's context (bounded by baseCtx on Close and p.startTimeout), ensuring
// short-deadline callers like Events/Usage cannot abort a shared startup and
// Close waits for cleanup via startWG.
func (p *ActorProxy) runStart(baseCtx context.Context, starter ProxyStarter, task string, entry *proxyEntry) {
	defer p.startWG.Done()

	startCtx, startCancel := context.WithTimeout(baseCtx, p.startTimeout())
	handle, err := starter(startCtx, p.Context, p.Atespace, task)
	startCancel()

	if err == nil && (handle == nil || handle.Base == "") {
		err = fmt.Errorf("actor proxy %s: starter returned no base URL", task)
	}

	var (
		toClose    []*ProxyHandle
		loggedBase string
	)
	p.mu.Lock()
	switch {
	case err != nil:
		entry.err = err
		if p.proxies[task] == entry {
			delete(p.proxies, task)
		}
	case p.closed:
		entry.err = errProxyClosed
		if p.proxies[task] == entry {
			delete(p.proxies, task)
		}
		toClose = append(toClose, handle)
	default:
		entry.handle = handle
		entry.ready = true
		loggedBase = handle.Base
		p.touchOrderLocked(task)
		for len(p.order) > p.maxProxies() {
			victim := p.order[0]
			p.order = p.order[1:]
			if victim == task {
				continue
			}
			if ve, ok := p.proxies[victim]; ok && ve.ready {
				delete(p.proxies, victim)
				toClose = append(toClose, ve.handle)
			}
		}
	}
	p.mu.Unlock()

	for _, h := range toClose {
		_ = closeHandle(h)
	}
	if loggedBase != "" {
		p.logf("proxy: %s -> %s/%s", loggedBase, p.Atespace, task)
	}
	close(entry.starting)
}

// LastErrorSince returns the most recent stderr line logged by task's proxy at
// or after since, or empty when none is recorded.
func (p *ActorProxy) LastErrorSince(ctx context.Context, task string, since time.Time) string {
	p.mu.Lock()
	entry := p.proxies[task]
	var fn func(context.Context, time.Time) string
	if entry != nil && entry.ready && entry.handle != nil {
		fn = entry.handle.LastErrorSince
	}
	p.mu.Unlock()
	if fn == nil {
		return ""
	}
	return fn(ctx, since)
}

// Close cancels any in-flight proxy startups, waits for them to stop, and
// closes every open actor proxy.
func (p *ActorProxy) Close() error {
	p.mu.Lock()
	p.closed = true
	cancel := p.baseCancel
	handles := make([]*ProxyHandle, 0, len(p.proxies))
	for name, entry := range p.proxies {
		if entry.ready && entry.handle != nil {
			handles = append(handles, entry.handle)
		}
		delete(p.proxies, name)
	}
	p.order = nil
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	var errs []error
	for _, h := range handles {
		if err := closeHandle(h); err != nil {
			errs = append(errs, err)
		}
	}
	p.startWG.Wait()
	return errors.Join(errs...)
}

// startKubectlAteProxy launches `kubectl ate proxy actor` for one actor and
// waits for its stderr readiness line ("Proxying 127.0.0.1:<port> -> ...").
func (p *ActorProxy) startKubectlAteProxy(ctx context.Context, kubeContext, atespace, actor string) (*ProxyHandle, error) {
	bin := p.Bin
	if bin == "" {
		bin = "kubectl"
	}
	// kubectl rejects flags before the plugin name ("ate"), so --context follows
	// "ate" and is parsed by kubectl-ate's root persistent flags.
	args := []string{
		"ate", "proxy", "actor", actor,
		"-a", atespace,
		"--context", kubeContext,
		"--address", "127.0.0.1",
		proxyActorPort,
	}
	cmd := exec.Command(bin, args...) //nolint:gosec // fixed kubectl binary and validated flags, no shell
	cmd.Stdout = io.Discard
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("kubectl ate proxy actor %s: stderr pipe: %w", actor, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("kubectl ate proxy actor %s: %w", actor, err)
	}

	readyCh := make(chan string, 1)
	done := make(chan struct{})
	var (
		errMu        sync.Mutex
		startupLines []string
		lastErr      string
		lastErrAt    time.Time
		errNotify    = make(chan struct{})
		waitErr      error
	)

	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 16*1024), 256*1024)
		ready := false
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			if !ready {
				if base, ok := parseProxyReady(line); ok {
					ready = true
					readyCh <- base
					continue
				}
				errMu.Lock()
				if len(startupLines) < maxProxyStartupLines {
					startupLines = append(startupLines, line)
				}
				errMu.Unlock()
				continue
			}
			errMu.Lock()
			lastErr, lastErrAt = line, time.Now()
			close(errNotify)
			errNotify = make(chan struct{})
			errMu.Unlock()
		}
		if sc.Err() != nil {
			// Drain remaining stderr before cmd.Wait per os/exec.Cmd.StderrPipe
			// so an oversized line cannot leave the child blocked on a full pipe.
			_, _ = io.Copy(io.Discard, stderr)
		}
		werr := cmd.Wait()
		errMu.Lock()
		waitErr = werr
		errMu.Unlock()
	}()

	var closeOnce sync.Once
	stop := func() error {
		closeOnce.Do(func() {
			stopProcess(cmd, done)
		})
		return nil
	}

	select {
	case base := <-readyCh:
		return &ProxyHandle{
			Base:  base,
			Close: stop,
			Done:  done,
			LastErrorSince: func(wctx context.Context, since time.Time) string {
				errMu.Lock()
				if lastErr != "" && !lastErrAt.Before(since) {
					got := lastErr
					errMu.Unlock()
					return got
				}
				ch := errNotify
				errMu.Unlock()

				timer := time.NewTimer(proxyErrWait)
				defer timer.Stop()
				select {
				case <-ch:
				case <-done:
				case <-wctx.Done():
				case <-timer.C:
				}
				errMu.Lock()
				defer errMu.Unlock()
				if lastErr == "" || lastErrAt.Before(since) {
					return ""
				}
				return lastErr
			},
		}, nil
	case <-done:
		errMu.Lock()
		lines, werr := slices.Clone(startupLines), waitErr
		errMu.Unlock()
		return nil, formatProxyStartError(actor, lines, werr)
	case <-ctx.Done():
		_ = stop()
		errMu.Lock()
		lines := slices.Clone(startupLines)
		errMu.Unlock()
		if detail := strings.Join(lines, "; "); detail != "" {
			return nil, fmt.Errorf("kubectl ate proxy actor %s: %w: %s", actor, ctx.Err(), detail)
		}
		return nil, fmt.Errorf("kubectl ate proxy actor %s: %w", actor, ctx.Err())
	}
}

// parseProxyReady parses kubectl-ate's readiness line on stderr:
//
//	Proxying 127.0.0.1:<port> -> <atespace>/<actor>:<remotePort>
//
// Only loopback addresses are accepted so a malformed line can never direct the
// agent's attach token off-host.
func parseProxyReady(line string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(line), "Proxying ")
	if !ok {
		return "", false
	}
	addr, target, ok := strings.Cut(rest, " -> ")
	if !ok || strings.TrimSpace(target) == "" {
		return "", false
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return "", false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	return "http://" + net.JoinHostPort(host, portStr), true
}

func formatProxyStartError(actor string, lines []string, waitErr error) error {
	detail := strings.Join(lines, "; ")
	hint := ""
	if strings.Contains(detail, `unknown command "ate"`) {
		hint = " (is kubectl-ate installed on PATH?)"
	}
	switch {
	case waitErr != nil && detail != "":
		return fmt.Errorf("kubectl ate proxy actor %s: %w: %s%s", actor, waitErr, detail, hint)
	case waitErr != nil:
		return fmt.Errorf("kubectl ate proxy actor %s: %w%s", actor, waitErr, hint)
	case detail != "":
		return fmt.Errorf("kubectl ate proxy actor %s exited before listening: %s%s", actor, detail, hint)
	default:
		return fmt.Errorf("kubectl ate proxy actor %s exited before listening", actor)
	}
}

func stopProcess(cmd *exec.Cmd, done <-chan struct{}) {
	if cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(proxyStopGrace)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-done
	}
}
