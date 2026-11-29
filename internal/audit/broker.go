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

package audit

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// TokenProvider returns a current Google Cloud OAuth2 access token.
type TokenProvider func(ctx context.Context) (string, error)

type clusterEndpoint struct {
	baseURL string
	client  *http.Client
}

// CredentialBroker serves a per-run loopback credential proxy so subprocesses
// (`lookout audit` and `leeway report`) reach Google REST APIs and GKE control
// planes with the cluster's refreshed Google token without needing GCE
// instance metadata or cross-namespace Secret mounts.
//
// URL serves plain HTTP (`http://127.0.0.1:<port>`) for CREDENTIAL_PROXY_URL
// (`/v1/gcp/...` and kubeconfig-free proxy calls without custom CA trust),
// while TLSURL serves loopback HTTPS (`https://127.0.0.1:<port>`) backed by an
// ephemeral self-signed ECDSA P-256 certificate embedded via
// certificate-authority-data in KubeconfigPath so client-go's clientcmd TLS
// guard preserves user.tokenFile.
type CredentialBroker struct {
	URL            string
	TLSURL         string
	TokenFile      string
	KubeconfigPath string

	proxyToken  string
	googleToken TokenProvider
	gcpBaseURL  string // empty uses https://<host>; overridden in unit tests
	allowed     map[string]bool
	httpClient  *http.Client
	server      *http.Server
	tlsServer   *http.Server
	wg          sync.WaitGroup

	mu        sync.Mutex
	endpoints map[string]*clusterEndpoint
}

// BrokerOptions configures StartCredentialBroker.
type BrokerOptions struct {
	Dir          string
	ClusterPaths []string
	GoogleToken  TokenProvider
	HTTPClient   *http.Client
	GCPBaseURL   string
}

// StartCredentialBroker starts plain-HTTP and TLS loopback credential proxy
// listeners on 127.0.0.1:0 and writes the proxy token file and GKE-context
// kubeconfig into opts.Dir.
func StartCredentialBroker(opts BrokerOptions) (*CredentialBroker, error) {
	if opts.GoogleToken == nil {
		return nil, errors.New("credential broker: GoogleToken provider is required")
	}
	if strings.TrimSpace(opts.Dir) == "" {
		return nil, errors.New("credential broker: Dir is required")
	}
	dir, err := filepath.Abs(opts.Dir)
	if err != nil {
		return nil, fmt.Errorf("credential broker: resolve dir %q: %w", opts.Dir, err)
	}

	allowed := make(map[string]bool, len(opts.ClusterPaths))
	for _, cp := range opts.ClusterPaths {
		p, l, c, ok := ParseGKEClusterPath(cp)
		if !ok {
			return nil, fmt.Errorf("credential broker: invalid GKE cluster path %q", cp)
		}
		allowed[p+"/"+l+"/"+c] = true
	}

	rawTok := make([]byte, 32)
	if _, err := rand.Read(rawTok); err != nil {
		return nil, err
	}
	proxyTok := hex.EncodeToString(rawTok)

	tlsCert, caData, err := generateLoopbackCert()
	if err != nil {
		return nil, err
	}

	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{
			Timeout: 90 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tlsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	baseURL := "http://" + ln.Addr().String()
	tlsURL := "https://" + tlsLn.Addr().String()

	tokPath := filepath.Join(dir, "proxy-token")
	if err := os.WriteFile(tokPath, []byte(proxyTok), 0o600); err != nil {
		_ = ln.Close()
		_ = tlsLn.Close()
		return nil, err
	}
	kcPath := filepath.Join(dir, "kubeconfig")
	if err := writeBrokerKubeconfig(kcPath, tlsURL, caData, tokPath, opts.ClusterPaths); err != nil {
		_ = os.Remove(tokPath)
		_ = ln.Close()
		_ = tlsLn.Close()
		return nil, err
	}

	b := &CredentialBroker{
		URL:            baseURL,
		TLSURL:         tlsURL,
		TokenFile:      tokPath,
		KubeconfigPath: kcPath,
		proxyToken:     proxyTok,
		googleToken:    opts.GoogleToken,
		gcpBaseURL:     strings.TrimRight(opts.GCPBaseURL, "/"),
		allowed:        allowed,
		httpClient:     hc,
		endpoints:      map[string]*clusterEndpoint{},
	}
	handler := http.HandlerFunc(b.serveHTTP)
	b.server = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	b.tlsServer = &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{tlsCert},
		},
	}
	b.wg.Add(2)
	go func() {
		defer b.wg.Done()
		_ = b.server.Serve(ln)
	}()
	go func() {
		defer b.wg.Done()
		_ = b.tlsServer.ServeTLS(tlsLn, "", "")
	}()
	return b, nil
}

