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

package probe_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/providers/probe"
	"github.com/tjst-t/sakutei/v3/sdk/contract"
)

// sshServer は接続ごとにバナーを返すテスト用のサーバ（鍵の交換はしない）。
type sshServer struct {
	ln    net.Listener
	mu    sync.Mutex
	fault string
}

func (s *sshServer) set(f string) { s.mu.Lock(); s.fault = f; s.mu.Unlock() }

func newSSHServer(t *testing.T) *sshServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &sshServer{ln: ln}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				s.mu.Lock()
				fault := s.fault
				s.mu.Unlock()
				switch fault {
				case "down":
					return
				case "slow":
					time.Sleep(time.Second)
					return
				case "broken":
					io.WriteString(c, "HTTP/1.1 400 Bad Request\r\n\r\n")
					return
				}
				io.WriteString(c, "a comment line before the banner\r\nSSH-2.0-OpenSSH_9.6 test\r\n")
				_, _ = io.Copy(io.Discard, c)
			}(c)
		}
	}()
	return s
}

func (s *sshServer) port() string {
	_, p, _ := net.SplitHostPort(s.ln.Addr().String())
	return p
}

type httpServer struct {
	srv   *httptest.Server
	mu    sync.Mutex
	fault string
}

func (h *httpServer) set(f string) { h.mu.Lock(); h.fault = f; h.mu.Unlock() }

func newHTTPServer(t *testing.T) *httpServer {
	t.Helper()
	h := &httpServer{}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		fault := h.fault
		h.mu.Unlock()
		switch fault {
		case "down":
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					c.Close()
					return
				}
			}
		case "slow":
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
			return
		}
		switch r.URL.Path {
		case "/healthz":
			io.WriteString(w, "ok")
		case "/old":
			http.Redirect(w, r, "http://other.example.com/", http.StatusFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// closedPort は使われていない 127.0.0.1 のポート（接続は拒否される）。
func closedPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, p, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close()
	return p
}

func newProvider(t *testing.T, settings map[string]any) *probe.Provider {
	t.Helper()
	if settings == nil {
		settings = map[string]any{}
	}
	if _, ok := settings["timeout"]; !ok {
		settings["timeout"] = "300ms"
	}
	p, err := probe.Module(settings)
	if err != nil {
		t.Fatal(err)
	}
	return p.(*probe.Provider)
}

func id(kind, name string) core.ID { return core.ID{Type: "probe/" + kind, Name: name} }

// 契約テストは ssh と http で回す（tcp は接続できれば必ず届くので、相手の故障を
// 注入できない。tcp の答えは TestTCP で確かめる）。
func TestContract(t *testing.T) {
	contract.Run(t, func(t *testing.T) contract.Target {
		s, h := newSSHServer(t), newHTTPServer(t)
		p := newProvider(t, map[string]any{"hosts": map[string]any{"gw": "127.0.0.1"}})
		ssh := id("ssh", "gw:"+s.port())
		web := id("http", h.srv.URL+"/healthz")
		return contract.Target{
			Provider:  p,
			Resources: []core.Resource{{ID: ssh}, {ID: web}},
			Observed:  []core.ID{ssh, web, id("http", h.srv.URL+"/down")},
			Faults: map[string]func(){
				"接続を切る": func() { s.set("down"); h.set("down") },
				"時間切れ":  func() { s.set("slow"); h.set("slow") },
				"壊れた出力": func() { s.set("broken"); h.set("down") },
			},
		}
	})
}

// 接続できれば reachable: true、拒否されれば reachable: false（Present）。
// 時間切れ・名前を引けないは Unknown（E-B13・不変条件 3）。
func TestTCP(t *testing.T) {
	s := newSSHServer(t)
	p := newProvider(t, map[string]any{"hosts": map[string]any{"fw1": "127.0.0.1"}})
	open, closed := id("tcp", "127.0.0.1:"+s.port()), id("tcp", "127.0.0.1:"+closedPort(t))
	alias := id("tcp", "fw1:"+s.port())
	nxdomain := id("tcp", "no-such-host.invalid:22")
	o, err := p.Observe(context.Background(), []core.ID{open, closed, alias, nxdomain})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   core.ID
		want bool
	}{{open, true}, {alias, true}, {closed, false}} {
		if g := o[c.id]; g.Availability != core.Present || g.Fields["reachable"] != c.want {
			t.Errorf("%s: %+v（want present reachable=%v）", c.id, g, c.want)
		}
	}
	if g := o[nxdomain]; g.Availability != core.Unknown {
		t.Errorf("名前を引けないのに %+v（want unknown）", g)
	}
}

// 時間切れは reachable: false でなく Unknown。192.0.2.1（文書用のアドレス）には
// 届かない（経路が無ければすぐ、あれば時間切れで失敗する）。
func TestTimeoutIsUnknown(t *testing.T) {
	p := newProvider(t, map[string]any{"timeout": "200ms"})
	tcp := id("tcp", "192.0.2.1:22")
	start := time.Now()
	o, _ := p.Observe(context.Background(), []core.ID{tcp})
	if g := o[tcp]; g.Availability != core.Unknown {
		t.Fatalf("%+v（want unknown）", g)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("timeout を守らない（%s）", d)
	}
	// 接続のあとバナーが来ない ssh も Unknown。
	s := newSSHServer(t)
	s.set("slow")
	ssh := id("ssh", "127.0.0.1:"+s.port())
	if o, _ := p.Observe(context.Background(), []core.ID{ssh}); o[ssh].Availability != core.Unknown || !strings.Contains(o[ssh].Note, "バナー") {
		t.Fatalf("%+v（want unknown）", o[ssh])
	}
}

