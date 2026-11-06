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

package ledger_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/providers/ledger"
	"github.com/tjst-t/sakutei/v3/sdk/contract"
)

func asset(name string) core.ID { return core.ID{Type: "tapes/asset", Name: name} }

// newLedger は台帳のファイルを書いて provider を作る。
func newLedger(t *testing.T, body string) (string, *ledger.Provider) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "tapes.yaml")
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := ledger.Module(map[string]any{"file": file})
	if err != nil {
		t.Fatal(err)
	}
	return file, p.(*ledger.Provider)
}

func day(d time.Duration) string { return time.Now().UTC().Add(-d).Format("2006-01-02") }

func TestContract(t *testing.T) {
	contract.Run(t, func(t *testing.T) contract.Target {
		file, p := newLedger(t, "assets:\n  tape-0001: {verified_at: "+day(48*time.Hour)+", by: alice}\n  sw3:\n    verified_at: \"2026-09-15T10:00:00+09:00\"\n    note: 撤去待ち\n")
		return contract.Target{
			Provider:  p,
			Resources: []core.Resource{{ID: asset("tape-0001"), Labels: map[string]string{"site": "a"}}},
			Observed:  []core.ID{asset("tape-0001"), asset("sw3")},
			Absent:    []core.ID{asset("tape-9999")},
			Faults: map[string]func(){
				"台帳のファイルが無い": func() { os.Remove(file) },
				"壊れた出力":      func() { os.WriteFile(file, []byte("assets: [\n"), 0o644) },
				"知らないキー":     func() { os.WriteFile(file, []byte("asset:\n  tape-0001: {verified_at: 2026-10-01}\n"), 0o644) },
			},
			Refuses: []contract.Refuse{{ID: asset("tape-0001")}},
		}
	})
}

// 台帳の最後に確認した日からの経過だけを返す（E-I4）。台帳に無ければ Absent、
// 日付が読めない・未来なら Unknown。
func TestObserve(t *testing.T) {
	future := time.Now().UTC().Add(72 * time.Hour).Format(time.RFC3339)
	_, p := newLedger(t, "assets:\n"+
		"  tape-0001: {verified_at: "+day(48*time.Hour)+"}\n"+
		"  sw3: {verified_at: \"2026-09-15T10:00:00+09:00\"}\n"+
		"  no-date: {by: alice}\n"+
		"  bad-date: {verified_at: 15/09/2026}\n"+
		"  future: {verified_at: \""+future+"\"}\n"+
		"  scalar: yes\n")
	ids := []core.ID{asset("tape-0001"), asset("sw3"), asset("missing"), asset("no-date"), asset("bad-date"), asset("future"), asset("scalar")}
	o, err := p.Observe(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	tape := o[ids[0]]
	since, _ := time.ParseDuration(tape.Fields["since_verified"].(string))
	if tape.Availability != core.Present || since < 48*time.Hour || since > 72*time.Hour {
		t.Errorf("tape-0001: %+v（want 48h〜72h）", tape)
	}
	if !strings.HasSuffix(tape.Fields["verified_at"].(string), "T00:00:00Z") {
		t.Errorf("日付は UTC の 0 時: %v", tape.Fields["verified_at"])
	}
	if got := o[ids[1]].Fields["verified_at"]; got != "2026-09-15T01:00:00Z" {
		t.Errorf("sw3: %v（want UTC に直した RFC 3339）", got)
	}
	if o[ids[2]].Availability != core.Absent {
		t.Errorf("台帳に無いのに %+v（want absent）", o[ids[2]])
	}
	for _, id := range ids[3:] {
		if o[id].Availability != core.Unknown {
			t.Errorf("%s: %+v（want unknown）", id, o[id])
		}
	}
	// 空の台帳は全部 Absent（ファイルが無いのとは違う）。
	_, empty := newLedger(t, "assets:\n")
	if o, _ := empty.Observe(context.Background(), ids[:1]); o[ids[0]].Availability != core.Absent {
		t.Errorf("空の台帳で %+v", o[ids[0]])
	}
}

// List・Apply を持たず、Delete は拒否する（消さない・触らない）。
func TestNoWrites(t *testing.T) {
	_, p := newLedger(t, "assets:\n  tape-0001: {verified_at: 2026-10-01}\n")
	if !p.Schema().Kinds[ledger.Kind].ObserveOnly {
		t.Error("asset が観測だけの type でない")
	}
	if _, err := p.List(context.Background(), core.Range{}); err == nil {
		t.Error("List がエラーにならない")
	}
	if err := p.Apply(context.Background(), core.NewWriteContext(nil), asset("tape-0001"), nil, core.Observation{}); err == nil {
		t.Error("Apply がエラーにならない")
	}
	var re *core.RefuseError
	if err := p.Delete(context.Background(), core.NewWriteContext(nil), asset("tape-0001"), core.Observation{}); !errors.As(err, &re) {
		t.Errorf("Delete が拒否でない: %v", err)
	}
}

func TestValidate(t *testing.T) {
	_, p := newLedger(t, "assets:\n")
	for _, c := range []struct {
		r    core.Resource
		want string
	}{
		{core.Resource{ID: asset("tape-0001"), Fields: core.Fields{"since_verified": "1h"}}, "fields は書けない"},
		{core.Resource{ID: asset("tape-0001"), Ensure: core.EnsureAbsent}, "ensure: absent"},
		{core.Resource{ID: core.ID{Type: "tapes/tape", Name: "x"}}, "知らない type"},
	} {
		d := p.Validate([]core.Resource{c.r}, nil)
		if len(d) == 0 || !strings.Contains(d[0].Message, c.want) {
			t.Errorf("%s: %v（want %q）", c.r.ID, d, c.want)
		}
	}
	if d := p.Validate(nil, []core.Range{{}}); len(d) == 0 {
		t.Error("Range を reject しない")
	}
	for _, s := range []map[string]any{{}, {"file": "relative.yaml"}, {"file": "/x", "dir": "/y"}} {
		if _, err := ledger.Module(s); err == nil {
			t.Errorf("%v: エラーにならなかった", s)
		}
	}
}
