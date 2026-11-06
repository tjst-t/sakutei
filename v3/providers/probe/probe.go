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

// Package probe は tcp・ssh・http の到達を観測するだけの provider（設計 §7.1、
// E-B13・N-B17）。v2 で nftables・netconf の中にあった到達の確認をここに集め、
// 依存の待ち（depends_on の when）・confirm・Procedure の wait の Condition から読む。
//
//	providers:                          # 接続設定
//	  probe:
//	    module: probe
//	    settings:
//	      timeout: 5s                   # 1 つの到達の確認の上限（既定 5s）
//	      hosts: {fw1: 192.0.2.1}       # 任意。ID のホスト名 → 接続するアドレス
//	      ca_file: /etc/sakutei/ca.pem  # 任意。https の検証に使う CA（か insecure_skip_verify: true）
//
//	resources:                          # intent
//	  - type: fw/chain
//	    id: fw1/inet/filter/input
//	    apply:
//	      transaction:
//	        confirm:
//	          - {phase: after, when: 'observe(probe/tcp/fw1:22).reachable == true'}
//
// type と ID（どれも観測だけ）：
//
//   - tcp：ID は "<ホスト>:<ポート>"。field reachable（Bool）。
//   - ssh：ID は "<ホスト>[:<ポート>]"（既定 22）。接続してバナー（"SSH-" で始まる
//     1 行）を読む。field reachable・banner（String）。
//   - http：ID は URL（http:// か https://）。GET を 1 回送り、本文は読み捨てる。
//     リダイレクトは追わない。field reachable・status（Int、HTTP のステータス）。
//
// 観測の 4 つの答え（§3.3）との対応：
//
//   - 相手が答えた（tcp の接続ができた・ssh のバナーを読めた・http の応答を
//     受けた）は Present で reachable: true。http は 5xx でも到達はしている
//     （status を Condition で比べる）。
//   - 相手が接続を拒否した（RST、ECONNREFUSED）は Present で reachable: false。
//     「閉じている」と言えるのはこのときだけ。
//   - 時間切れ・名前を引けない・経路が無い・接続のあとに切られた・TLS の検証の
//     失敗・ssh のバナーが無いか形が違うは Unknown（Absent と読まない、
//     不変条件 3、E-K1）。届かないのか自分の側の故障なのかを見分けられないので、
//     reachable: false と答えない。だから `reachable == true` も
//     `reachable == false` も、時間切れでは真にならない（Condition の三値）。
//   - 作業中（Converging）と Absent は返さない。
//
// List・Apply・Delete を持たない（Range・fields・ensure: absent は読み込み時に
// エラーにする）。結果を cycle をまたいで持たない（P1）。
package probe

import (
	"bufio"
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
	"sync"
	"syscall"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
)

// Version は Schema のバージョン。読み方・field を変えたら上げる（E-J12）。
const Version = "probe/1"

// type の名前。
const (
	KindTCP  = "tcp"
	KindSSH  = "ssh"
	KindHTTP = "http"
)

// field。
const (
	FieldReachable = "reachable"
	FieldBanner    = "banner"
	FieldStatus    = "status"
)

// DefaultTimeout は timeout を省いたときの 1 つの到達の確認の上限。
const DefaultTimeout = 5 * time.Second

// Parallel は 1 回の Observe で同時に確かめる数の上限。
const Parallel = 16

// maxBanner は ssh のバナーの 1 行の上限（RFC 4253 は 255 バイト）。
const maxBanner = 255

// Provider は probe の provider。
type Provider struct {
	timeout time.Duration
	hosts   map[string]string
	tls     *tls.Config
}

var (
	_ core.Provider  = (*Provider)(nil)
	_ core.Validator = (*Provider)(nil)
)

