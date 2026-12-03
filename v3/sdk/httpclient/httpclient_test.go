// Copyright 2026 tjst-t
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

package httpclient_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/sdk/httpclient"
)

// writeCA は srv の証明書を PEM で書いたファイルを返す。
func writeCA(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func get(t *testing.T, c *httpclient.Client, ctx context.Context, url string) (*httpclient.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(req)
}

func mustNew(t *testing.T, cfg httpclient.Config) *httpclient.Client {
	t.Helper()
	c, err := httpclient.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func ok(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }

func TestTLSCAFile(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(ok))
	defer srv.Close()

	// CA を書かなければ自己署名を拒む（KindCertificate、判断できない側ではない）。
	_, err := get(t, mustNew(t, httpclient.Config{}), context.Background(), srv.URL)
	if httpclient.KindOf(err) != httpclient.KindCertificate || httpclient.Undecidable(err) {
		t.Fatalf("without CA: err = %v (kind %v)", err, httpclient.KindOf(err))
	}
	// CA ファイルで確かめる。
	c := mustNew(t, httpclient.Config{TLS: httpclient.TLS{CAFile: writeCA(t, srv)}})
	resp, err := get(t, c, context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 200 || string(resp.Body) != "ok" {
		t.Fatalf("with CA: resp %+v err %v", resp, err)
	}
	// 明示した InsecureSkipVerify。
	c = mustNew(t, httpclient.Config{TLS: httpclient.TLS{InsecureSkipVerify: true}})
	if _, err := get(t, c, context.Background(), srv.URL); err != nil {
		t.Fatalf("insecure: %v", err)
	}
}

func TestTLSConfigErrors(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "x.pem")
	if err := os.WriteFile(notPEM, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		tls  httpclient.TLS
		want string
	}{
		"CA と insecure": {httpclient.TLS{CAFile: notPEM, InsecureSkipVerify: true}, "一緒に書けない"},
		"CA が無い":        {httpclient.TLS{CAFile: filepath.Join(dir, "none.pem")}, "ca_file"},
		"PEM でない":       {httpclient.TLS{CAFile: notPEM}, "PEM"},
		"証明書だけ":         {httpclient.TLS{CertFile: notPEM}, "組で書く"},
		"鍵を読めない":        {httpclient.TLS{CertFile: notPEM, KeyFile: notPEM}, "読めない"},
	} {
		if _, err := httpclient.New(httpclient.Config{TLS: tc.tls}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

// writeClientCert は自己署名のクライアント証明書と鍵を書き、その証明書を返す。
func writeClientCert(t *testing.T) (certFile, keyFile string, cert *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "client.example.com"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ = x509.ParseCertificate(der)
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certFile, keyFile = filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	_ = os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0o600)
	return certFile, keyFile, cert
}

func TestTLSClientCertificate(t *testing.T) {
	certFile, keyFile, cert := writeClientCert(t)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.TLS.PeerCertificates[0].Subject.CommonName)
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	srv.StartTLS()
	defer srv.Close()
	ca := writeCA(t, srv)

	c := mustNew(t, httpclient.Config{TLS: httpclient.TLS{CAFile: ca, CertFile: certFile, KeyFile: keyFile}})
	resp, err := get(t, c, context.Background(), srv.URL)
	if err != nil || string(resp.Body) != "client.example.com" {
		t.Fatalf("with client cert: resp %+v err %v", resp, err)
	}
	// クライアント証明書が無ければサーバが断る（送れない）。
	c = mustNew(t, httpclient.Config{TLS: httpclient.TLS{CAFile: ca}})
	if _, err := get(t, c, context.Background(), srv.URL); err == nil {
		t.Fatal("without client cert: succeeded")
	}
}

func TestCleanBasePath(t *testing.T) {
	for in, want := range map[string]string{
		"/":              "",
		"/api2/json":     "/api2/json",
		"/api2/json/":    "/api2/json",
		"/mock/pve/api/": "/mock/pve/api",
	} {
		got, err := httpclient.CleanBasePath(in)
		if err != nil || got != want {
			t.Errorf("CleanBasePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"", "api", "/a/../b", "/a//b", "/a/./b", "/a?x", "/a#f", "/a%2f", "/a b", `/a\b`} {
		if _, err := httpclient.CleanBasePath(in); err == nil || !strings.Contains(err.Error(), "api_base_path") {
			t.Errorf("CleanBasePath(%q) err = %v", in, err)
		}
	}
}

func TestRetryIdempotent(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	c := mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 3, Wait: time.Millisecond}})
	resp, err := get(t, c, context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 200 || n.Load() != 3 {
		t.Fatalf("GET: resp %+v err %v attempts %d", resp, err, n.Load())
	}

	// 回数の上限：最後の応答（503）をそのまま返す。
	n.Store(-10)
	resp, err = get(t, c, context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 503 || n.Load() != -7 {
		t.Fatalf("capped: resp %+v err %v n %d", resp, err, n.Load())
	}
	if httpclient.StatusKind(resp.StatusCode) != httpclient.KindServer || !httpclient.StatusKind(resp.StatusCode).Undecidable() {
		t.Fatalf("503 kind = %v", httpclient.StatusKind(resp.StatusCode))
	}

	// 冪等でない要求（POST）は送り直さない。
	n.Store(0)
	req, _ := http.NewRequest(http.MethodPost, srv.URL, strings.NewReader("x"))
	resp, err = c.Do(req)
	if err != nil || resp.StatusCode != 503 || n.Load() != 1 {
		t.Fatalf("POST: resp %+v err %v attempts %d", resp, err, n.Load())
	}

	// リトライの既定は無し。
	n.Store(0)
	resp, err = get(t, mustNew(t, httpclient.Config{}), context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 503 || n.Load() != 1 {
		t.Fatalf("default: resp %+v err %v attempts %d", resp, err, n.Load())
	}
}

func TestRetryNotOnClientError(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	c := mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 5, Wait: time.Millisecond}})
	resp, err := get(t, c, context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 404 || n.Load() != 1 {
		t.Fatalf("resp %+v err %v attempts %d", resp, err, n.Load())
	}
	if k := httpclient.StatusKind(404); k != httpclient.KindRequest || k.Undecidable() {
		t.Fatalf("404 kind = %v", k)
	}
}

func TestRetryUnreachable(t *testing.T) {
	// 閉じたポート：届かない。送り直しても届かない。
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c := mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 3, Wait: time.Millisecond}})
	_, err = get(t, c, context.Background(), "http://"+addr+"/x?token=secret")
	if httpclient.KindOf(err) != httpclient.KindUnreachable || !httpclient.Undecidable(err) {
		t.Fatalf("err = %v (kind %v)", err, httpclient.KindOf(err))
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("error carries the query: %v", err)
	}
}

