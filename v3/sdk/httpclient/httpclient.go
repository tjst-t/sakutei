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

// Package httpclient は provider SDK の HTTP のヘルパー（設計 §6.1、E-C1・E-D1）。
// HTTP の API を相手にする provider が共通に持つもの——TLS の設定・API のパスの
// prefix・時間切れ・リトライ・認証ヘッダ・エラーの分類——をまとめる。API ごとの
// こと（署名・トークンの形・セッション・応答の本文の読み方）は provider が持つ。
//
// 決まり：
//
//   - TLS は 1.2 以上。自己署名の証明書は、CA ファイルを指定したか
//     InsecureSkipVerify を明示したときだけ許す（2 つは一緒に書けない）。
//     クライアント証明書は CertFile と KeyFile の組で渡す。
//   - リダイレクトは既定で辿らない（credential や署名した要求を別の場所へ
//     送らない）。3xx は応答のまま返す。
//   - 環境変数の proxy は既定で使わない（UseEnvironmentProxy で使う）。
//   - Timeout は 1 回の送信ごとの上限。全体の上限は要求の context が決める。
//   - リトライは既定で無い（Retry.Attempts が 2 以上のときだけ）。送り直すのは
//     冪等で安全な要求（GET・HEAD・OPTIONS）だけで、届かない・時間切れ・
//     429・502・503・504 のとき。待ちは Wait から倍にして MaxWait で止め、
//     context が終われば待たずに返す。
//   - Do は 2xx 以外の応答もエラーにせず Response で返す。状態コードの分類は
//     StatusKind、送信のエラーの分類は Error の Kind で見る。Undecidable が真の
//     エラーは「相手の状態を判断できない」もので、provider は観測を Unknown にする
//     （unknown ≠ absent、不変条件 3）。
package httpclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultTimeout は Config.Timeout を指定しないときの 1 回の送信の上限。
const DefaultTimeout = 10 * time.Second

// DefaultMaxBody は Config.MaxBody を指定しないときに読む応答の本文の上限。
const DefaultMaxBody = 8 << 20

// TLS はサーバの証明書の確かめ方とクライアント証明書。
type TLS struct {
	// CAFile はサーバの証明書を確かめる CA（PEM）のファイル。指定すれば
	// システムの CA の代わりにこれだけを使う。
	CAFile string
	// InsecureSkipVerify は証明書を確かめない（明示したときだけ）。
	InsecureSkipVerify bool
	// CertFile・KeyFile はクライアント証明書と鍵（PEM）。組で書く。
	CertFile string
	KeyFile  string
}

// Config は TLS の設定を作る。CA ファイルと InsecureSkipVerify を一緒に書いた・
// ファイルを読めない・PEM の証明書が無いときはエラー。
func (t TLS) Config() (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case t.CAFile != "" && t.InsecureSkipVerify:
		return nil, errors.New("ca_file と insecure_skip_verify は一緒に書けない")
	case t.InsecureSkipVerify:
		cfg.InsecureSkipVerify = true //nolint:gosec // 明示したときだけ
	case t.CAFile != "":
		pem, err := os.ReadFile(t.CAFile)
		if err != nil {
			return nil, fmt.Errorf("ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ca_file %s に PEM の証明書が無い", t.CAFile)
		}
		cfg.RootCAs = pool
	}
	switch {
	case (t.CertFile == "") != (t.KeyFile == ""):
		return nil, errors.New("cert_file と key_file は組で書く")
	case t.CertFile != "":
		cert, err := tls.LoadX509KeyPair(t.CertFile, t.KeyFile)
		if err != nil {
			// 鍵の中身は出さない（ファイルの在りかだけ）。
			return nil, fmt.Errorf("cert_file %s と key_file %s を読めない", t.CertFile, t.KeyFile)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// CleanBasePath は API のパスの prefix（設定の api_base_path）を確かめてそろえる。
// "/" で始まる素のパスだけを受け付け、末尾の "/" を落とす。"/" は prefix 無し
// （"" を返す）。query・fragment・エスケープ・空白・空や "." や ".." の segment は
// エラー。
func CleanBasePath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("api_base_path %q は \"/\" で始まるパスで書く（prefix 無しは \"/\"）", p)
	}
	if strings.ContainsAny(p, "?#% \t\r\n\\") {
		return "", fmt.Errorf("api_base_path %q に query・fragment・エスケープ・空白は書けない", p)
	}
	out := strings.TrimRight(p, "/")
	if out == "" {
		return "", nil
	}
	for _, seg := range strings.Split(out[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("api_base_path %q に空・\".\"・\"..\" の segment は書けない", p)
		}
	}
	return out, nil
}

