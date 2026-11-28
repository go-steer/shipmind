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
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestParseProxyReady(t *testing.T) {
	for _, tc := range []struct {
		line string
		want string
		ok   bool
	}{
		{"Proxying 127.0.0.1:43215 -> agents/lookout-0123456789abcdef:80", "http://127.0.0.1:43215", true},
		{"  Proxying [::1]:43215 -> agents/t1:80  ", "http://[::1]:43215", true},
		{"Proxying 192.168.1.5:43215 -> agents/t1:80", "", false},
		{"Proxying example.com:43215 -> agents/t1:80", "", false},
		{"Proxying 127.0.0.1:0 -> agents/t1:80", "", false},
		{"Proxying 127.0.0.1:65536 -> agents/t1:80", "", false},
		{"Proxying 127.0.0.1:abc -> agents/t1:80", "", false},
		{"Proxying 127.0.0.1:43215 -> ", "", false},
		{"Proxying 127.0.0.1:43215", "", false},
		{"Warning: failed to refresh router client certificate", "", false},
	} {
		got, ok := parseProxyReady(tc.line)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseProxyReady(%q) = (%q, %v), want (%q, %v)", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

func TestActorProxyLifecycleAndLRU(t *testing.T) {
	ctx := context.Background()

	// Validation errors.
	if _, err := (&ActorProxy{Atespace: "a"}).BaseFor(ctx, "t1"); err == nil || !strings.Contains(err.Error(), "kube context") {
		t.Errorf("missing context: %v", err)
	}
	if _, err := (&ActorProxy{Context: "c"}).BaseFor(ctx, "t1"); err == nil || !strings.Contains(err.Error(), "atespace") {
		t.Errorf("missing atespace: %v", err)
	}
	if _, err := (&ActorProxy{Context: "c", Atespace: "a"}).BaseFor(ctx, ""); err == nil || !strings.Contains(err.Error(), "actor name") {
		t.Errorf("missing actor: %v", err)
	}

	// Empty base from starter is rejected.
	empty := &ActorProxy{
		Context: "c", Atespace: "a",
		Start: func(context.Context, string, string, string) (*ProxyHandle, error) {
			return &ProxyHandle{}, nil
		},
	}
	if _, err := empty.BaseFor(ctx, "t1"); err == nil || !strings.Contains(err.Error(), "no base URL") {
		t.Errorf("empty base: %v", err)
	}

	// Caching, dead-proxy replacement, LRU eviction, LastErrorSince, and Close.
	var mu sync.Mutex
	var started []string
	var closed []string
	dones := map[string]chan struct{}{}
	port := 10000
	var logs []string

	p := &ActorProxy{
		Context:    "demo-ctx",
		Atespace:   "agents",
		MaxProxies: 2,
		Log:        func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) },
		Start: func(_ context.Context, kubeCtx, atespace, actor string) (*ProxyHandle, error) {
			if kubeCtx != "demo-ctx" || atespace != "agents" {
				return nil, fmt.Errorf("unexpected %q/%q", kubeCtx, atespace)
			}
			mu.Lock()
			port++
			id := fmt.Sprintf("%s#%d", actor, port)
			started = append(started, id)
			done := make(chan struct{})
			dones[id] = done
			base := fmt.Sprintf("http://127.0.0.1:%d", port)
			mu.Unlock()
			return &ProxyHandle{
				Base: base,
				Done: done,
				Close: func() error {
					mu.Lock()
					closed = append(closed, id)
					mu.Unlock()
					if actor == "t3" {
						return errors.New("close err")
					}
					return nil
				},
				LastErrorSince: func(context.Context, time.Time) string { return "err-" + id },
			}, nil
		},
	}

	b1, err := p.BaseFor(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// Second call reuses cached proxy.
	if b1Again, err := p.BaseFor(ctx, "t1"); err != nil || b1Again != b1 {
		t.Fatalf("cached t1 = %q (want %q), err=%v", b1Again, b1, err)
	}
	if got := p.LastErrorSince(ctx, "t1", time.Now()); got != "err-t1#10001" {
		t.Errorf("LastErrorSince(t1) = %q", got)
	}
	if got := p.LastErrorSince(ctx, "unknown", time.Now()); got != "" {
		t.Errorf("LastErrorSince(unknown) = %q", got)
	}

	// Start t2, touch t1 so t2 becomes LRU, then start t3 -> t2 evicted and closed.
	if _, err := p.BaseFor(ctx, "t2"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.BaseFor(ctx, "t1"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.BaseFor(ctx, "t3"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	gotClosed := slices.Clone(closed)
	mu.Unlock()
	if !slices.Equal(gotClosed, []string{"t2#10002"}) {
		t.Errorf("evicted = %v, want [t2#10002]", gotClosed)
	}

	// Simulate t1 crashing: next BaseFor replaces it and closes stale handle.
	close(dones["t1#10001"])
	b1New, err := p.BaseFor(ctx, "t1")
	if err != nil || b1New == b1 {
		t.Fatalf("replaced dead t1 = %q (old %q), err=%v", b1New, b1, err)
	}
	mu.Lock()
	gotClosed = slices.Clone(closed)
	mu.Unlock()
	if !slices.Contains(gotClosed, "t1#10001") {
		t.Errorf("dead handle not closed: %v", gotClosed)
	}

	// Close stops remaining proxies and returns close error; second Close is clean.
	if err := p.Close(); err == nil || !strings.Contains(err.Error(), "close err") {
		t.Errorf("Close err = %v, want close err", err)
	}
	if err := p.Close(); err != nil {
		t.Errorf("second Close err = %v", err)
	}
	if _, err := p.BaseFor(ctx, "t4"); !errors.Is(err, errProxyClosed) {
		t.Errorf("BaseFor after Close = %v, want errProxyClosed", err)
	}
	if len(logs) == 0 || !strings.Contains(logs[0], "agents/t1") {
		t.Errorf("logs = %v", logs)
	}
}

func TestActorProxySingleFlightAndCloseRace(t *testing.T) {
	t.Run("concurrent callers share one start", func(t *testing.T) {
		var starts atomic.Int32
		gate := make(chan struct{})
		p := &ActorProxy{
			Context: "c", Atespace: "a",
			Start: func(context.Context, string, string, string) (*ProxyHandle, error) {
				starts.Add(1)
				<-gate
				return &ProxyHandle{Base: "http://127.0.0.1:41111"}, nil
			},
		}
		defer func() { _ = p.Close() }()

		var wg sync.WaitGroup
		urls := make([]string, 3)
		errs := make([]error, 3)
		for i := range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				urls[i], errs[i] = p.BaseFor(context.Background(), "t1")
			}()
		}
		time.Sleep(20 * time.Millisecond)
		close(gate)
		wg.Wait()

		if starts.Load() != 1 {
			t.Fatalf("starts = %d, want 1", starts.Load())
		}
		for i := range 3 {
			if errs[i] != nil || urls[i] != "http://127.0.0.1:41111" {
				t.Errorf("caller %d = (%q, %v)", i, urls[i], errs[i])
			}
		}
	})

	t.Run("first caller canceling does not abort shared start for second caller", func(t *testing.T) {
		gate := make(chan struct{})
		started := make(chan struct{})
		p := &ActorProxy{
			Context: "c", Atespace: "a",
			Start: func(ctx context.Context, _, _, _ string) (*ProxyHandle, error) {
				close(started)
				select {
				case <-gate:
					return &ProxyHandle{Base: "http://127.0.0.1:41112"}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			},
		}
		defer func() { _ = p.Close() }()

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := make(chan error, 1)
		go func() {
			_, err := p.BaseFor(ctx1, "t1")
			err1 <- err
		}()
		<-started

		// Second caller joins the same in-flight start.
		url2 := make(chan string, 1)
		err2 := make(chan error, 1)
		go func() {
			u, err := p.BaseFor(context.Background(), "t1")
			url2 <- u
			err2 <- err
		}()
		time.Sleep(15 * time.Millisecond)

		// Cancel caller 1: caller 1 unblocks immediately, shared start keeps running.
		cancel1()
		if err := <-err1; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller 1 err = %v, want context.Canceled", err)
		}

		// Finish shared start: caller 2 succeeds.
		close(gate)
		if err := <-err2; err != nil {
			t.Fatalf("caller 2 err = %v, want nil", err)
		}
		if got := <-url2; got != "http://127.0.0.1:41112" {
			t.Errorf("caller 2 url = %q", got)
		}
	})

	t.Run("Close waits for in-flight Start to finish and close leaked handle", func(t *testing.T) {
		started := make(chan struct{})
		var handleClosed atomic.Bool
		p := &ActorProxy{
			Context: "c", Atespace: "a",
			Start: func(ctx context.Context, _, _, _ string) (*ProxyHandle, error) {
				close(started)
				<-ctx.Done()
				// Simulate a starter that finishes just as Close cancels baseCtx.
				time.Sleep(20 * time.Millisecond)
				return &ProxyHandle{
					Base:  "http://127.0.0.1:42222",
					Close: func() error { handleClosed.Store(true); return nil },
				}, nil
			},
		}
		errCh := make(chan error, 1)
		go func() {
			_, err := p.BaseFor(context.Background(), "t1")
			errCh <- err
		}()
		<-started
		if err := p.Close(); err != nil {
			t.Fatal(err)
		}
		// Close must have waited for startWG, so handleClosed is ALREADY true.
		if !handleClosed.Load() {
			t.Fatal("Close returned before in-flight handle was closed")
		}
		if err := <-errCh; !errors.Is(err, errProxyClosed) {
			t.Errorf("BaseFor during Close = %v, want errProxyClosed", err)
		}
	})
}

// TestStartKubectlAteProxy exercises the real subprocess path against a fake
// kubectl binary: exact argument order (flags after "ate"), stderr readiness
// parsing, post-ready error tracking, oversized stderr line draining, clean
// shutdown, missing kubectl-ate hint, non-zero/zero early exit, and startup
// timeout.
func TestStartKubectlAteProxy(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	fakeBin := filepath.Join(dir, "kubectl")
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + argsFile + `"
case "$4" in
  ok-actor)
    echo "Warning: using beta PodCertificateRequest" >&2
    echo "Proxying 127.0.0.1:43215 -> agents/ok-actor:80" >&2
    echo "Failed to connect to agents/ok-actor:80: router rejected CONNECT to ok-actor:80 with 503 Service Unavailable: still resuming" >&2
    exec sleep 60
    ;;
  no-plugin)
    echo 'error: unknown command "ate" for "kubectl"' >&2
    exit 1
    ;;
  rbac-fail)
    echo 'Error: podcertificaterequests is forbidden' >&2
    exit 1
    ;;
  silent-fail)
    exit 1
    ;;
  silent-exit)
    exit 0
    ;;
  exit-msg)
    echo 'exiting cleanly without listening' >&2
    exit 0
    ;;
  long-line)
    # Emit a >256 KiB single stderr line (triggers bufio.ErrTooLong) and exit 1.
    dd if=/dev/zero bs=1024 count=300 2>/dev/null | tr '\0' 'x' >&2
    printf '\n' >&2
    exit 1
    ;;
  hang-actor)
    echo 'waiting for certificate...' >&2
    exec sleep 60
    ;;
  hang-silent)
    exec sleep 60
    ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil { //nolint:gosec // test helper binary
		t.Fatal(err)
	}

	t.Run("starts, parses stderr, tracks errors, shuts down cleanly", func(t *testing.T) {
		p := &ActorProxy{Context: "gke_p_r_c", Atespace: "agents", Bin: fakeBin, StartTimeout: 5 * time.Second}
		beforeStart := time.Now()
		base, err := p.BaseFor(context.Background(), "ok-actor")
		if err != nil {
			t.Fatalf("BaseFor: %v", err)
		}
		if base != "http://127.0.0.1:43215" {
			t.Errorf("base = %q, want http://127.0.0.1:43215", base)
		}
		rawArgs, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatal(err)
		}
		gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
		wantArgs := []string{"ate", "proxy", "actor", "ok-actor", "-a", "agents", "--context", "gke_p_r_c", "--address", "127.0.0.1", "0:80"}
		if !slices.Equal(gotArgs, wantArgs) {
			t.Errorf("kubectl args = %v, want %v", gotArgs, wantArgs)
		}
		// LastErrorSince synchronizes with the stderr scanner (no polling loop).
		detail := p.LastErrorSince(context.Background(), "ok-actor", beforeStart)
		if !strings.Contains(detail, "503 Service Unavailable") {
			t.Errorf("LastErrorSince = %q, want 503 detail", detail)
		}
		// A timestamp in the future must not return an older error line.
		if stale := p.LastErrorSince(context.Background(), "ok-actor", time.Now().Add(time.Minute)); stale != "" {
			t.Errorf("stale LastErrorSince = %q, want empty", stale)
		}
		if err := p.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	})

	for _, tc := range []struct {
		actor string
		want  string
	}{
		{"no-plugin", "is kubectl-ate installed on PATH?"},
		{"rbac-fail", "podcertificaterequests is forbidden"},
		{"silent-fail", "exit status 1"},
		{"silent-exit", "exited before listening"},
		{"exit-msg", "exiting cleanly without listening"},
		{"long-line", "exit status 1"},
	} {
		t.Run(tc.actor, func(t *testing.T) {
			p := &ActorProxy{Context: "c", Atespace: "agents", Bin: fakeBin, StartTimeout: 5 * time.Second}
			defer func() { _ = p.Close() }()
			if _, err := p.BaseFor(context.Background(), tc.actor); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("BaseFor(%s) = %v, want %q", tc.actor, err, tc.want)
			}
		})
	}

	t.Run("startup timeout stops hung proxy", func(t *testing.T) {
		for _, tc := range []struct {
			actor string
			want  string
		}{
			{"hang-actor", "waiting for certificate"},
			{"hang-silent", "deadline exceeded"},
		} {
			p := &ActorProxy{Context: "c", Atespace: "agents", Bin: fakeBin, StartTimeout: 100 * time.Millisecond}
			_, err := p.BaseFor(context.Background(), tc.actor)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("BaseFor(%s) = %v, want %q", tc.actor, err, tc.want)
			}
			_ = p.Close()
		}
	})

	t.Run("missing binary", func(t *testing.T) {
		p := &ActorProxy{Context: "c", Atespace: "agents", Bin: filepath.Join(dir, "nope")}
		if _, err := p.BaseFor(context.Background(), "t1"); err == nil {
			t.Error("missing binary succeeded")
		}
	})
}

// TestHelperKubectlAteProxy acts as a realistic fake `kubectl ate proxy actor`
// subprocess when invoked by TestSubprocessProxyStderrRaceWithRouter: it binds
// 127.0.0.1:0, writes the exact Substrate readiness line to stderr, and on
// accepted TCP connections writes kubectl-ate's exact CONNECT error line to
// stderr immediately before closing the socket (mirroring handleActorConn).
func TestHelperKubectlAteProxy(t *testing.T) {
	if os.Getenv("SHIPMIND_TEST_FAKE_KUBECTL_ATE") != "1" {
		return
	}
	// Invoked via wrapper script: actor name is in SHIPMIND_TEST_PROXY_ACTOR.
	actor := os.Getenv("SHIPMIND_TEST_PROXY_ACTOR")
	countFile := os.Getenv("SHIPMIND_TEST_PROXY_COUNT")
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(os.Stderr, "Proxying %s -> agents/%s:80\n", lis.Addr(), actor)

	var hits int
	for {
		conn, err := lis.Accept()
		if err != nil {
			_ = lis.Close()
			os.Exit(0)
		}
		hits++
		if countFile != "" {
			_ = os.WriteFile(countFile, []byte(fmt.Sprintf("%d", hits)), 0o600)
		}
		switch actor {
		case "forbid-actor":
			fmt.Fprintf(os.Stderr, "Failed to connect to agents/%s:80: router rejected CONNECT to %s:80 with 403 Forbidden: spiffe id denied\n", actor, actor)
			_ = conn.Close()
		case "resume-actor":
			if hits <= 2 {
				fmt.Fprintf(os.Stderr, "Failed to connect to agents/%s:80: router rejected CONNECT to %s:80 with 503 Service Unavailable: actor agents/%s is still resuming, retry\n", actor, actor, actor)
				_ = conn.Close()
				continue
			}
			buf := make([]byte, 4096)
			_, _ = conn.Read(buf)
			body := `{"sessions":[{"sessionID":"s-resumed","status":"active"}]}`
			_, _ = fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
			_ = conn.Close()
		}
	}
}

// TestSubprocessProxyStderrRaceWithRouter pairs the real subprocess proxy path
// (`startKubectlAteProxy`) with `Router.do`: on a 403 CONNECT rejection where
// the subprocess writes stderr and immediately closes TCP, Router must observe
// the stderr line without losing the race and fail fast after 1 attempt; on a
// 503 slow-resume rejection, Router must retry and succeed once the actor wakes.
func TestSubprocessProxyStderrRaceWithRouter(t *testing.T) {
	testBin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	countFile := filepath.Join(dir, "hits.txt")
	wrapper := filepath.Join(dir, "kubectl")
	script := fmt.Sprintf(`#!/bin/sh
export SHIPMIND_TEST_FAKE_KUBECTL_ATE=1
export SHIPMIND_TEST_PROXY_ACTOR="$4"
export SHIPMIND_TEST_PROXY_COUNT=%q
exec %q -test.run=^TestHelperKubectlAteProxy$
`, countFile, testBin)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil { //nolint:gosec // test helper binary
		t.Fatal(err)
	}

	p := &ActorProxy{Context: "demo", Atespace: "agents", Bin: wrapper, StartTimeout: 5 * time.Second}
	defer func() { _ = p.Close() }()
	rt := &Router{
		BaseFor:         p.BaseFor,
		ProxyErrorSince: p.LastErrorSince,
		Atespace:        "agents",
		Token:           "tok",
		RetryDelay:      time.Millisecond,
	}

	t.Run("403 CONNECT rejection fails fast in 1 attempt with stderr detail", func(t *testing.T) {
		_ = os.Remove(countFile)
		_, err := rt.Sessions(context.Background(), "forbid-actor")
		if err == nil || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("Sessions(forbid-actor) = %v, want 403 Forbidden proxy detail", err)
		}
		gotHits, _ := os.ReadFile(countFile)
		if strings.TrimSpace(string(gotHits)) != "1" {
			t.Errorf("TCP attempts = %q, want 1 (must fail fast on 403, not retry)", string(gotHits))
		}
	})

	t.Run("503 slow-resume CONNECT rejection retries and succeeds", func(t *testing.T) {
		_ = os.Remove(countFile)
		sessions, err := rt.Sessions(context.Background(), "resume-actor")
		if err != nil || len(sessions) != 1 || sessions[0].ID != "s-resumed" {
			t.Fatalf("Sessions(resume-actor) = %+v, %v", sessions, err)
		}
		gotHits, _ := os.ReadFile(countFile)
		if strings.TrimSpace(string(gotHits)) != "3" {
			t.Errorf("TCP attempts = %q, want 3", string(gotHits))
		}
	})
}

func TestRouterWithActorProxy(t *testing.T) {
	ctx := context.Background()

	// Neither Base nor BaseFor configured fails cleanly.
	if _, err := (&Router{Atespace: "agents", Token: "tok"}).Sessions(ctx, "t1"); err == nil || !strings.Contains(err.Error(), "neither Base nor BaseFor") {
		t.Errorf("unconfigured router = %v", err)
	}

	// Two distinct actors get their own plain-HTTP localhost servers; requests
	// carry Authorization, omit ate-target-actor, and disable keep-alive.
	var gotHeaderA, gotAuthA, gotConnA string
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaderA = r.Header.Get("ate-target-actor")
		gotAuthA = r.Header.Get("Authorization")
		gotConnA = r.Header.Get("Connection")
		fmt.Fprint(w, `{"sessions":[{"sessionID":"sa","status":"active"}]}`)
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"sessions":[{"sessionID":"sb","status":"active"}]}`)
	}))
	defer srvB.Close()

	proxy := &ActorProxy{
		Context:  "demo",
		Atespace: "agents",
		Start: func(_ context.Context, _, _, actor string) (*ProxyHandle, error) {
			switch actor {
			case "task-a":
				return &ProxyHandle{Base: srvA.URL}, nil
			case "task-b":
				return &ProxyHandle{Base: srvB.URL}, nil
			default:
				return nil, fmt.Errorf("unknown actor %s", actor)
			}
		},
	}
	defer func() { _ = proxy.Close() }()

	rt := &Router{
		BaseFor:         proxy.BaseFor,
		ProxyErrorSince: proxy.LastErrorSince,
		Atespace:        "agents",
		Token:           "tok",
		RetryDelay:      time.Millisecond,
	}

	sa, err := rt.Sessions(ctx, "task-a")
	if err != nil || len(sa) != 1 || sa[0].ID != "sa" {
		t.Fatalf("Sessions(task-a) = %+v, %v", sa, err)
	}
	if gotHeaderA != "" || gotAuthA != "Bearer tok" || !strings.EqualFold(gotConnA, "close") {
		t.Errorf("headers: ate-target-actor=%q auth=%q connection=%q", gotHeaderA, gotAuthA, gotConnA)
	}
	sb, err := rt.Sessions(ctx, "task-b")
	if err != nil || len(sb) != 1 || sb[0].ID != "sb" {
		t.Fatalf("Sessions(task-b) = %+v, %v", sb, err)
	}
	if _, err := rt.Sessions(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "unknown actor missing") {
		t.Errorf("unknown actor err = %v", err)
	}
}

