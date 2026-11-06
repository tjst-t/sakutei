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

package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/daemon"
	"github.com/tjst-t/sakutei/v3/expand"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// grantsExpander は intent の grants:（{id, until}）から、期限（until）が Now より後の
// ものだけ dns/record を作る（期限つきの宣言、N-B8・N-R1。テスト用）。受け取った Now を
// 覚える。
type grantsExpander struct {
	mu  sync.Mutex
	got []time.Time
}

func (*grantsExpander) Keys() []string         { return []string{"grants"} }
func (*grantsExpander) NowRound() expand.Round { return expand.RoundHour }
func (g *grantsExpander) seen() []time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]time.Time(nil), g.got...)
}
func (g *grantsExpander) Expand(_ context.Context, in expand.Input) (expand.Output, error) {
	g.mu.Lock()
	g.got = append(g.got, in.Now)
	g.mu.Unlock()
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
					Fields: core.Fields{"value": "192.0.2.1"}, Origin: s.Origin()})
			}
		}
	}
	return out, nil
}

type nowEnv struct {
	intent, config, state, record string
	clock                         *fixedClock
	grants                        *grantsExpander
}

func nowSetup(t *testing.T) nowEnv {
	t.Helper()
	root := t.TempDir()
	e := nowEnv{intent: filepath.Join(root, "intent"), config: filepath.Join(root, "config.yaml"), state: filepath.Join(root, "state.json"),
		record: filepath.Join(root, "record"), clock: &fixedClock{}, grants: &grantsExpander{}}
	acceptVersions(t, e.record, "dns")
	write(t, e.config, `providers:
  dns:
    module: fake
    settings:
      state: `+e.state+`
      kinds:
        record:
          fields:
            value: string
`)
	write(t, filepath.Join(e.intent, "main.yaml"), `expand:
  - kind: go:grants
ranges:
  - provider: dns
    prune: true
grants:
  - {id: temp, until: "2026-11-06T11:00:00Z"}
  - {id: keep, until: "2026-12-01T00:00:00Z"}
`)
	write(t, e.state, "{}")
	return e
}

func (e nowEnv) run(at string, args ...string) (int, string, string) {
	e.clock.t, _ = time.Parse(time.RFC3339, at)
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), args, &stdout, &stderr, cli.WithModule("fake", fake.Module),
		cli.WithExpander("grants", e.grants), cli.WithClock(e.clock))
	return code, stdout.String(), stderr.String()
}

func (e nowEnv) revision(t *testing.T, at string) string {
	t.Helper()
	code, out, errOut := e.run(at, "plan", "--intent", e.intent, "--config", e.config, "--record", e.record, "--json")
	if code != cli.ExitOK {
		t.Fatalf("plan exit=%d %s", code, errOut)
	}
	var r struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatal(err)
	}
	return r.Revision
}

func utc(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// TestExpandNow（§3.8 の Now、N-B8・N-R1）：時刻を読む Expand は cycle の開始時刻を時に
// 丸めて受け取る。同じ時のあいだは plan と reconcile で revision が同じで、--expect-revision で
// 進められる。期限を過ぎた時の cycle では出力が変わり、前の revision は reject（終了コード 2）、
// 期限の切れた宣言は消え、その原因は外部入力（intent のファイルは変わっていない）。
func TestExpandNow(t *testing.T) {
	e := nowSetup(t)
	rev := e.revision(t, "2026-11-06T10:15:00Z")
	if again := e.revision(t, "2026-11-06T10:59:59Z"); again != rev {
		t.Fatalf("同じ時のあいだに revision が変わった: %s → %s", rev, again)
	}
	if code, out, errOut := e.run("2026-11-06T10:40:00Z", "reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record,
		"--expect-revision", rev); code != cli.ExitOK {
		t.Fatalf("同じ時の reconcile exit=%d %s\n%s", code, errOut, out)
	}
	got, seq := applied(t, e.record, 0, rev)
	if !reflect.DeepEqual(got, map[string]string{"dns/record/temp": "intent", "dns/record/keep": "intent"}) {
		t.Fatalf("最初の cycle: %v", got)
	}

	// 期限（11:00）を過ぎた。plan で見た revision のままでは進めない。
	before := readFile(t, e.state)
	code, _, errOut := e.run("2026-11-06T11:05:00Z", "reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record,
		"--expect-revision", rev)
	if code != cli.ExitRejected || !strings.Contains(errOut, "--expect-revision") || readFile(t, e.state) != before {
		t.Fatalf("期限を過ぎた cycle が前の revision で進んだ: exit=%d %s", code, errOut)
	}
	rev2 := e.revision(t, "2026-11-06T11:05:00Z")
	if rev2 == rev {
		t.Fatal("期限を過ぎても revision が変わらない")
	}
	if code, out, errOut := e.run("2026-11-06T11:30:00Z", "reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record,
		"--expect-revision", rev2); code != cli.ExitOK {
		t.Fatalf("exit=%d %s\n%s", code, errOut, out)
	}
	var prunes []string
	for _, l := range readAudit(t, e.record) {
		if l.Seq > seq && l.Kind == "resource.prune" {
			prunes = append(prunes, l.Resource+":"+l.Cause)
		}
	}
	if !reflect.DeepEqual(prunes, []string{"dns/record/temp:input"}) {
		t.Fatalf("期限の切れた宣言の prune: %v", prunes)
	}
	for _, n := range e.grants.seen() {
		if n.Minute() != 0 || n.Second() != 0 || n.Location() != time.UTC {
			t.Fatalf("時に丸めていない Now: %v", n)
		}
	}
}

// TestExpandNowDaemon（不変条件 30）：daemon は cycle を始めた時刻（daemon.Cycle.At）を丸めて
// Expand に渡す。one-shot 実行と同じ。
func TestExpandNowDaemon(t *testing.T) {
	e := nowSetup(t)
	e.clock.t = utc("2026-11-06T10:15:00Z")
	var ats []time.Time
	n := 0
	wait := func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		n++
		e.clock.t = utc("2026-11-06T11:20:00Z")
		return n < 2
	}
	onCycle := func(c daemon.Cycle) {
		if c.Result == nil {
			t.Errorf("daemon %d: %v", c.N, c.Err)
		}
		ats = append(ats, c.At)
	}
	var stdout, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"--intent", e.intent, "--config", e.config, "--record", e.record}, &stdout, &stderr,
		cli.WithModule("fake", fake.Module), cli.WithExpander("grants", e.grants), cli.WithClock(e.clock),
		cli.WithDaemonWait(wait), cli.WithDaemonCycle(onCycle)); code != cli.ExitOK {
		t.Fatalf("daemon exit=%d %s", code, stderr.String())
	}
	// 最初の読み込み（待ち受けるアドレスを知る）と、cycle ごとの読み込み。
	want := []time.Time{utc("2026-11-06T10:00:00Z"), utc("2026-11-06T10:00:00Z"), utc("2026-11-06T11:00:00Z")}
	if got := e.grants.seen(); !reflect.DeepEqual(got, want) || len(ats) != 2 || !ats[1].Equal(utc("2026-11-06T11:20:00Z")) {
		t.Fatalf("Expand の Now: %v（cycle の時刻 %v）", got, ats)
	}
	var prunes []string
	for _, l := range readAudit(t, e.record) {
		if l.Kind == "resource.prune" {
			prunes = append(prunes, l.Resource+":"+l.Cause)
		}
	}
	if !reflect.DeepEqual(prunes, []string{"dns/record/temp:input"}) {
		t.Fatalf("期限の切れた宣言の prune: %v", prunes)
	}
}