func TestRetryAfterCappedAndCancel(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	// Retry-After は MaxWait で止める。
	c := mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 2, Wait: time.Millisecond, MaxWait: 10 * time.Millisecond}})
	start := time.Now()
	resp, err := get(t, c, context.Background(), srv.URL)
	if err != nil || resp.StatusCode != 429 || n.Load() != 2 || time.Since(start) > 5*time.Second {
		t.Fatalf("resp %+v err %v attempts %d took %v", resp, err, n.Load(), time.Since(start))
	}

	// 待っている間に context が終われば待たずに返す。
	n.Store(0)
	c = mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 5, Wait: time.Hour, MaxWait: time.Hour}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	resp, err = get(t, c, ctx, srv.URL)
	if err != nil || resp.StatusCode != 429 || n.Load() != 1 || time.Since(start) > 5*time.Second {
		t.Fatalf("cancel: resp %+v err %v attempts %d took %v", resp, err, n.Load(), time.Since(start))
	}
}

func TestTimeoutAndCancel(t *testing.T) {
	release := make(chan struct{})
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	// 1 回の送信の上限：KindTimeout。送り直しても時間切れ。
	c := mustNew(t, httpclient.Config{Timeout: 50 * time.Millisecond, Retry: httpclient.Retry{Attempts: 2, Wait: time.Millisecond}})
	_, err := get(t, c, context.Background(), srv.URL)
	if httpclient.KindOf(err) != httpclient.KindTimeout || !httpclient.Undecidable(err) || n.Load() != 2 {
		t.Fatalf("timeout: err = %v (kind %v) attempts %d", err, httpclient.KindOf(err), n.Load())
	}

	// 要求の context の取り消し：KindCanceled。送り直さない。
	n.Store(0)
	c = mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 3, Wait: time.Millisecond}})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err = get(t, c, ctx, srv.URL)
	if httpclient.KindOf(err) != httpclient.KindCanceled || !httpclient.Undecidable(err) || n.Load() != 1 {
		t.Fatalf("cancel: err = %v (kind %v) attempts %d", err, httpclient.KindOf(err), n.Load())
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: err does not wrap context.Canceled: %v", err)
	}

	// WithoutTimeout は上限を context に任せる。
	c = mustNew(t, httpclient.Config{Timeout: 10 * time.Millisecond}).WithoutTimeout()
	ctx, cancel = context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	_, err = get(t, c, ctx, srv.URL)
	if httpclient.KindOf(err) != httpclient.KindCanceled {
		t.Fatalf("without timeout: err = %v (kind %v)", err, httpclient.KindOf(err))
	}
}

