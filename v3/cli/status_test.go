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
	"context"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// statusIntent は承認待ちの変更・gate で待つ Procedure・unmanaged を持つ intent。
const statusIntent = `ranges:
  - provider: sw
policies:
  - name: platform
    select: {all: true}
    applicant: carol
    approval: {quorum: {n: 1, of: [alice, carol]}, separation: true, timeout: 24h}
resources:
  - {type: sw/device, id: gw1, fields: {note: b}}
procedures:
  - name: gw-upgrade
    target: {type: sw/device, id: gw1}
    trigger: manual
    steps:
      - name: approve
        gate: {approval: {quorum: {n: 1, of: [alice, carol]}, separation: true}}
      - name: upgrade
        invoke: {op: upgrade}
    done_when: 'observe(sw/device/{target}).os == "2.0"'
`

// daemonStatus は daemon を 1 cycle 回し、read-only HTTP API の /status を返す。
func (h *human) daemonStatus() []byte {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cycled := make(chan struct{}, 1)
	wait := func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		cycled <- struct{}{}
		<-ctx.Done()
		return false
	}
	var stdout, stderr syncBuf
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"--intent", h.intent, "--config", h.config, "--record", h.recd}, &stdout, &stderr,
			cli.WithModule("fake", fake.Module), cli.WithClock(h.clock), cli.WithDaemonWait(wait))
	}()
	select {
	case <-cycled:
	case code := <-done:
		h.t.Fatalf("daemon が終わった exit=%d %s", code, stderr.String())
	case <-time.After(10 * time.Second):
		h.t.Fatalf("cycle を回さない: %s", stderr.String())
	}
	m := regexp.MustCompile(`read-only HTTP API: (http://\S+)`).FindStringSubmatch(stderr.String())
	if m == nil {
		h.t.Fatalf("待ち受けの宛先を書かない: %s", stderr.String())
	}
	resp, err := http.Get(m[1] + "/status")
	if err != nil {
		h.t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		h.t.Fatalf("/status: %d %s", resp.StatusCode, body)
	}
	cancel()
	<-done
	return body
}

// status（§2.1・§5.3、#232）：daemon が無くても Record から状態を出し、同じ intent・
// Record について daemon の /status と同じ JSON になる。違うのは cycle が Record に
// 書いた結果（events・deliveries）だけ。何も書かない（不変条件 30）。
func TestStatusMatchesDaemon(t *testing.T) {
	h := newHuman(t, statusIntent)
	write(t, h.config, readFile(t, h.config)+"listen:\n  read: {address: \"127.0.0.1:0\"}\n")
	write(t, h.state, `{"sw/device/gw1": {"availability": "present", "fields": {"os": "1.0", "note": "a"}},
 "sw/device/gw2": {"availability": "present", "fields": {"os": "1.0", "note": "x"}}}`+"\n")
	if code, _, errOut := h.run("start", "gw-upgrade", "--record", h.recd, "--as", "carol"); code != 0 {
		t.Fatal(errOut)
	}
	// 1 cycle 目で承認の依頼と Procedure の run を作り、件数の marks を残す。
	if code, out := h.reconcile(); code != cli.ExitRemaining {
		t.Fatalf("exit=%d\n%s", code, out)
	}
	daemon := h.daemonStatus()

	before := snapshot(t, filepath.Dir(h.recd))
	code, out, errOut := h.run("status", "--intent", h.intent, "--config", h.config, "--record", h.recd, "--json")
	if code != cli.ExitOK {
		t.Fatalf("exit=%d %s\n%s", code, errOut, out)
	}
	var got, want map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := json.Unmarshal(daemon, &want); err != nil {
		t.Fatalf("%v\n%s", err, daemon)
	}
	if want["events"] == nil {
		t.Errorf("daemon の cycle が Event を積まない:\n%s", daemon)
	}
	delete(want, "events")
	delete(want, "deliveries")
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("status と /status が違う:\nstatus:\n%s\n/status:\n%s", out, daemon)
	}
	for _, s := range []string{`"action": "pending"`, `"policies": [`, `"op": "unmanaged"`, `"procedure": "gw-upgrade"`, `"waiting":`} {
		if !strings.Contains(out, s) {
			t.Errorf("%s が無い:\n%s", s, out)
		}
	}

	code, out, errOut = h.run("status", "--intent", h.intent, "--config", h.config, "--record", h.recd)
	if code != cli.ExitOK {
		t.Fatalf("exit=%d %s\n%s", code, errOut, out)
	}
	for _, s := range []string{"status: ", "承認待ち: sakutei approve", "Procedure gw-upgrade sw/device/gw1: 実行中",
		"Record: 最後の cycle 2026-11-05T13:00:00Z・エラーなし"} {
		if !strings.Contains(out, s) {
			t.Errorf("%q が無い:\n%s", s, out)
		}
	}
	if after := snapshot(t, filepath.Dir(h.recd)); !reflect.DeepEqual(before, after) {
		for p, st := range after {
			if before[p] != st {
				t.Errorf("変わった: %s", p)
			}
		}
		for p := range before {
			if _, ok := after[p]; !ok {
				t.Errorf("消えた: %s", p)
			}
		}
	}
}

// status は --record が要る。読み込み時にエラーにすれば終了コード 2。Record が無くても
// 作らない。
func TestStatusArgs(t *testing.T) {
	h := newHuman(t, statusIntent)
	if code, _, errOut := h.run("status", "--intent", h.intent, "--config", h.config); code != cli.ExitError || !strings.Contains(errOut, "--record") {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	code, out, errOut := h.run("status", "--intent", h.intent, "--config", h.config, "--record", h.recd)
	if code != cli.ExitOK || !strings.Contains(out, "Record: まだ cycle を回していない") {
		t.Fatalf("exit=%d %s\n%s", code, errOut, out)
	}
	if entries := snapshot(t, filepath.Dir(h.recd)); entries[h.recd] != (fileState{}) {
		t.Fatalf("Record を作った")
	}
	write(t, filepath.Join(h.intent, "dup.yaml"), "resources:\n  - {type: sw/device, id: gw1}\n")
	if code, _, errOut := h.run("status", "--intent", h.intent, "--config", h.config, "--record", h.recd); code != cli.ExitRejected {
		t.Fatalf("exit=%d %s", code, errOut)
	}
}