// Retry はリトライの決まり。0 値はリトライしない。
type Retry struct {
	// Attempts は 1 つの要求を送る回数の上限（最初の 1 回を含む）。1 以下なら
	// 送り直さない。
	Attempts int
	// Wait は最初の送り直しまでの待ち（0 なら 200ms）。2 回目からは倍にする。
	Wait time.Duration
	// MaxWait は 1 回の待ちの上限（0 なら 5s）。応答の Retry-After もこれで止める。
	MaxWait time.Duration
}

// Authorizer は送る直前の要求に認証ヘッダを付ける。リトライでは送るたびに呼ぶ。
// credential を読めなければエラーを返す（Do は KindCredentials にする）。
type Authorizer func(ctx context.Context, req *http.Request) error

// Basic は Basic 認証の Authorizer。password は送るたびに呼ぶ（値を持たない）。
func Basic(username string, password func(ctx context.Context) (string, error)) Authorizer {
	return func(ctx context.Context, req *http.Request) error {
		pw, err := password(ctx)
		if err != nil {
			return err
		}
		req.SetBasicAuth(username, pw)
		return nil
	}
}

// Bearer は Authorization: Bearer <token> を付ける Authorizer。
func Bearer(token func(ctx context.Context) (string, error)) Authorizer {
	return Header("Authorization", func(ctx context.Context) (string, error) {
		t, err := token(ctx)
		if err != nil {
			return "", err
		}
		return "Bearer " + t, nil
	})
}

// Header は name のヘッダに value の結果を付ける Authorizer（API ごとの
// トークンの形に使う）。
func Header(name string, value func(ctx context.Context) (string, error)) Authorizer {
	return func(ctx context.Context, req *http.Request) error {
		v, err := value(ctx)
		if err != nil {
			return err
		}
		req.Header.Set(name, v)
		return nil
	}
}