// TestRouterProxyEOFRetry simulates kubectl ate proxy actor closing the local
// socket when atenet-router rejects CONNECT: GET retries on transient 503 EOF,
// fails fast on permanent 403/404 with proxy diagnostics, does not retry POST,
// and stops on context cancellation.
func TestRouterProxyEOFRetry(t *testing.T) {
	// Raw TCP listener that drops the first N connections (EOF) and serves 200
	// on subsequent ones, mirroring kubectl-ate handleActorConn.
	startFlaky := func(t *testing.T, dropCount int) (string, *atomic.Int32) {
		t.Helper()
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lis.Close() })
		var hits atomic.Int32
		go func() {
			for {
				conn, err := lis.Accept()
				if err != nil {
					return
				}
				n := int(hits.Add(1))
				go func(c net.Conn, attempt int) {
					defer c.Close()
					if attempt <= dropCount {
						return
					}
					buf := make([]byte, 4096)
					_, _ = c.Read(buf)
					body := `{"sessions":[{"sessionID":"s1","status":"active"}]}`
					_, _ = fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
				}(conn, n)
			}
		}()
		return "http://" + lis.Addr().String(), &hits
	}

	t.Run("GET retries EOF on slow resume and succeeds", func(t *testing.T) {
		base, hits := startFlaky(t, 2)
		rt := &Router{
			BaseFor: func(context.Context, string) (string, error) { return base, nil },
			ProxyErrorSince: func(context.Context, string, time.Time) string {
				return "Failed to connect to agents/t1:80: router rejected CONNECT to t1:80 with 503 Service Unavailable: still resuming"
			},
			Atespace:   "agents",
			Token:      "tok",
			RetryDelay: time.Millisecond,
		}
		sessions, err := rt.Sessions(context.Background(), "t1")
		if err != nil || len(sessions) != 1 || sessions[0].ID != "s1" || hits.Load() != 3 {
			t.Fatalf("sessions=%+v, err=%v, hits=%d", sessions, err, hits.Load())
		}
	})

	t.Run("GET fails fast on 403 CONNECT denial with proxy detail", func(t *testing.T) {
		base, hits := startFlaky(t, 10)
		rt := &Router{
			BaseFor: func(context.Context, string) (string, error) { return base, nil },
			ProxyErrorSince: func(context.Context, string, time.Time) string {
				return "Failed to connect to agents/t1:80: router rejected CONNECT to t1:80 with 403 Forbidden: spiffe id denied"
			},
			Atespace:   "agents",
			Token:      "tok",
			RetryDelay: time.Millisecond,
		}
		_, err := rt.Sessions(context.Background(), "t1")
		if err == nil || hits.Load() != 1 || !strings.Contains(err.Error(), "403 Forbidden") {
			t.Fatalf("err=%v, hits=%d (want 1 attempt with 403 detail)", err, hits.Load())
		}
	})

	t.Run("POST does not retry EOF and surfaces proxy detail", func(t *testing.T) {
		base, hits := startFlaky(t, 10)
		rt := &Router{
			BaseFor: func(context.Context, string) (string, error) { return base, nil },
			ProxyErrorSince: func(context.Context, string, time.Time) string {
				return "Failed to connect to agents/t1:80: router rejected CONNECT to t1:80 with 503 Service Unavailable: still resuming"
			},
			Atespace:   "agents",
			Token:      "tok",
			RetryDelay: time.Millisecond,
		}
		err := rt.Inject(context.Background(), "t1", "s1", "hello")
		if err == nil || hits.Load() != 1 || !strings.Contains(err.Error(), "503 Service Unavailable") {
			t.Fatalf("Inject err=%v, hits=%d (want 1 attempt with 503 detail)", err, hits.Load())
		}
	})

	t.Run("context cancel stops EOF backoff", func(t *testing.T) {
		base, hits := startFlaky(t, 10)
		ctx, cancel := context.WithCancel(context.Background())
		rt := &Router{
			BaseFor: func(context.Context, string) (string, error) { return base, nil },
			ProxyErrorSince: func(context.Context, string, time.Time) string {
				cancel()
				return "Failed to connect to agents/t1:80: router rejected CONNECT to t1:80 with 503 Service Unavailable"
			},
			Atespace:   "agents",
			Token:      "tok",
			RetryDelay: 10 * time.Second,
		}
		_, err := rt.Sessions(ctx, "t1")
		if err == nil || hits.Load() != 1 {
			t.Fatalf("err=%v, hits=%d", err, hits.Load())
		}
	})

	t.Run("sleepBackoff honors context cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := sleepBackoff(ctx, time.Minute); !errors.Is(err, context.Canceled) {
			t.Errorf("sleepBackoff = %v, want context.Canceled", err)
		}
	})

	t.Run("isProxyRetryableEOF matches all immediate proxy close errors", func(t *testing.T) {
		for _, err := range []error{
			syscall.ECONNRESET,
			syscall.EPIPE,
			errors.New(`Get "http://127.0.0.1:44409/sessions": http: server closed idle connection`),
		} {
			if !isProxyRetryableEOF(err) {
				t.Errorf("isProxyRetryableEOF(%v) = false, want true", err)
			}
		}
		for _, err := range []error{nil, errors.New("connection refused"), context.Canceled} {
			if isProxyRetryableEOF(err) {
				t.Errorf("isProxyRetryableEOF(%v) = true, want false", err)
			}
		}
	})
}

