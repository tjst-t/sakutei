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

package expand_test

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/expand"
	"github.com/tjst-t/sakutei/v3/expand/expandtest"
	"github.com/tjst-t/sakutei/v3/intent"
	"github.com/tjst-t/sakutei/v3/internal/yaml"
)

// TestExecGolden は外のコマンドの Expand を golden で確かめる（N-P5・E-A11）。
func TestExecGolden(t *testing.T) {
	script, _ := filepath.Abs("testdata/expand-hosts.sh")
	expandtest.Golden(t, "testdata/exec", nil, map[string]string{"hosts": script})
}

type adder struct {
	keys []string
	out  expand.Output
}

func (a adder) Keys() []string { return a.keys }
func (a adder) Expand(context.Context, expand.Input) (expand.Output, error) {
	return a.out, nil
}

func docs(t *testing.T, src string) []intent.Document {
	t.Helper()
	n, err := yaml.Parse([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	return []intent.Document{{Path: "main.yaml", Root: n}}
}

// TestRunRejects は Expand の選び方の誤りを reject する（E-M3）：組み込まれていない Go の
// Expand・設定に無い外の Expand・同じ field を 2 つが読む・Expand の読まない field。
func TestRunRejects(t *testing.T) {
	gos := map[string]expand.Expander{"a": adder{keys: []string{"x"}}, "b": adder{keys: []string{"x"}}, "c": adder{keys: []string{"resources"}}}
	for name, c := range map[string]struct{ src, want string }{
		"組み込まれていない":      {"expand:\n  - kind: go:nope\n", "組み込まれていない"},
		"設定に無い exec":     {"expand:\n  - kind: exec:nope\n", "expanders に無い"},
		"同じ field":       {"expand:\n  - kind: go:a\n  - kind: go:b\n", "2 つが読む"},
		"intent の field": {"expand:\n  - kind: go:c\n", "2 つが読む"},
		"読まない field":     {"network_policy: {}\n", "知らない field"},
		"kind の形":        {"expand:\n  - kind: python:x\n", "go:<名前> か exec:<名前>"},
	} {
		out, err := expand.Run(context.Background(), docs(t, c.src), nil, time.Time{}, gos, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		found := false
		for _, d := range out.Diagnostics {
			found = found || (d.Severity == core.Reject && strings.Contains(d.Message, c.want))
		}
		if !found {
			t.Errorf("%s: %q の Reject が無い: %v", name, c.want, out.Diagnostics)
		}
	}
}

// TestRunDependsOn は Expand が前の宣言に依存を足せることと、宣言に無い ID を reject する
// ことを確かめる（E-A7）。
func TestRunDependsOn(t *testing.T) {
	www := core.ID{Type: "dns/record", Name: "www"}
	gos := map[string]expand.Expander{"dep": adder{out: expand.Output{DependsOn: map[core.ID][]core.Dependency{
		www:                                {{On: core.ID{Type: "dns/record", Name: "api"}}},
		{Type: "dns/record", Name: "none"}: {{On: www}},
	}}}}
	out, err := expand.Run(context.Background(), docs(t, "expand:\n  - kind: go:dep\nresources:\n  - {type: dns/record, id: www}\n"), nil, time.Time{}, gos, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Resources) != 1 || len(out.Resources[0].DependsOn) != 1 {
		t.Fatalf("依存を足していない: %+v", out.Resources)
	}
	if len(out.Diagnostics) != 1 || !strings.Contains(out.Diagnostics[0].Message, "宣言に無い") {
		t.Fatalf("宣言に無い ID を reject していない: %v", out.Diagnostics)
	}
}

// TestExecFailure は外のコマンドが失敗すればエラー（その cycle は読み込めない）。
func TestExecFailure(t *testing.T) {
	_, err := expand.Run(context.Background(), docs(t, "expand:\n  - kind: exec:f\n"), nil, time.Time{}, nil, map[string]string{"f": "/bin/false"})
	if err == nil {
		t.Fatal("失敗したコマンドを誤りにしない")
	}
	if _, err := expand.ParseExecOutput("x", []byte(`{"cycle": {}}`)); err == nil {
		t.Fatal("出力の知らない field を reject しない")
	}
}

// grants は intent の grants:（{id, until}）から、期限が Now より後のものだけ dns/record を
// 作る（期限つきの宣言、N-B8・N-R1）。round で時刻の丸めを選ぶ。
type grants struct{ round expand.Round }

func (grants) Keys() []string           { return []string{"grants"} }
func (g grants) NowRound() expand.Round { return g.round }
func (grants) Expand(_ context.Context, in expand.Input) (expand.Output, error) {
	var out expand.Output
	for _, s := range expand.Sections(in.Intent, "grants") {
		for _, item := range s.Value.([]any) {
			m := item.(map[string]any)
			until, err := time.Parse(time.RFC3339, fmt.Sprint(m["until"]))
			if err != nil {
				return expand.Output{}, err
			}
			if in.Now.Before(until) {
				out.Resources = append(out.Resources, core.Resource{ID: core.ID{Type: "dns/record", Name: fmt.Sprint(m["id"])},
					Fields: core.Fields{"value": in.Now.Format(time.RFC3339)}})
			}
		}
	}
	return out, nil
}

// TestNowGolden（§3.8 の Now、N-P5）：golden のテストは now.txt で時刻を固定する。Go の
// Expand も外のコマンドの Expand（intent の now:）も、丸めた時刻を受け取る。
func TestNowGolden(t *testing.T) {
	expandtest.Golden(t, "testdata/now", map[string]expand.Expander{"grants": grants{round: expand.RoundDay}}, nil)
	script, _ := filepath.Abs("testdata/expand-now.sh")
	expandtest.Golden(t, "testdata/now-exec", nil, map[string]string{"stamp": script})
}

// nowSeen は受け取った Now を覚える Expand。
type nowSeen struct {
	keys  []string
	round expand.Round
	got   *time.Time
}

func (n nowSeen) Keys() []string { return n.keys }
func (n nowSeen) Expand(_ context.Context, in expand.Input) (expand.Output, error) {
	*n.got = in.Now
	return expand.Output{}, nil
}

type nowSeenReader struct{ nowSeen }

func (n nowSeenReader) NowRound() expand.Round { return n.round }

// TestRunNow は時刻を読む Expand（NowReader）だけが、cycle の開始時刻を UTC で時か日に
// 切り捨てたものを受け取ることを確かめる。知らない丸めは reject する。
func TestRunNow(t *testing.T) {
	now := time.Date(2026, 11, 6, 8, 30, 15, 0, time.FixedZone("JST", 9*3600)) // UTC で 11/5 23:30:15
	var plain, hour, day time.Time
	gos := map[string]expand.Expander{
		"plain": nowSeen{keys: []string{"a"}, got: &plain},
		"hour":  nowSeenReader{nowSeen{keys: []string{"b"}, round: expand.RoundHour, got: &hour}},
		"day":   nowSeenReader{nowSeen{keys: []string{"c"}, round: expand.RoundDay, got: &day}},
		"bad":   nowSeenReader{nowSeen{keys: []string{"d"}, round: "minute", got: new(time.Time)}},
	}
	out, err := expand.Run(context.Background(), docs(t, "expand:\n  - kind: go:plain\n  - kind: go:hour\n  - kind: go:day\n"), nil, now, gos, nil)
	if err != nil || len(out.Diagnostics) > 0 {
		t.Fatalf("%v %v", err, out.Diagnostics)
	}
	if !plain.IsZero() || !hour.Equal(time.Date(2026, 11, 5, 23, 0, 0, 0, time.UTC)) || hour.Location() != time.UTC ||
		!day.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("Now: plain %v hour %v day %v", plain, hour, day)
	}
	out, err = expand.Run(context.Background(), docs(t, "expand:\n  - kind: go:bad\n"), nil, now, gos, nil)
	if err != nil || len(out.Diagnostics) != 1 || !strings.Contains(out.Diagnostics[0].Message, "知らない時刻の丸め") {
		t.Fatalf("知らない丸めを reject しない: %v %v", err, out.Diagnostics)
	}
	script, _ := filepath.Abs("testdata/expand-now.sh")
	for src, want := range map[string]string{
		"expand:\n  - {kind: go:hour, now: day}\n":            "exec の Expand だけ",
		"expand:\n  - {kind: exec:x, keys: [x], now: week}\n": "hour か day",
	} {
		out, _ := expand.Run(context.Background(), docs(t, src), nil, now, gos, map[string]string{"x": script})
		found := false
		for _, d := range out.Diagnostics {
			found = found || (d.Severity == core.Reject && strings.Contains(d.Message, want))
		}
		if !found {
			t.Errorf("%q: %q の Reject が無い: %v", src, want, out.Diagnostics)
		}
	}
}