// Module は settings から provider を作る（load.Module）。
func Module(settings map[string]any) (core.Provider, error) {
	p := &Provider{timeout: DefaultTimeout, hosts: map[string]string{}}
	var caFile string
	insecure := false
	for k, v := range settings {
		switch k {
		case "timeout":
			s, _ := v.(string)
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("settings.timeout %v は正の時間（5s など）", v)
			}
			p.timeout = d
		case "hosts":
			m, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("settings.hosts はマップ（ホスト名 → アドレス）で書く")
			}
			for name, a := range m {
				addr, ok := a.(string)
				if !ok || addr == "" || strings.ContainsAny(addr, "/ ") || (strings.Contains(addr, ":") && net.ParseIP(addr) == nil) ||
					strings.ContainsAny(name, ":/ ") || name == "" {
					return nil, fmt.Errorf("settings.hosts.%s: ホスト名 → アドレス（192.0.2.1 など。ポートは書かない）で書く", name)
				}
				p.hosts[name] = addr
			}
		case "ca_file":
			s, ok := v.(string)
			if !ok || s == "" {
				return nil, errors.New("settings.ca_file は文字列で書く")
			}
			caFile = s
		case "insecure_skip_verify":
			b, ok := v.(bool)
			if !ok {
				return nil, errors.New("settings.insecure_skip_verify は true か false")
			}
			insecure = b
		default:
			return nil, fmt.Errorf("settings に不明な field %q（書ける field: ca_file, hosts, insecure_skip_verify, timeout）", k)
		}
	}
	if insecure && caFile != "" {
		return nil, errors.New("settings.ca_file と insecure_skip_verify は一緒に書けない")
	}
	p.tls = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: insecure} //nolint:gosec // 明示したときだけ
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("settings.ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("settings.ca_file %s に証明書が無い", caFile)
		}
		p.tls.RootCAs = pool
	}
	return p, nil
}

// Schema は type tcp・ssh・http（どれも観測だけ、E-B13）。
func (p *Provider) Schema() core.Schema {
	reach := core.FieldSpec{Type: core.Bool}
	return core.Schema{Version: Version, Kinds: map[string]core.KindSchema{
		KindTCP:  {ObserveOnly: true, Fields: map[string]core.FieldSpec{FieldReachable: reach}},
		KindSSH:  {ObserveOnly: true, Fields: map[string]core.FieldSpec{FieldReachable: reach, FieldBanner: {Type: core.String}}},
		KindHTTP: {ObserveOnly: true, Fields: map[string]core.FieldSpec{FieldReachable: reach, FieldStatus: {Type: core.Int}}},
	}}
}

// target は ID が指す相手。
type target struct {
	kind string
	addr string   // tcp・ssh：<ホスト>:<ポート>
	url  *url.URL // http
}

// parseID は ID を読む。
func parseID(id core.ID) (target, error) {
	switch k := id.Kind(); k {
	case KindTCP, KindSSH:
		host, port, err := net.SplitHostPort(id.Name)
		if err != nil && k == KindSSH {
			// ポートを省いた ssh（"fw1"・"[2001:db8::1]"）。
			host, port = id.Name, "22"
			if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
				host = host[1 : len(host)-1]
			} else if strings.Contains(host, ":") {
				host = ""
			}
		}
		n, err := strconv.Atoi(port)
		if host == "" || strings.ContainsAny(host, "/ ") || err != nil || n < 1 || n > 65535 {
			return target{}, fmt.Errorf("id %q は <ホスト>:<ポート>（ポートは 1〜65535）", id.Name)
		}
		return target{kind: k, addr: net.JoinHostPort(host, port)}, nil
	case KindHTTP:
		u, err := url.Parse(id.Name)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			return target{}, fmt.Errorf("id %q は http(s) の URL（https://www.example.com/healthz など）", id.Name)
		case u.User != nil:
			return target{}, fmt.Errorf("id %q に credential を書かない", id.Name)
		case u.Fragment != "":
			return target{}, fmt.Errorf("id %q に # を書かない", id.Name)
		}
		return target{kind: k, url: u}, nil
	}
	return target{}, fmt.Errorf("知らない type %q（tcp・ssh・http）", id.Kind())
}

// Validate は宣言を確かめる（E-M3）。Range・fields・ensure: absent は書けない。
func (p *Provider) Validate(res []core.Resource, ranges []core.Range) []core.Diagnostic {
	var diags []core.Diagnostic
	rej := func(o core.Origin, target, format string, a ...any) {
		diags = append(diags, core.Diagnostic{Severity: core.Reject, Origin: o, Target: target, Message: fmt.Sprintf(format, a...)})
	}
	for _, rg := range ranges {
		rej(rg.Origin, "ranges", "probe は Range を持たない（観測だけで List と prune が無い）")
	}
	for _, r := range res {
		target := r.ID.String()
		if _, err := parseID(r.ID); err != nil {
			rej(r.Origin, target, "%v", err)
			continue
		}
		if len(r.Fields) > 0 {
			rej(r.Origin, target, "probe の宣言に fields は書けない（比べ方は Condition に書く：observe(%s).reachable == true など）", target)
		}
		if r.Ensure == core.EnsureAbsent {
			rej(r.Origin, target, "probe は観測だけで ensure: absent は書けない")
		}
	}
	return diags
}