func TestSSH(t *testing.T) {
	s := newSSHServer(t)
	p := newProvider(t, nil)
	ok, closed := id("ssh", "127.0.0.1:"+s.port()), id("ssh", "127.0.0.1:"+closedPort(t))
	o, _ := p.Observe(context.Background(), []core.ID{ok, closed})
	if g := o[ok]; g.Availability != core.Present || g.Fields["reachable"] != true || g.Fields["banner"] != "SSH-2.0-OpenSSH_9.6 test" {
		t.Errorf("%+v", g)
	}
	if g := o[closed]; g.Availability != core.Present || g.Fields["reachable"] != false {
		t.Errorf("%+v（want present reachable=false）", g)
	}
	s.set("broken")
	if o, _ := p.Observe(context.Background(), []core.ID{ok}); o[ok].Availability != core.Unknown {
		t.Errorf("ssh でない相手が %+v（want unknown）", o[ok])
	}
}

// 応答があれば到達している。status は Condition で比べる。リダイレクトは追わない。
func TestHTTP(t *testing.T) {
	h := newHTTPServer(t)
	p := newProvider(t, nil)
	healthz, down, old := id("http", h.srv.URL+"/healthz"), id("http", h.srv.URL+"/down"), id("http", h.srv.URL+"/old")
	closed := id("http", "http://127.0.0.1:"+closedPort(t)+"/")
	o, _ := p.Observe(context.Background(), []core.ID{healthz, down, old, closed})
	for _, c := range []struct {
		id     core.ID
		status int64
	}{{healthz, 200}, {down, 503}, {old, 302}} {
		if g := o[c.id]; g.Availability != core.Present || g.Fields["reachable"] != true || g.Fields["status"] != c.status {
			t.Errorf("%s: %+v（want status %d）", c.id, g, c.status)
		}
	}
	if g := o[closed]; g.Availability != core.Present || g.Fields["reachable"] != false {
		t.Errorf("%+v（want present reachable=false）", g)
	}
	if _, ok := o[closed].Fields["status"]; ok {
		t.Errorf("拒否なのに status がある")
	}
	// https の検証に失敗すれば Unknown（信用できない相手を到達とは言わない）。
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer ts.Close()
	tlsID := id("http", ts.URL+"/")
	if o, _ := p.Observe(context.Background(), []core.ID{tlsID}); o[tlsID].Availability != core.Unknown {
		t.Errorf("検証できない証明書で %+v（want unknown）", o[tlsID])
	}
	insecure := newProvider(t, map[string]any{"insecure_skip_verify": true})
	if o, _ := insecure.Observe(context.Background(), []core.ID{tlsID}); o[tlsID].Fields["status"] != int64(200) {
		t.Errorf("insecure_skip_verify で %+v", o[tlsID])
	}
}

func TestValidate(t *testing.T) {
	p := newProvider(t, nil)
	for _, c := range []struct {
		r    core.Resource
		want string
	}{
		{core.Resource{ID: id("tcp", "fw1")}, "<ホスト>:<ポート>"},
		{core.Resource{ID: id("tcp", "fw1:70000")}, "1〜65535"},
		{core.Resource{ID: id("ssh", "2001:db8::1")}, "<ホスト>:<ポート>"},
		{core.Resource{ID: id("http", "ftp://www.example.com/")}, "http(s) の URL"},
		{core.Resource{ID: id("http", "https://u:p@www.example.com/")}, "credential"},
		{core.Resource{ID: id("icmp", "fw1")}, "知らない type"},
		{core.Resource{ID: id("tcp", "fw1:22"), Fields: core.Fields{"reachable": true}}, "fields は書けない"},
		{core.Resource{ID: id("tcp", "fw1:22"), Ensure: core.EnsureAbsent}, "ensure: absent"},
	} {
		d := p.Validate([]core.Resource{c.r}, nil)
		if len(d) == 0 || !strings.Contains(d[0].Message, c.want) {
			t.Errorf("%s: %v（want %q）", c.r.ID, d, c.want)
		}
	}
	for _, r := range []core.Resource{{ID: id("ssh", "fw1")}, {ID: id("ssh", "[2001:db8::1]")}, {ID: id("ssh", "fw1:2222")}} {
		if d := p.Validate([]core.Resource{r}, nil); len(d) != 0 {
			t.Errorf("%s: %v", r.ID, d)
		}
	}
	if d := p.Validate(nil, []core.Range{{}}); len(d) == 0 {
		t.Error("Range を reject しない")
	}
	for _, s := range []map[string]any{
		{"timeout": "0s"},
		{"hosts": map[string]any{"fw1": "192.0.2.1:22"}},
		{"ca_file": "/x", "insecure_skip_verify": true},
		{"targets": map[string]any{}},
	} {
		if _, err := probe.Module(s); err == nil {
			t.Errorf("%v: エラーにならなかった", s)
		}
	}
}