// Close shuts down both the plain-HTTP and TLS loopback credential proxy listeners.
func (b *CredentialBroker) Close() error {
	if b == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var (
		httpErr error
		tlsErr  error
		stopWG  sync.WaitGroup
	)
	stopWG.Add(2)
	go func() {
		defer stopWG.Done()
		httpErr = shutdownBrokerServer(ctx, b.server)
	}()
	go func() {
		defer stopWG.Done()
		tlsErr = shutdownBrokerServer(ctx, b.tlsServer)
	}()
	stopWG.Wait()
	b.wg.Wait()
	return errors.Join(httpErr, tlsErr)
}

func shutdownBrokerServer(ctx context.Context, srv *http.Server) error {
	if srv == nil {
		return nil
	}
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
		return err
	}
	return nil
}

func generateLoopbackCert() (tls.Certificate, string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("credential broker: generate TLS key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("credential broker: generate TLS serial: %w", err)
	}
	serial.Add(serial, big.NewInt(1))

	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "shipmind-audit-broker"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", fmt.Errorf("credential broker: create TLS certificate: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	tlsCert := tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
	}
	return tlsCert, base64.StdEncoding.EncodeToString(certPEM), nil
}

// ContextName returns the GKE kubeconfig context name for path.
func ContextName(path string) string {
	p, l, c, ok := ParseGKEClusterPath(path)
	if !ok {
		return path
	}
	return fmt.Sprintf("gke_%s_%s_%s", p, l, c)
}

func writeBrokerKubeconfig(path, tlsBaseURL, caDataBase64, tokFile string, clusterPaths []string) error {
	var sb strings.Builder
	sb.WriteString("apiVersion: v1\nkind: Config\nclusters:\n")
	for _, cp := range clusterPaths {
		p, l, c, _ := ParseGKEClusterPath(cp)
		ctxName := fmt.Sprintf("gke_%s_%s_%s", p, l, c)
		fmt.Fprintf(&sb, "  - name: %s\n    cluster:\n      server: %s/v1/k8s/%s/%s/%s\n      certificate-authority-data: %s\n",
			ctxName, tlsBaseURL, p, l, c, caDataBase64)
	}
	fmt.Fprintf(&sb, "users:\n  - name: broker\n    user:\n      tokenFile: %q\ncontexts:\n", tokFile)
	first := ""
	for _, cp := range clusterPaths {
		ctxName := ContextName(cp)
		if first == "" {
			first = ctxName
		}
		fmt.Fprintf(&sb, "  - name: %s\n    context:\n      cluster: %s\n      user: broker\n", ctxName, ctxName)
	}
	if first != "" {
		fmt.Fprintf(&sb, "current-context: %s\n", first)
	}
	return os.WriteFile(path, []byte(sb.String()), 0o600)
}

func (b *CredentialBroker) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !b.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	tok, err := b.googleToken(r.Context())
	if err != nil || strings.TrimSpace(tok) == "" {
		http.Error(w, "google token unavailable", http.StatusBadGateway)
		return
	}
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/gcp/"):
		b.proxyGCP(w, r, strings.TrimSpace(tok))
	case strings.HasPrefix(r.URL.Path, "/v1/k8s/"):
		b.proxyK8s(w, r, strings.TrimSpace(tok))
	default:
		http.NotFound(w, r)
	}
}

func (b *CredentialBroker) authorized(r *http.Request) bool {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return false
	}
	got := []byte(strings.TrimSpace(h[len(prefix):]))
	want := []byte(b.proxyToken)
	return len(got) == len(want) && subtle.ConstantTimeCompare(got, want) == 1
}

func (b *CredentialBroker) proxyGCP(w http.ResponseWriter, r *http.Request, tok string) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/gcp/")
	host, tail, ok := strings.Cut(rest, "/")
	if !ok || !validGoogleHost(host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return
	}
	targetBase := "https://" + host
	if b.gcpBaseURL != "" {
		targetBase = b.gcpBaseURL
	}
	targetURL := targetBase + "/" + tail
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	forwardRequest(w, r, b.httpClient, targetURL, tok)
}

func validGoogleHost(host string) bool {
	return strings.HasSuffix(host, ".googleapis.com") &&
		!strings.ContainsAny(host, "/:\\@ \t") &&
		!strings.Contains(host, "..")
}