// TestRunWithActorProxy runs a full scenario.Run end-to-end through Router +
// ActorProxy (using per-actor httptest servers) to verify lazy proxy start once
// the incident task appears, diagnose, suspend, wake, archive Replay, and clean
// proxy shutdown.
func TestRunWithActorProxy(t *testing.T) {
	w, s, o := newWorld(t)
	w.leftover = false
	a := &fakeArchive{}
	o.Archive = a

	var mu sync.Mutex
	var proxied []string
	var closed []string

	newActorServer := func(actor string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
			if req.Header.Get("Authorization") != "Bearer tok" {
				http.Error(rw, "unauthorized", http.StatusUnauthorized)
				return
			}
			if req.Header.Get("ate-target-actor") != "" {
				http.Error(rw, "unexpected router header on direct actor proxy", http.StatusBadRequest)
				return
			}
			switch req.URL.Path {
			case "/sessions":
				sessions, err := w.Sessions(req.Context(), actor)
				if err != nil {
					http.Error(rw, err.Error(), http.StatusBadGateway)
					return
				}
				var parts []string
				for _, sess := range sessions {
					parts = append(parts, fmt.Sprintf(`{"sessionID":%q,"status":%q}`, sess.ID, sess.Status))
				}
				fmt.Fprintf(rw, `{"sessions":[%s]}`, strings.Join(parts, ","))
			case "/sessions/s-" + actor + "/status":
				st, _ := w.State(req.Context(), actor, "s-"+actor)
				fmt.Fprintf(rw, `{"state":%q}`, st)
			case "/sessions/s-" + actor + "/agents":
				fmt.Fprint(rw, `{"agents":[]}`)
			case "/sessions/s-" + actor + "/usage":
				fmt.Fprint(rw, `{"overall":{"input_tokens":1000,"input_tokens_cached":600,"output_tokens":50,"thoughts_tokens":7,"turns":2,"cost_usd":0.05}}`)
			case "/sessions/s-" + actor + "/events":
				tr, _ := w.Events(req.Context(), actor, "s-"+actor)
				fmt.Fprintf(rw, "event: capabilities\ndata: {\"server\":\"core-agent/test\"}\n\n")
				fmt.Fprintf(rw, "event: usage-update\ndata: {\"cost_usd_total\":%v}\n\n", tr.Cost)
				for _, ev := range tr.Events {
					var partItems []string
					for _, txt := range ev.Texts {
						partItems = append(partItems, fmt.Sprintf(`{"text":%q}`, txt))
					}
					for _, c := range ev.Calls {
						partItems = append(partItems, fmt.Sprintf(`{"functionCall":{"name":%q}}`, c))
					}
					fmt.Fprintf(rw, "event: agent\ndata: {\"seq\":%d,\"event\":{\"author\":%q,\"content\":{\"role\":%q,\"parts\":[%s]}}}\n\n",
						ev.Seq, ev.Author, ev.Role, strings.Join(partItems, ","))
				}
				rw.(http.Flusher).Flush()
			default:
				http.NotFound(rw, req)
			}
		}))
	}

	proxy := &ActorProxy{
		Context:  "demo-ctx",
		Atespace: "agents",
		Start: func(_ context.Context, _, _, actor string) (*ProxyHandle, error) {
			srv := newActorServer(actor)
			mu.Lock()
			proxied = append(proxied, actor)
			mu.Unlock()
			return &ProxyHandle{
				Base: srv.URL,
				Close: func() error {
					srv.Close()
					mu.Lock()
					closed = append(closed, actor)
					mu.Unlock()
					return nil
				},
			}, nil
		},
	}

	rt := &Router{
		BaseFor:         proxy.BaseFor,
		ProxyErrorSince: proxy.LastErrorSince,
		Atespace:        "agents",
		Token:           "tok",
		EventsWait:      100 * time.Millisecond,
		RetryDelay:      time.Millisecond,
	}

	r, err := Run(context.Background(), s, w, w, rt, o)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if err := proxy.Close(); err != nil {
		t.Fatalf("proxy.Close: %v", err)
	}
	if !r.Pass || !r.Correct || !r.Suspended || !r.Woke || r.Task != "lookout-0123456789abcdef" {
		t.Fatalf("result = %+v", r)
	}
	if len(a.files["transcript.sse"]) == 0 || len(a.files["usage.json"]) == 0 {
		t.Errorf("archive missing transcript/usage: keys=%v", len(a.files))
	}
	if !slices.Contains(proxied, "lookout-0123456789abcdef") {
		t.Errorf("incident task was not proxied: %v", proxied)
	}
	if len(closed) != len(proxied) {
		t.Errorf("closed %v != proxied %v", closed, proxied)
	}
}