// Observe は ID ごとに 1 回確かめる（同時に Parallel まで）。
func (p *Provider) Observe(ctx context.Context, ids []core.ID) (map[core.ID]core.Observation, error) {
	out := make(map[core.ID]core.Observation, len(ids))
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, Parallel)
	for _, id := range ids {
		t, err := parseID(id)
		if err != nil {
			out[id] = core.Observation{Availability: core.Unknown, Note: err.Error()}
			continue
		}
		wg.Add(1)
		go func(id core.ID, t target) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			cctx, cancel := context.WithTimeout(ctx, p.timeout)
			o := p.probe(cctx, t)
			cancel()
			mu.Lock()
			out[id] = o
			mu.Unlock()
		}(id, t)
	}
	wg.Wait()
	return out, nil
}

func (p *Provider) probe(ctx context.Context, t target) core.Observation {
	switch t.kind {
	case KindTCP:
		c, err := p.dial(ctx, t.addr)
		if err != nil {
			return failed(t.addr, err)
		}
		c.Close()
		return present(core.Fields{FieldReachable: true})
	case KindSSH:
		return p.probeSSH(ctx, t.addr)
	default:
		return p.probeHTTP(ctx, t.url)
	}
}

// dial は hosts の別名を引いてから接続する。
func (p *Provider) dial(ctx context.Context, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if a, ok := p.hosts[host]; ok {
		addr = net.JoinHostPort(a, port)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

func (p *Provider) probeSSH(ctx context.Context, addr string) core.Observation {
	c, err := p.dial(ctx, addr)
	if err != nil {
		return failed(addr, err)
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = c.SetReadDeadline(dl)
	}
	// RFC 4253 §4.2：サーバは "SSH-" の行の前にほかの行を送ってよい。
	r := bufio.NewReaderSize(io.LimitReader(c, 8<<10), 8<<10)
	for {
		line, err := r.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "SSH-") {
			if len(line) > maxBanner {
				line = line[:maxBanner]
			}
			if !strings.HasPrefix(line, "SSH-2.0-") && !strings.HasPrefix(line, "SSH-1.99-") {
				return unknown("%s: ssh のバナー %q は SSH 2.0 でない", addr, line)
			}
			return present(core.Fields{FieldReachable: true, FieldBanner: line})
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return unknown("%s: 接続できたが ssh のバナーが来ないまま切られた", addr)
			}
			if os.IsTimeout(err) || errors.Is(err, context.DeadlineExceeded) {
				return unknown("%s: 接続できたが ssh のバナーが %s のあいだに来ない", addr, p.timeout)
			}
			return unknown("%s: ssh のバナーを読めない: %v", addr, err)
		}
	}
}

func (p *Provider) probeHTTP(ctx context.Context, u *url.URL) core.Observation {
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         func(ctx context.Context, _, addr string) (net.Conn, error) { return p.dial(ctx, addr) },
		TLSClientConfig:     p.tls.Clone(),
		TLSHandshakeTimeout: p.timeout,
		DisableKeepAlives:   true,
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr,
		// 到達を確かめるだけ。リダイレクト先へは行かない（3xx を status で返す）。
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return unknown("%s: %v", u.Redacted(), err)
	}
	req.Header.Set("User-Agent", "sakutei-probe/1")
	resp, err := client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return failed(u.Host, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	return present(core.Fields{FieldReachable: true, FieldStatus: int64(resp.StatusCode)})
}

// failed は接続のエラーを答えにする。拒否だけが reachable: false で、ほかは Unknown。
func failed(addr string, err error) core.Observation {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return present(core.Fields{FieldReachable: false})
	}
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return unknown("%s: 時間切れ（届かないのか自分の側の故障なのか分からない）", addr)
	}
	return unknown("%s: %v", addr, err)
}

func present(f core.Fields) core.Observation {
	return core.Observation{Availability: core.Present, Fields: f}
}

func unknown(format string, a ...any) core.Observation {
	return core.Observation{Availability: core.Unknown, Note: fmt.Sprintf(format, a...)}
}

// List は持たない（観測だけ）。
func (p *Provider) List(context.Context, core.Range) (core.Listing, error) {
	return core.Listing{}, errors.New("probe は List を持たない")
}

// Apply は持たない（観測だけ。コアは ObserveOnly の type には呼ばない）。
func (p *Provider) Apply(context.Context, core.WriteContext, core.ID, core.Fields, core.Observation) error {
	return errors.New("probe は観測だけで Apply を持たない")
}

// Delete は拒否する（観測だけ）。
func (p *Provider) Delete(context.Context, core.WriteContext, core.ID, core.Observation) error {
	return &core.RefuseError{Reason: "probe は観測だけで消せない"}
}