func (b *CredentialBroker) proxyK8s(w http.ResponseWriter, r *http.Request, tok string) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/k8s/")
	parts := strings.SplitN(rest, "/", 4)
	if len(parts) < 3 {
		http.NotFound(w, r)
		return
	}
	triple := parts[0] + "/" + parts[1] + "/" + parts[2]
	if !b.allowed[triple] {
		http.Error(w, "cluster not in audit scope", http.StatusForbidden)
		return
	}
	ep, err := b.resolveClusterEndpoint(r.Context(), parts[0], parts[1], parts[2], tok)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	tail := ""
	if len(parts) == 4 {
		tail = parts[3]
	}
	targetURL := ep.baseURL + "/" + tail
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	forwardRequest(w, r, ep.client, targetURL, tok)
}

func (b *CredentialBroker) resolveClusterEndpoint(ctx context.Context, project, location, cluster, tok string) (*clusterEndpoint, error) {
	triple := project + "/" + location + "/" + cluster
	b.mu.Lock()
	cached := b.endpoints[triple]
	b.mu.Unlock()
	if cached != nil {
		return cached, nil
	}

	apiBase := "https://container.googleapis.com"
	if b.gcpBaseURL != "" {
		apiBase = b.gcpBaseURL
	}
	u := fmt.Sprintf("%s/v1/projects/%s/locations/%s/clusters/%s", apiBase, project, location, cluster)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil) //nolint:gosec // project/location/cluster matched against allowlisted GKE cluster paths
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := b.httpClient.Do(req) //nolint:gosec // target is container.googleapis.com (or test server) for allowlisted GKE cluster
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("clusters.get %s: status %d", triple, resp.StatusCode)
	}
	ep, err := parseClusterEndpoint(body, b.httpClient)
	if err != nil {
		return nil, fmt.Errorf("clusters.get %s: %w", triple, err)
	}
	b.mu.Lock()
	b.endpoints[triple] = ep
	b.mu.Unlock()
	return ep, nil
}

func parseClusterEndpoint(body []byte, defaultClient *http.Client) (*clusterEndpoint, error) {
	var rec struct {
		Endpoint                    string `json:"endpoint"`
		ControlPlaneEndpointsConfig struct {
			DNSEndpointConfig struct {
				Endpoint string `json:"endpoint"`
			} `json:"dnsEndpointConfig"`
		} `json:"controlPlaneEndpointsConfig"`
		MasterAuth struct {
			ClusterCaCertificate string `json:"clusterCaCertificate"`
		} `json:"masterAuth"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return nil, err
	}
	if dns := strings.TrimSpace(rec.ControlPlaneEndpointsConfig.DNSEndpointConfig.Endpoint); dns != "" {
		if !strings.HasPrefix(dns, "https://") && !strings.HasPrefix(dns, "http://") {
			dns = "https://" + dns
		}
		return &clusterEndpoint{baseURL: strings.TrimRight(dns, "/"), client: defaultClient}, nil
	}
	ip := strings.TrimSpace(rec.Endpoint)
	if ip == "" {
		return nil, errors.New("cluster record carries neither dnsEndpoint nor endpoint")
	}
	base := ip
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		base = "https://" + base
	}
	client := defaultClient
	if strings.HasPrefix(base, "https://") && rec.MasterAuth.ClusterCaCertificate != "" {
		pemBytes, err := base64.StdEncoding.DecodeString(rec.MasterAuth.ClusterCaCertificate)
		if err != nil {
			return nil, fmt.Errorf("clusterCaCertificate: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, errors.New("clusterCaCertificate contained no valid PEM certificates")
		}
		client = &http.Client{
			Timeout: 90 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool},
			},
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &clusterEndpoint{baseURL: strings.TrimRight(base, "/"), client: client}, nil
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailer",
	"Transfer-Encoding",
	"Upgrade",
}

func copyFilteredHeaders(dst, src http.Header) {
	var connTokens []string
	for _, v := range src.Values("Connection") {
		for tok := range strings.SplitSeq(v, ",") {
			if t := strings.TrimSpace(tok); t != "" {
				connTokens = append(connTokens, t)
			}
		}
	}
	cloned := src.Clone()
	for _, h := range hopByHopHeaders {
		cloned.Del(h)
	}
	for _, h := range connTokens {
		cloned.Del(h)
	}
	maps.Copy(dst, cloned)
}

func forwardRequest(w http.ResponseWriter, r *http.Request, client *http.Client, targetURL, tok string) {
	var body io.Reader
	if r.Body != nil && r.Body != http.NoBody && r.ContentLength != 0 {
		body = r.Body
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, body) //nolint:gosec // targetURL is validated against *.googleapis.com or clusters.get endpoint
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if body != nil && r.ContentLength > 0 {
		req.ContentLength = r.ContentLength
	}
	copyFilteredHeaders(req.Header, r.Header)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := client.Do(req) //nolint:gosec // targetURL is validated against *.googleapis.com or clusters.get endpoint
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	copyFilteredHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}