// Config は Client の設定。
type Config struct {
	TLS TLS
	// Timeout は 1 回の送信の上限（応答の本文を読み終えるまで）。0 なら
	// DefaultTimeout、負なら上限無し（要求の context に任せる）。
	Timeout time.Duration
	// MaxBody は読む応答の本文の上限（0 なら DefaultMaxBody）。超えた分は読まず、
	// Response.Truncated を立てる。
	MaxBody int64
	// FollowRedirects はリダイレクトを辿る（既定は辿らない）。
	FollowRedirects bool
	// UseEnvironmentProxy は環境変数の proxy（HTTPS_PROXY など）を使う。
	UseEnvironmentProxy bool
	// Retry はリトライの決まり（0 値はリトライしない）。
	Retry Retry
	// Auth は送るたびに認証ヘッダを付ける（nil なら付けない）。
	Auth Authorizer
	// DialContext は接続を作る（nil なら net/http の既定）。名前を別のアドレスへ
	// 向けるとき（テストの偽サーバなど）に使う。
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Client は 1 つの相手（と 1 つの credential）への HTTP の送信。並行に使ってよい。
type Client struct {
	hc      *http.Client
	maxBody int64
	retry   Retry
	auth    Authorizer
}

// New は cfg の Client を作る。TLS の設定が誤っていればエラー。
func New(cfg Config) (*Client, error) {
	tlsCfg, err := cfg.TLS.Config()
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	if !cfg.UseEnvironmentProxy {
		tr.Proxy = nil
	}
	if cfg.DialContext != nil {
		tr.DialContext = cfg.DialContext
	}
	timeout := cfg.Timeout
	switch {
	case timeout == 0:
		timeout = DefaultTimeout
	case timeout < 0:
		timeout = 0
	}
	hc := &http.Client{Transport: tr, Timeout: timeout}
	if !cfg.FollowRedirects {
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	maxBody := cfg.MaxBody
	if maxBody <= 0 {
		maxBody = DefaultMaxBody
	}
	return &Client{hc: hc, maxBody: maxBody, retry: cfg.Retry, auth: cfg.Auth}, nil
}

// WithoutTimeout は同じ接続（transport）・決まりで、1 回の送信の上限を持たない
// Client を返す（大きなファイルの送信など、上限を要求の context に任せるとき）。
func (c *Client) WithoutTimeout() *Client {
	hc := *c.hc
	hc.Timeout = 0
	cp := *c
	cp.hc = &hc
	return &cp
}

// Response は読み終えた応答。
type Response struct {
	StatusCode int
	// Status は "404 Not Found" の形（net/http の Response.Status）。
	Status string
	Header http.Header
	Body   []byte
	// Truncated は本文が MaxBody を超えたので途中までしか読んでいないこと。
	Truncated bool
}

// Do は req を送り、応答の本文を読み終えて返す。2xx 以外の応答もエラーにしない
// （分類は StatusKind）。送れない・応答を読めないときは *Error を返す。
// 送り直すときは req.GetBody で本文を作り直す（作り直せない本文の要求は送り
// 直さない）。
func (c *Client) Do(req *http.Request) (*Response, error) {
	ctx := req.Context()
	attempts := c.retry.Attempts
	if attempts < 1 || !retryableMethod(req.Method) || (req.Body != nil && req.Body != http.NoBody && req.GetBody == nil) {
		attempts = 1
	}
	wait := c.retry.Wait
	if wait <= 0 {
		wait = 200 * time.Millisecond
	}
	maxWait := c.retry.MaxWait
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	for i := 1; ; i++ {
		r := req
		if i > 1 {
			r = req.Clone(ctx)
			if req.GetBody != nil {
				body, err := req.GetBody()
				if err != nil {
					return nil, &Error{Kind: KindUnreachable, Method: req.Method, URL: redactURL(req), Err: err}
				}
				r.Body = body
			}
		}
		resp, err := c.once(r)
		if i >= attempts || !retryable(ctx, resp, err) {
			return resp, err
		}
		d := wait
		if resp != nil {
			if ra, ok := retryAfter(resp.Header.Get("Retry-After")); ok {
				d = ra
			}
		}
		d = min(d, maxWait)
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return resp, err
		case <-t.C:
		}
		wait = min(wait*2, maxWait)
	}
}

// once は 1 回送る。
func (c *Client) once(req *http.Request) (*Response, error) {
	ctx := req.Context()
	fail := func(kind Kind, status int, err error) error {
		var ue *url.Error
		if errors.As(err, &ue) {
			// net/http のエラーは query つきの URL を持つ。query を除いた URL にする。
			cp := *ue
			cp.URL = redactURL(req)
			err = &cp
		}
		return &Error{Kind: kind, Method: req.Method, URL: redactURL(req), StatusCode: status, Err: err}
	}
	if c.auth != nil {
		if err := c.auth(ctx, req); err != nil {
			return nil, fail(KindCredentials, 0, err)
		}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fail(transportKind(ctx, err), 0, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		return nil, fail(transportKind(ctx, err), resp.StatusCode, err)
	}
	out := &Response{StatusCode: resp.StatusCode, Status: resp.Status, Header: resp.Header, Body: data}
	if int64(len(data)) > c.maxBody {
		out.Body, out.Truncated = data[:c.maxBody], true
	}
	return out, nil
}

// redactURL は query を除いた URL（エラーに出す。query に値を載せる API があるので）。
func redactURL(req *http.Request) string {
	if req.URL == nil {
		return ""
	}
	u := *req.URL
	u.User, u.RawQuery, u.Fragment = nil, "", ""
	return u.String()
}

func retryableMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// retryable は送り直してよい結果かを返す。
func retryable(ctx context.Context, resp *Response, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if err != nil {
		k := KindOf(err)
		return k == KindUnreachable || k == KindTimeout
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryAfter は Retry-After（秒か HTTP の日付）を読む。
func retryAfter(v string) (time.Duration, bool) {
	if v == "" {
		return 0, false
	}
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s >= 0 {
		return time.Duration(s) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(time.Until(t), 0), true
	}
	return 0, false
}

// transportKind は送信のエラーを分ける。
func transportKind(ctx context.Context, err error) Kind {
	switch {
	case ctx.Err() != nil:
		return KindCanceled
	case IsCertificateError(err):
		return KindCertificate
	case isTimeout(err):
		return KindTimeout
	}
	return KindUnreachable
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// IsCertificateError は err がサーバの証明書を確かめられなかったこと（知らない CA・
// ホスト名が合わない・期限切れなど）かを返す。
func IsCertificateError(err error) bool {
	var verr *tls.CertificateVerificationError
	var uerr x509.UnknownAuthorityError
	var herr x509.HostnameError
	var ierr x509.CertificateInvalidError
	return errors.As(err, &verr) || errors.As(err, &uerr) || errors.As(err, &herr) || errors.As(err, &ierr)
}
