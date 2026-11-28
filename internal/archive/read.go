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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

const (
	defaultMaxReadBytes = 64 << 20 // 64 MiB, matching scenario.Router.MaxRaw
	maxListResponse     = 16 << 20 // 16 MiB per page of object names
	readOnlyScope       = "https://www.googleapis.com/auth/devstorage.read_only"
)

// findReadCredentials resolves Application Default Credentials for read-only
// GCS access; tests replace it.
var findReadCredentials = func(ctx context.Context) (func() (string, error), error) {
	creds, err := google.FindDefaultCredentials(ctx, readOnlyScope)
	if err != nil {
		return nil, fmt.Errorf("archive credentials: %w", err)
	}
	return func() (string, error) {
		tok, err := creds.TokenSource.Token()
		if err != nil {
			return "", fmt.Errorf("archive credentials: %w", err)
		}
		return tok.AccessToken, nil
	}, nil
}

func (g *GCS) apiBase() string {
	if g.APIBase != "" {
		return strings.TrimSuffix(g.APIBase, "/")
	}
	return defaultAPIBase
}

func (g *GCS) maxReadBytes() int64 {
	if g.MaxReadBytes > 0 {
		return g.MaxReadBytes
	}
	return defaultMaxReadBytes
}

func (g *GCS) cleanPrefix() string {
	return strings.Trim(g.Prefix, "/")
}

func (g *GCS) objectPath(rel string) string {
	prefix := g.cleanPrefix()
	rel = strings.TrimPrefix(rel, "/")
	switch {
	case prefix == "":
		return rel
	case rel == "":
		return prefix
	default:
		return path.Join(prefix, rel)
	}
}

// URI formats the gs:// URI for rel under g.Bucket/g.Prefix.
func (g *GCS) URI(rel string) string {
	obj := g.objectPath(rel)
	if obj == "" {
		return "gs://" + g.Bucket
	}
	return "gs://" + g.Bucket + "/" + obj
}

// readToken returns an OAuth bearer token for read-only GCS requests.
// Order: TokenFunc, then TokenURL (metadata server), then Application Default
// Credentials (workstation gcloud login or Workload Identity metadata server).
func (g *GCS) readToken(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if g.TokenFunc != nil {
		return g.TokenFunc(ctx)
	}
	if g.TokenURL != "" {
		return g.token(ctx)
	}
	g.adcMu.Lock()
	src := g.adcSource
	g.adcMu.Unlock()
	if src == nil {
		var err error
		// Detach cancellation/deadline before caching the ADC TokenSource:
		// oauth2/google captures the ctx passed to FindDefaultCredentials for
		// every future token refresh, so binding a per-call timeout would
		// permanently break refreshes on a reused *GCS.
		src, err = findReadCredentials(context.WithoutCancel(ctx))
		if err != nil {
			return "", err
		}
		g.adcMu.Lock()
		if g.adcSource == nil {
			g.adcSource = src
		} else {
			src = g.adcSource
		}
		g.adcMu.Unlock()
	}
	return src()
}

// List lists objects under g.Prefix/dir using strictly read-only GET requests
// against the Cloud Storage JSON API, following nextPageToken across pages.
// Returned names are relative to g.Prefix and sorted lexicographically.
func (g *GCS) List(ctx context.Context, dir string) ([]string, error) {
	if hasParentSegment(dir) {
		return nil, fmt.Errorf("archive list %q: path must not contain parent directory segments", dir)
	}
	tok, err := g.readToken(ctx)
	if err != nil {
		return nil, err
	}
	prefix := g.objectPath(dir)
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	stripPrefix := ""
	if base := g.cleanPrefix(); base != "" {
		stripPrefix = base + "/"
	}
	var names []string
	var pageToken string
	for {
		q := url.Values{}
		q.Set("fields", "items(name),nextPageToken")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if pageToken != "" {
			q.Set("pageToken", pageToken)
		}
		u := fmt.Sprintf("%s/storage/v1/b/%s/o?%s", g.apiBase(), url.PathEscape(g.Bucket), q.Encode())
		body, err := g.getWithRetry(ctx, tok, u, g.URI(dir), maxListResponse)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items []struct {
				Name string `json:"name"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("listing %s: %w", g.URI(dir), err)
		}
		for _, item := range page.Items {
			if item.Name == "" || strings.HasSuffix(item.Name, "/") {
				continue
			}
			rel := item.Name
			if stripPrefix != "" {
				var ok bool
				rel, ok = strings.CutPrefix(item.Name, stripPrefix)
				if !ok {
					continue
				}
			}
			names = append(names, rel)
		}
		if page.NextPageToken == "" {
			break
		}
		if page.NextPageToken == pageToken {
			return nil, fmt.Errorf("listing %s: repeated nextPageToken %q", g.URI(dir), pageToken)
		}
		pageToken = page.NextPageToken
	}
	slices.Sort(names)
	return names, nil
}

// ReadObject reads one object under g.Prefix/name using a strictly read-only
// GET request. A missing object returns an error wrapping os.ErrNotExist.
func (g *GCS) ReadObject(ctx context.Context, name string) ([]byte, error) {
	trimmed := strings.TrimSpace(name)
	cleaned := strings.TrimPrefix(path.Clean("/"+trimmed), "/")
	if trimmed == "" || hasParentSegment(trimmed) || cleaned == "" || cleaned == "." {
		return nil, fmt.Errorf("archive read %q: want a relative object path", name)
	}
	tok, err := g.readToken(ctx)
	if err != nil {
		return nil, err
	}
	obj := g.objectPath(cleaned)
	u := fmt.Sprintf("%s/storage/v1/b/%s/o/%s?alt=media",
		g.apiBase(), url.PathEscape(g.Bucket), url.PathEscape(obj))
	return g.getWithRetry(ctx, tok, u, "gs://"+g.Bucket+"/"+obj, g.maxReadBytes())
}

func (g *GCS) getWithRetry(ctx context.Context, tok, u, what string, limit int64) ([]byte, error) {
	var last error
	for attempt := 0; attempt <= len(retryWait); attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("reading %s: %w (after %v)", what, ctx.Err(), last)
			case <-time.After(retryWait[attempt-1]):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := g.client().Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("reading %s: %w", what, ctx.Err())
			}
			last = fmt.Errorf("reading %s: %w", what, err)
			continue
		}
		if resp.StatusCode == http.StatusOK {
			body, rerr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
			_ = resp.Body.Close()
			if rerr != nil {
				last = fmt.Errorf("reading %s: %w", what, rerr)
				continue
			}
			if int64(len(body)) > limit {
				return nil, fmt.Errorf("reading %s: object exceeds %d-byte read limit", what, limit)
			}
			return body, nil
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("reading %s: %w", what, os.ErrNotExist)
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			last = fmt.Errorf("reading %s: %s: %s", what, resp.Status, strings.TrimSpace(string(body)))
			continue
		default:
			return nil, fmt.Errorf("reading %s: %s: %s", what, resp.Status, strings.TrimSpace(string(body)))
		}
	}
	return nil, last
}

func hasParentSegment(p string) bool {
	return slices.Contains(strings.Split(p, "/"), "..")
}
