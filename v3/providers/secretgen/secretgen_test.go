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

package secretgen_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/providers/secretbackend"
	"github.com/tjst-t/sakutei/v3/providers/secretgen"
	"github.com/tjst-t/sakutei/v3/sdk/contract"
	"github.com/tjst-t/sakutei/v3/secret"
)

const token = "gen-token-8c1f2a"

func pw(name string) core.ID { return core.ID{Type: "gen/password", Name: name} }
func kp(name string) core.ID { return core.ID{Type: "gen/keypair", Name: name} }

func newFile(t *testing.T) (string, *secretgen.Provider) {
	t.Helper()
	dir := t.TempDir()
	p, err := secretgen.Module(map[string]any{"store": map[string]any{"module": "file", "settings": map[string]any{"dir": dir}}})
	if err != nil {
		t.Fatal(err)
	}
	return dir, p.(*secretgen.Provider)
}

// fakeKV は KV v2（mount secret）の偽物。check-and-set を守る。
type fakeKV struct {
	mu       sync.Mutex
	secrets  map[string][]map[string]string // パス → バージョン-1 → data
	fault    string
	writes   int
	srv      *httptest.Server
	lastBody []string // 書き込みの本文（値が入る。テストの確認用）
}

func (f *fakeKV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.fault {
	case "down":
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, err := hj.Hijack(); err == nil {
				c.Close()
				return
			}
		}
	case "5xx":
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"errors":["Vault is sealed"]}`))
		return
	case "forbidden":
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	if r.Header.Get("X-Vault-Token") != token {
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	notFound := func() { w.WriteHeader(http.StatusNotFound); w.Write([]byte(`{"errors":[]}`)) }
	switch {
	case strings.HasPrefix(r.URL.Path, "/v1/secret/metadata/"):
		vs := f.secrets[strings.TrimPrefix(r.URL.Path, "/v1/secret/metadata/")]
		if len(vs) == 0 {
			notFound()
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"current_version": len(vs), "versions": map[string]any{}}})
	case strings.HasPrefix(r.URL.Path, "/v1/secret/data/") && r.Method == http.MethodGet:
		vs := f.secrets[strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")]
		v := len(vs)
		if q := r.URL.Query().Get("version"); q != "" {
			v, _ = strconv.Atoi(q)
		}
		if v < 1 || v > len(vs) {
			notFound()
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": vs[v-1]}})
	case strings.HasPrefix(r.URL.Path, "/v1/secret/data/") && r.Method == http.MethodPost:
		path := strings.TrimPrefix(r.URL.Path, "/v1/secret/data/")
		var body struct {
			Options struct {
				CAS *int `json:"cas"`
			} `json:"options"`
			Data map[string]string `json:"data"`
		}
		raw, _ := io.ReadAll(r.Body)
		json.Unmarshal(raw, &body)
		f.lastBody = append(f.lastBody, string(raw))
		if body.Options.CAS == nil || *body.Options.CAS != len(f.secrets[path]) {
			w.WriteHeader(http.StatusBadRequest)
			w.Write([]byte(`{"errors":["check-and-set parameter did not match the current version"]}`))
			return
		}
		f.writes++
		f.secrets[path] = append(f.secrets[path], body.Data)
		json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"version": len(f.secrets[path])}})
	default:
		notFound()
	}
}

func (f *fakeKV) set(fault string) { f.mu.Lock(); f.fault = fault; f.mu.Unlock() }

func newVault(t *testing.T) (*fakeKV, *secretgen.Provider, *secretbackend.Vault) {
	t.Helper()
	f := &fakeKV{secrets: map[string][]map[string]string{"app/existing": {{"value": "kept"}}}}
	f.srv = httptest.NewServer(f)
	t.Cleanup(f.srv.Close)
	tok := filepath.Join(t.TempDir(), "token")
	os.WriteFile(tok, []byte(token+"\n"), 0o600)
	settings := map[string]any{"address": f.srv.URL, "token_file": tok, "timeout": "500ms"}
	p, err := secretgen.Module(map[string]any{"store": map[string]any{"module": "vault-kv2", "settings": settings}})
	if err != nil {
		t.Fatal(err)
	}
	be, err := secretbackend.NewVault(settings)
	if err != nil {
		t.Fatal(err)
	}
	return f, p.(*secretgen.Provider), be
}

func TestContractFile(t *testing.T) {
	contract.Run(t, func(t *testing.T) contract.Target {
		dir, p := newFile(t)
		os.MkdirAll(filepath.Join(dir, "app"), 0o700)
		os.WriteFile(filepath.Join(dir, "app", "existing"), []byte("kept\n"), 0o600)
		return contract.Target{
			Provider: p,
			Absent:   []core.ID{pw("db/app-password"), kp("ssh/deploy")},
			Create: []core.Resource{
				{ID: pw("db/app-password"), Fields: core.Fields{"length": int64(40), "charset": "printable"}},
				{ID: kp("ssh/deploy")},
			},
			Resources: []core.Resource{{ID: pw("app/existing")}},
			Observed:  []core.ID{pw("app/existing")},
			Faults: map[string]func(){
				"置き場の dir が無い": func() { os.Rename(dir, dir+".gone") },
			},
			Refuses: []contract.Refuse{{ID: pw("app/existing")}},
			Invokes: []contract.Invoke{{ID: pw("app/existing"), Op: "rotate"}},
			Secrets: []string{"kept"},
		}
	})
}

func TestContractVault(t *testing.T) {
	contract.Run(t, func(t *testing.T) contract.Target {
		f, p, _ := newVault(t)
		return contract.Target{
			Provider: p,
			Absent:   []core.ID{pw("db/app#password"), kp("ssh/deploy")},
			Create: []core.Resource{
				{ID: pw("db/app#password"), Fields: core.Fields{"length": int64(24)}},
				{ID: kp("ssh/deploy"), Fields: core.Fields{"algorithm": "rsa", "bits": int64(2048)}},
			},
			Resources: []core.Resource{{ID: pw("app/existing")}},
			Observed:  []core.ID{pw("app/existing")},
			Faults: map[string]func(){
				"接続を切る": func() { f.set("down") },
				"5xx":   func() { f.set("5xx") },
				"認証の失敗": func() { f.set("forbidden") },
			},
			Writes:  func() int { f.mu.Lock(); defer f.mu.Unlock(); return f.writes },
			Invokes: []contract.Invoke{{ID: pw("app/existing"), Op: "rotate", NotSent: func() { f.set("down") }}},
			Secrets: []string{token, "kept"},
		}
	})
}

// apply は観測してから Apply する（コアの cycle と同じ順）。
func apply(t *testing.T, p *secretgen.Provider, r core.Resource) core.Observation {
	t.Helper()
	if d := p.Validate([]core.Resource{r}, nil); len(d) > 0 {
		t.Fatalf("%v", d)
	}
	cur, _ := p.Observe(context.Background(), []core.ID{r.ID})
	if err := p.Apply(context.Background(), core.NewWriteContext(nil), r.ID, r.Fields, cur[r.ID]); err != nil {
		t.Fatalf("%s: %v", r.ID, err)
	}
	o, _ := p.Observe(context.Background(), []core.ID{r.ID})
	if o[r.ID].Availability != core.Present {
		t.Fatalf("%s: Apply のあと %+v", r.ID, o[r.ID])
	}
	return o[r.ID]
}

// Apply が作った値を、使う側はコアの secret backend file で読む。世代も同じ（§3.8）。
func TestPasswordFile(t *testing.T) {
	dir, p := newFile(t)
	be := &secret.File{Dir: dir}
	for _, c := range []struct {
		fields core.Fields
		length int
		chars  string
	}{
		{nil, 32, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"},
		{core.Fields{"length": int64(64), "charset": "hex"}, 64, "0123456789abcdef"},
		{core.Fields{"length": int64(8), "charset": "printable"}, 8, ""},
	} {
		id := pw("db/" + strconv.Itoa(c.length))
		o := apply(t, p, core.Resource{ID: id, Fields: c.fields})
		v, err := be.Resolve(context.Background(), id.Name, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(v) != c.length || strings.Trim(v, c.chars) != "" && c.chars != "" {
			t.Errorf("%s: %d 文字・charset が違う", id, len(v))
		}
		for _, ch := range v {
			if ch < '!' || ch > '~' {
				t.Errorf("%s: 印字できない文字", id)
			}
		}
		if gen, _ := be.Generation(context.Background(), id.Name); o.Fields["generation"] != gen {
			t.Errorf("観測の世代 %v が secret backend の世代 %s と違う", o.Fields["generation"], gen)
		}
		if st, _ := os.Stat(filepath.Join(dir, id.Name)); st.Mode().Perm() != 0o600 {
			t.Errorf("%s: mode %v", id, st.Mode())
		}
		if strings.Contains(o.Note, v) || strings.Contains(o.Fields["generation"].(string), v) {
			t.Error("観測に値が出た")
		}
	}
}

// あるものは上書きしない（観測が古くても）。生成の決まりを変えても作り直さない。
func TestNeverOverwrite(t *testing.T) {
	dir, p := newFile(t)
	os.WriteFile(filepath.Join(dir, "kept"), []byte("kept-value\n"), 0o600)
	id := pw("kept")
	stale := core.Observation{Availability: core.Absent}
	if err := p.Apply(context.Background(), core.NewWriteContext(nil), id, nil, stale); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "kept")); string(b) != "kept-value\n" {
		t.Fatalf("上書きした")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("一時ファイルが残った: %v", entries)
	}
}

func TestVault(t *testing.T) {
	f, p, be := newVault(t)
	o := apply(t, p, core.Resource{ID: pw("db/app#password"), Fields: core.Fields{"length": int64(20)}})
	if o.Fields["generation"] != "1" {
		t.Errorf("世代 %v（want 1）", o.Fields["generation"])
	}
	v, err := be.Resolve(context.Background(), "db/app#password", "1")
	if err != nil || len(v) != 20 {
		t.Fatalf("%d 文字 %v", len(v), err)
	}
	// 観測が古くても cas: 0 なので、ほかの者が書いたパスを上書きしない。
	stale := core.Observation{Availability: core.Absent}
	if err := p.Apply(context.Background(), core.NewWriteContext(nil), pw("app/existing"), nil, stale); err != nil {
		t.Fatal(err)
	}
	if got, _ := be.Resolve(context.Background(), "app/existing", ""); got != "kept" {
		t.Fatalf("上書きした")
	}
	// keypair は key private_key・public_key に書く。
	apply(t, p, core.Resource{ID: kp("ssh/deploy")})
	priv, err := be.Resolve(context.Background(), "ssh/deploy#private_key", "")
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := be.Resolve(context.Background(), "ssh/deploy#public_key", "")
	checkKeypair(t, priv, pub, "ssh-ed25519")
	// 届かなければ Unknown（Absent と読んで作り直さない）。
	f.set("5xx")
	if o, _ := p.Observe(context.Background(), []core.ID{pw("db/app#password")}); o[pw("db/app#password")].Availability != core.Unknown {
		t.Errorf("%+v", o)
	}
	f.set("")
	for _, b := range f.lastBody {
		if !strings.Contains(b, `"cas":0`) {
			t.Errorf("作るときの cas が 0 でない: %d バイト", len(b))
		}
	}
}

func checkKeypair(t *testing.T, priv, pub, typ string) {
	t.Helper()
	blk, _ := pem.Decode([]byte(priv))
	if blk == nil || blk.Type != "PRIVATE KEY" {
		t.Fatalf("秘密鍵が PKCS #8 の PEM でない")
	}
	k, err := x509.ParsePKCS8PrivateKey(blk.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(pub)
	if len(fields) != 2 || fields[0] != typ {
		t.Fatalf("公開鍵 %q", pub)
	}
	wire, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		t.Fatal(err)
	}
	switch k := k.(type) {
	case ed25519.PrivateKey:
		if !bytes.HasSuffix(wire, k.Public().(ed25519.PublicKey)) {
			t.Error("公開鍵が秘密鍵と合わない")
		}
	case *rsa.PrivateKey:
		if !bytes.HasSuffix(wire, k.N.Bytes()) {
			t.Error("公開鍵が秘密鍵と合わない")
		}
	default:
		t.Fatalf("鍵の型 %T", k)
	}
}

func TestKeypairFile(t *testing.T) {
	dir, p := newFile(t)
	be := &secret.File{Dir: dir}
	for _, c := range []struct {
		fields core.Fields
		typ    string
	}{{nil, "ssh-ed25519"}, {core.Fields{"algorithm": "rsa", "bits": int64(2048)}, "ssh-rsa"}} {
		id := kp("ssh/" + c.typ)
		apply(t, p, core.Resource{ID: id, Fields: c.fields})
		priv, err := be.Resolve(context.Background(), id.Name, "")
		if err != nil {
			t.Fatal(err)
		}
		pub, _ := be.Resolve(context.Background(), id.Name+".pub", "")
		checkKeypair(t, priv, pub, c.typ)
		if st, _ := os.Stat(filepath.Join(dir, id.Name+".pub")); st.Mode().Perm() != 0o644 {
			t.Errorf("公開鍵の mode %v", st.Mode())
		}
	}
	// 公開鍵が無い keypair は Unknown（作り直さない）。
	os.Remove(filepath.Join(dir, "ssh/ssh-ed25519.pub"))
	if o, _ := p.Observe(context.Background(), []core.ID{kp("ssh/ssh-ed25519")}); o[kp("ssh/ssh-ed25519")].Availability != core.Unknown {
		t.Errorf("%+v", o)
	}
}

// rotate は宣言の決まりで作り直す（破壊的）。世代が変わるので使う側は Apply し直す（N-C10）。
func TestRotate(t *testing.T) {
	dir, p := newFile(t)
	be := &secret.File{Dir: dir}
	r := core.Resource{ID: pw("luks/data0"), Fields: core.Fields{"length": int64(48), "charset": "hex"}}
	o := apply(t, p, r)
	before, _ := be.Resolve(context.Background(), r.ID.Name, "")
	if !p.Ops("password")["rotate"].Destructive {
		t.Error("rotate が破壊的でない")
	}
	if err := p.Invoke(context.Background(), core.NewWriteContext(nil), r.ID, "rotate", nil); err != nil {
		t.Fatal(err)
	}
	after, _ := be.Resolve(context.Background(), r.ID.Name, "")
	if after == before || len(after) != 48 || strings.Trim(after, "0123456789abcdef") != "" {
		t.Errorf("作り直していないか決まりが違う（%d 文字）", len(after))
	}
	if o2, _ := p.Observe(context.Background(), []core.ID{r.ID}); o2[r.ID].Fields["generation"] == o.Fields["generation"] {
		t.Error("rotate で世代が変わらない")
	}
	for _, c := range []struct {
		id   core.ID
		args core.Fields
	}{
		{pw("not-declared"), nil},
		{r.ID, core.Fields{"length": int64(8)}},
	} {
		if err := p.Invoke(context.Background(), core.NewWriteContext(nil), c.id, "rotate", c.args); !errors.Is(err, core.ErrNotSent) {
			t.Errorf("%s %v: %v（want ErrNotSent）", c.id, c.args, err)
		}
	}
	// 宣言はあるが置き場に無いものは rotate しない（作るのは Apply）。
	p.Validate([]core.Resource{{ID: pw("missing")}}, nil)
	if err := p.Invoke(context.Background(), core.NewWriteContext(nil), pw("missing"), "rotate", nil); !errors.Is(err, core.ErrNotSent) {
		t.Errorf("%v（want ErrNotSent）", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "missing")); err == nil {
		t.Error("rotate が作った")
	}
}

func TestValidate(t *testing.T) {
	_, p := newFile(t)
	_, vp, _ := newVault(t)
	for _, c := range []struct {
		p    *secretgen.Provider
		r    core.Resource
		want string
	}{
		{p, core.Resource{ID: pw("a"), Fields: core.Fields{"length": int64(4)}}, "8〜4096"},
		{p, core.Resource{ID: pw("a"), Fields: core.Fields{"charset": "emoji"}}, "charset"},
		{p, core.Resource{ID: pw("a"), Fields: core.Fields{"bits": int64(2048)}}, "type password に書けない"},
		{p, core.Resource{ID: pw("a"), Fields: core.Fields{"generation": "1"}}, "観測だけ"},
		{p, core.Resource{ID: kp("a"), Fields: core.Fields{"bits": int64(2048)}}, "rsa のときだけ"},
		{p, core.Resource{ID: kp("a"), Fields: core.Fields{"algorithm": "rsa", "bits": int64(1024)}}, "2048"},
		{p, core.Resource{ID: kp("a"), Fields: core.Fields{"algorithm": "dsa"}}, "ed25519 か rsa"},
		{p, core.Resource{ID: kp("a.pub")}, ".pub"},
		{p, core.Resource{ID: pw("../etc/x")}, "相対パス"},
		{p, core.Resource{ID: pw("/etc/x")}, "相対パス"},
		{p, core.Resource{ID: pw("a"), Ensure: core.EnsureAbsent}, "消さない"},
		{p, core.Resource{ID: core.ID{Type: "gen/token", Name: "a"}}, "知らない type"},
		{vp, core.Resource{ID: kp("ssh/deploy#private_key")}, "#<key>"},
		{vp, core.Resource{ID: pw("a/../b")}, ".."},
	} {
		d := c.p.Validate([]core.Resource{c.r}, nil)
		if len(d) == 0 || !strings.Contains(d[0].Message, c.want) {
			t.Errorf("%s: %v（want %q）", c.r.ID, d, c.want)
		}
	}
	if d := p.Validate(nil, []core.Range{{}}); len(d) == 0 {
		t.Error("Range を reject しない")
	}
	for _, s := range []map[string]any{
		{},
		{"store": map[string]any{"module": "command", "settings": map[string]any{}}},
		{"store": map[string]any{"module": "file"}},
		{"store": map[string]any{"module": "file", "settings": map[string]any{"dir": "relative"}}},
		{"store": map[string]any{"module": "vault-kv2", "settings": map[string]any{"address": "https://vault.example.com"}}},
		{"store": map[string]any{"module": "file", "settings": map[string]any{"dir": "/x"}}, "length": 32},
	} {
		if _, err := secretgen.Module(s); err == nil {
			t.Errorf("%v: エラーにならなかった", s)
		}
	}
}
