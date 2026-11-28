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

package archive

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestListAndReadObject(t *testing.T) {
	oldWait := retryWait
	retryWait = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryWait = oldWait })

	objects := map[string]string{
		"stage/missing-env/2026-11-06/run1/meta.json":      `{"scenario":"missing-env"}`,
		"stage/missing-env/2026-11-06/run1/result.json":    `{"pass":true}`,
		"stage/missing-env/2026-11-06/run1/":               "",
		"stage/missing-env/2026-11-07/run2/meta.json":      `{"scenario":"missing-env"}`,
		"stage/missing-env-v2/2026-11-07/run3/meta.json":   `{"scenario":"missing-env-v2"}`,
		"stage/missing-env/2026-11-07/run2/transcript.sse": "data: {}\n",
	}
	var mu sync.Mutex
	tries := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Evidence contract: archive reads must NEVER mutate the bucket.
		if r.Method != http.MethodGet {
			t.Errorf("unexpected non-GET request %s %s", r.Method, r.URL.String())
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/token" {
			_, _ = io.WriteString(w, `{"access_token":"tok"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/storage/v1/b/runs/o" {
			prefix := r.URL.Query().Get("prefix")
			pt := r.URL.Query().Get("pageToken")
			mu.Lock()
			tries["list:"+prefix+":"+pt]++
			n := tries["list:"+prefix+":"+pt]
			mu.Unlock()
			if pt == "" && n == 1 {
				http.Error(w, "rate limited", http.StatusTooManyRequests)
				return
			}
			var matched []string
			for k := range objects {
				if strings.HasPrefix(k, prefix) {
					matched = append(matched, k)
				}
			}
			slices.Sort(matched)
			// Split across two pages to exercise pagination.
			resp := struct {
				Items []struct {
					Name string `json:"name"`
				} `json:"items"`
				NextPageToken string `json:"nextPageToken,omitempty"`
			}{}
			start, end := 0, len(matched)
			if len(matched) > 2 && pt == "" {
				end = 2
				resp.NextPageToken = "page2"
			} else if pt == "page2" {
				start = 2
			}
			for _, name := range matched[start:end] {
				resp.Items = append(resp.Items, struct {
					Name string `json:"name"`
				}{Name: name})
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		if obj, ok := strings.CutPrefix(r.URL.EscapedPath(), "/storage/v1/b/runs/o/"); ok {
			if r.URL.Query().Get("alt") != "media" {
				http.Error(w, "want alt=media", http.StatusBadRequest)
				return
			}
			decoded := strings.ReplaceAll(obj, "%2F", "/")
			mu.Lock()
			tries["get:"+decoded]++
			n := tries["get:"+decoded]
			mu.Unlock()
			if strings.HasSuffix(decoded, "transcript.sse") && n == 1 {
				http.Error(w, "transient", http.StatusServiceUnavailable)
				return
			}
			body, exists := objects[decoded]
			if !exists {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			_, _ = io.WriteString(w, body)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	g := &GCS{Bucket: "runs", Prefix: "stage/missing-env", TokenURL: srv.URL + "/token", APIBase: srv.URL}
	names, err := g.List(context.Background(), "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	want := []string{
		"2026-11-06/run1/meta.json",
		"2026-11-06/run1/result.json",
		"2026-11-07/run2/meta.json",
		"2026-11-07/run2/transcript.sse",
	}
	if !slices.Equal(names, want) {
		t.Fatalf("List = %v, want %v (prefix boundary must exclude missing-env-v2 and directory placeholders)", names, want)
	}
	if got := g.URI("2026-11-06/run1"); got != "gs://runs/stage/missing-env/2026-11-06/run1" {
		t.Errorf("URI = %q", got)
	}
	if got := (&GCS{Bucket: "runs"}).URI(""); got != "gs://runs" {
		t.Errorf("bucket root URI = %q", got)
	}

	// Trailing slash on exported Prefix must still strip cleanly instead of returning empty.
	gTrailing := &GCS{Bucket: "runs", Prefix: "stage/missing-env/", TokenURL: srv.URL + "/token", APIBase: srv.URL}
	if got, err := gTrailing.List(context.Background(), ""); err != nil || !slices.Equal(got, want) {
		t.Fatalf("List with trailing-slash Prefix = %v, %v; want %v", got, err, want)
	}
	if got := gTrailing.URI("2026-11-06/run1"); got != "gs://runs/stage/missing-env/2026-11-06/run1" {
		t.Errorf("trailing-slash URI = %q", got)
	}

	b, err := g.ReadObject(context.Background(), "2026-11-07/run2/transcript.sse")
	if err != nil || string(b) != "data: {}\n" {
		t.Fatalf("ReadObject (with retry) = %q, %v", b, err)
	}
	_, err = g.ReadObject(context.Background(), "2026-11-07/run2/nope.json")
	if !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing object err = %v, want os.ErrNotExist", err)
	}

	// Size limit is enforced.
	gSmall := &GCS{
		Bucket:       "runs",
		Prefix:       "stage/missing-env",
		TokenFunc:    func(context.Context) (string, error) { return "tok", nil },
		APIBase:      srv.URL,
		MaxReadBytes: 4,
	}
	if _, err := gSmall.ReadObject(context.Background(), "2026-11-06/run1/meta.json"); err == nil || !strings.Contains(err.Error(), "read limit") {
		t.Errorf("oversized object err = %v", err)
	}
}

func TestReadErrorsAndADC(t *testing.T) {
	oldWait, oldCreds := retryWait, findReadCredentials
	retryWait = []time.Duration{time.Millisecond}
	t.Cleanup(func() { retryWait, findReadCredentials = oldWait, oldCreds })

	// ADC fallback caches the token source detached from the first call's ctx
	// so cancelling caller 1 does not poison subsequent token refreshes.
	adcCalls := 0
	findReadCredentials = func(credCtx context.Context) (func() (string, error), error) {
		adcCalls++
		return func() (string, error) {
			if err := credCtx.Err(); err != nil {
				return "", err
			}
			return "adc-tok", nil
		}, nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer adc-tok" {
			http.Error(w, "bad tok", http.StatusForbidden)
			return
		}
		switch r.URL.EscapedPath() {
		case "/storage/v1/b/loop/o":
			_, _ = io.WriteString(w, `{"items":[],"nextPageToken":"same"}`)
		case "/storage/v1/b/badjson/o":
			_, _ = io.WriteString(w, `{not json`)
		case "/storage/v1/b/ok/o":
			_, _ = io.WriteString(w, `{"items":[{"name":"a/meta.json"}]}`)
		case "/storage/v1/b/ok/o/a%2Fmeta.json":
			_, _ = io.WriteString(w, `{}`)
		default:
			http.Error(w, "denied", http.StatusForbidden)
		}
	}))
	defer srv.Close()

	g := &GCS{Bucket: "ok", APIBase: srv.URL}
	ctx1, cancel1 := context.WithCancel(context.Background())
	names, err := g.List(ctx1, "")
	cancel1()
	if err != nil || !slices.Equal(names, []string{"a/meta.json"}) {
		t.Fatalf("ADC List = %v, %v", names, err)
	}
	// Caller 2 succeeds even after ctx1 was cancelled.
	if _, err := g.ReadObject(context.Background(), "a/meta.json"); err != nil {
		t.Fatalf("ADC ReadObject after ctx1 cancelled: %v", err)
	}
	if adcCalls != 1 {
		t.Errorf("findReadCredentials called %d times, want 1 (cached)", adcCalls)
	}

	// Path traversal, empty names, "/" and "." rejected.
	if _, err := g.List(context.Background(), "../other"); err == nil {
		t.Error("List accepted ..")
	}
	for _, bad := range []string{"", "   ", "/", "///", ".", "./", "../secret"} {
		if _, err := g.ReadObject(context.Background(), bad); err == nil {
			t.Errorf("ReadObject accepted invalid path %q", bad)
		}
	}

	// Repeated nextPageToken fails cleanly instead of looping forever.
	loop := &GCS{Bucket: "loop", APIBase: srv.URL, TokenFunc: func(context.Context) (string, error) { return "adc-tok", nil }}
	if _, err := loop.List(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "repeated nextPageToken") {
		t.Errorf("loop List = %v", err)
	}
	// Malformed JSON fails cleanly.
	badJSON := &GCS{Bucket: "badjson", APIBase: srv.URL, TokenFunc: func(context.Context) (string, error) { return "adc-tok", nil }}
	if _, err := badJSON.List(context.Background(), ""); err == nil {
		t.Error("badjson List succeeded")
	}
	// 403 does not retry and fails cleanly.
	denied := &GCS{Bucket: "denied", APIBase: srv.URL, TokenFunc: func(context.Context) (string, error) { return "adc-tok", nil }}
	if _, err := denied.ReadObject(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("403 ReadObject = %v", err)
	}
	// ADC credential discovery failure propagates.
	findReadCredentials = func(context.Context) (func() (string, error), error) {
		return nil, errors.New("no gcloud credentials")
	}
	noCreds := &GCS{Bucket: "ok", APIBase: srv.URL}
	if _, err := noCreds.List(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "no gcloud credentials") {
		t.Errorf("noCreds List = %v", err)
	}
	// Context cancellation stops immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.ReadObject(ctx, "a/meta.json"); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled ReadObject = %v", err)
	}

	// Per-request http.Client.Timeout retries when caller ctx is still active.
	var timeoutAttempts atomic.Int32
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if timeoutAttempts.Add(1) == 1 {
			time.Sleep(80 * time.Millisecond)
		}
		_, _ = io.WriteString(w, `ok`)
	}))
	defer slowSrv.Close()
	gTimeout := &GCS{
		Bucket:    "ok",
		APIBase:   slowSrv.URL,
		Client:    &http.Client{Timeout: 25 * time.Millisecond},
		TokenFunc: func(context.Context) (string, error) { return "tok", nil },
	}
	if b, err := gTimeout.ReadObject(context.Background(), "a.txt"); err != nil || string(b) != "ok" || timeoutAttempts.Load() != 2 {
		t.Errorf("client timeout retry = %q, %v (attempts=%d)", b, err, timeoutAttempts.Load())
	}
}