func TestStatusKind(t *testing.T) {
	for code, want := range map[int]httpclient.Kind{
		200: 0, 204: 0, 302: 0, 400: httpclient.KindRequest, 401: httpclient.KindAuth, 403: httpclient.KindAuth,
		404: httpclient.KindRequest, 500: httpclient.KindServer, 501: httpclient.KindServer, 595: httpclient.KindServer,
	} {
		if got := httpclient.StatusKind(code); got != want {
			t.Errorf("StatusKind(%d) = %v, want %v", code, got, want)
		}
	}
	for k, want := range map[httpclient.Kind]bool{
		httpclient.KindUnreachable: true, httpclient.KindTimeout: true, httpclient.KindCanceled: true, httpclient.KindServer: true,
		httpclient.KindCertificate: false, httpclient.KindCredentials: false, httpclient.KindAuth: false, httpclient.KindRequest: false, 0: false,
	} {
		if k.Undecidable() != want {
			t.Errorf("%v.Undecidable() = %v", k, !want)
		}
	}
}

func TestAuthorizers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("Authorization")+"|"+r.Header.Get("X-Token"))
	}))
	defer srv.Close()
	secret := func(context.Context) (string, error) { return "s3cr3t", nil }
	for name, tc := range map[string]struct {
		auth httpclient.Authorizer
		want string
	}{
		"basic":  {httpclient.Basic("u", secret), "Basic dTpzM2NyM3Q=|"},
		"bearer": {httpclient.Bearer(secret), "Bearer s3cr3t|"},
		"header": {httpclient.Header("X-Token", secret), "|s3cr3t"},
	} {
		resp, err := get(t, mustNew(t, httpclient.Config{Auth: tc.auth}), context.Background(), srv.URL)
		if err != nil || string(resp.Body) != tc.want {
			t.Errorf("%s: body %q err %v", name, resp.Body, err)
		}
	}

	// credential を用意できなければ送らない（KindCredentials）。
	var hits atomic.Int32
	srv2 := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv2.Close()
	bad := httpclient.Bearer(func(context.Context) (string, error) { return "", errors.New("token file missing") })
	_, err := get(t, mustNew(t, httpclient.Config{Auth: bad}), context.Background(), srv2.URL)
	if httpclient.KindOf(err) != httpclient.KindCredentials || hits.Load() != 0 {
		t.Fatalf("err = %v (kind %v) hits %d", err, httpclient.KindOf(err), hits.Load())
	}
}

func TestRedirectAndBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, strings.Repeat("x", 100))
	}))
	defer srv.Close()

	// 既定はリダイレクトを辿らない。
	c := mustNew(t, httpclient.Config{MaxBody: 10})
	resp, err := get(t, c, context.Background(), srv.URL+"/redirect")
	if err != nil || resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/target" {
		t.Fatalf("redirect: resp %+v err %v", resp, err)
	}
	// 本文の上限。
	resp, err = get(t, c, context.Background(), srv.URL+"/target")
	if err != nil || len(resp.Body) != 10 || !resp.Truncated {
		t.Fatalf("body: len %d truncated %v err %v", len(resp.Body), resp.Truncated, err)
	}
	// FollowRedirects で辿る。
	c = mustNew(t, httpclient.Config{FollowRedirects: true})
	resp, err = get(t, c, context.Background(), srv.URL+"/redirect")
	if err != nil || resp.StatusCode != 200 || len(resp.Body) != 100 || resp.Truncated {
		t.Fatalf("follow: resp %+v err %v", resp, err)
	}
}

func TestRetryResendsBody(t *testing.T) {
	// PUT は送り直さないが、GET に本文を付けた要求でも GetBody で作り直す。
	var bodies []string
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()
	c := mustNew(t, httpclient.Config{Retry: httpclient.Retry{Attempts: 2, Wait: time.Millisecond}})
	req, _ := http.NewRequest(http.MethodGet, srv.URL, strings.NewReader("query"))
	resp, err := c.Do(req)
	if err != nil || resp.StatusCode != 200 || strings.Join(bodies, ",") != "query,query" {
		t.Fatalf("resp %+v err %v bodies %q", resp, err, bodies)
	}
}
