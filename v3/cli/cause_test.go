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
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/daemon"
	"github.com/tjst-t/sakutei/v3/record"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// causeEnv は宣言（www）と外部入力（inventory の hosts）から dns/record を作る intent。
type causeEnv struct {
	intent, config, state, record, inventory string
}

const causeIntent = `expand:
  - kind: go:hosts
inputs:
  - {name: inventory, items: hosts}
ranges:
  - provider: dns
resources:
  - type: dns/record
    id: www
    fields: {value: %s}
`

func causeSetup(t *testing.T) causeEnv {
	t.Helper()
	root := t.TempDir()
	e := causeEnv{intent: filepath.Join(root, "intent"), config: filepath.Join(root, "config.yaml"), state: filepath.Join(root, "state.json"),
		record: filepath.Join(root, "record"), inventory: filepath.Join(root, "inventory.yaml")}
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
inputs:
  inventory: {file: `+e.inventory+`}
`)
	write(t, filepath.Join(e.intent, "main.yaml"), strings.Replace(causeIntent, "%s", "192.0.2.10", 1))
	write(t, e.inventory, "hosts: [n1]\n")
	write(t, e.state, "{}")
	return e
}

func (e causeEnv) run(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), args, &stdout, &stderr, cli.WithModule("fake", fake.Module), cli.WithExpander("hosts", hostsExpander{}))
	return code, stdout.String(), stderr.String()
}

// revision は plan --json が出す intent の revision。
func (e causeEnv) revision(t *testing.T) string {
	t.Helper()
	code, out, errOut := e.run("plan", "--intent", e.intent, "--config", e.config, "--record", e.record, "--json")
	if code != cli.ExitOK {
		t.Fatalf("plan exit=%d %s", code, errOut)
	}
	var r struct {
		Revision string `json:"revision"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil || !strings.HasPrefix(r.Revision, "sha256:") {
		t.Fatalf("revision: %v\n%s", err, out)
	}
	return r.Revision
}

// causeWorld は i cycle 目の前に intent・外部入力・現実を変える。
func causeWorld(t *testing.T, e causeEnv, i int) {
	t.Helper()
	switch i {
	case 1: // コメントだけ足す（出力は変わらない）。変更なし
		write(t, filepath.Join(e.intent, "main.yaml"), "# 説明\n"+strings.Replace(causeIntent, "%s", "192.0.2.10", 1))
	case 2: // 現実を手で変えた（ずれ）
		write(t, e.state, `{"dns/record/www": {"availability": "present", "fields": {"value": "192.0.2.66"}},
 "dns/record/n1": {"availability": "present", "fields": {"value": "192.0.2.1"}}}`)
	case 3: // 外部入力が増えた
		write(t, e.inventory, "hosts: [n1, n2]\n")
	case 4: // 宣言を変えた
		write(t, filepath.Join(e.intent, "main.yaml"), strings.Replace(causeIntent, "%s", "192.0.2.11", 1))
	}
}

const causeCycles = 5

// wantCauses は causeWorld の cycle ごとの、audit の resource.apply の行（宣言 → 原因）。
var wantCauses = []map[string]string{
	{"dns/record/n1": "intent", "dns/record/www": "intent"}, // 最初の cycle は前の cycle と比べられない
	{},
	{"dns/record/www": "drift"},
	{"dns/record/n2": "input"},
	{"dns/record/www": "intent"},
}

type auditLine struct {
	Seq            uint64 `json:"seq"`
	Kind           string `json:"kind"`
	Resource       string `json:"resource"`
	Result         string `json:"result"`
	Cause          string `json:"cause"`
	IntentRevision string `json:"intent_revision"`
}

func readAudit(t *testing.T, recd string) []auditLine {
	t.Helper()
	paths, _ := filepath.Glob(filepath.Join(recd, "audit", "*.jsonl"))
	sort.Strings(paths)
	var out []auditLine
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		s := bufio.NewScanner(f)
		for s.Scan() {
			var l auditLine
			if err := json.Unmarshal(s.Bytes(), &l); err != nil {
				t.Fatal(err)
			}
			out = append(out, l)
		}
		f.Close()
	}
	return out
}

// applied は audit の seq より後の resource.apply の行（宣言 → 原因）。どの行にも
// intent の revision が付いていて、rev と同じ（rev が空なら調べない）。
func applied(t *testing.T, recd string, after uint64, rev string) (map[string]string, uint64) {
	t.Helper()
	got := map[string]string{}
	for _, l := range readAudit(t, recd) {
		if l.Seq <= after {
			continue
		}
		after = l.Seq
		if l.Kind != "resource.apply" {
			continue
		}
		if l.Result != "ok" || l.IntentRevision == "" || (rev != "" && l.IntentRevision != rev) {
			t.Errorf("audit の行: %+v（revision %s）", l, rev)
		}
		got[l.Resource] = l.Cause
	}
	return got, after
}

// TestCauseInAudit（§2.1 Phase 4・§5.1、E-J13）：宣言を変えた・外部入力が変わった・現実が
// ずれた、のそれぞれで、Apply した変更の原因を audit の cause に残し、その cycle の intent の
// revision（plan が出すもの）を intent_revision に残す。コメントだけの変更では revision も
// 原因も変わらない。plan も同じ原因を出す。
func TestCauseInAudit(t *testing.T) {
	e := causeSetup(t)
	var seq uint64
	var prevRev string
	for i := 0; i < causeCycles; i++ {
		causeWorld(t, e, i)
		rev := e.revision(t)
		if i == 1 && rev != prevRev {
			t.Fatalf("コメントだけで revision が変わった: %s → %s", prevRev, rev)
		}
		prevRev = rev
		if i == 4 {
			_, out, _ := e.run("plan", "--intent", e.intent, "--config", e.config, "--record", e.record)
			if !strings.Contains(out, "~ dns/record/www  [main.yaml:8]\n    原因: 宣言\n") || !strings.Contains(out, "intent の revision: "+rev+"\n") {
				t.Fatalf("plan の出力:\n%s", out)
			}
		}
		code, out, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--expect-revision", rev)
		if code != cli.ExitOK {
			t.Fatalf("%d cycle 目: exit=%d %s\n%s", i, code, errOut, out)
		}
		var got map[string]string
		got, seq = applied(t, e.record, seq, rev)
		if !reflect.DeepEqual(got, wantCauses[i]) {
			t.Errorf("%d cycle 目の原因: %v、want %v", i, got, wantCauses[i])
		}
	}
	m, err := record.ReadMarks(e.record)
	if err != nil || m.Hashes == nil || m.Hashes.Output != prevRev || m.Causes != nil {
		t.Fatalf("marks: %+v %v", m, err)
	}
}

// TestCauseOnceEqualsDaemon（不変条件 30）：同じ筋書きを daemon で回しても、audit の原因と
// revision・marks のハッシュが one-shot 実行と同じ。
func TestCauseOnceEqualsDaemon(t *testing.T) {
	a := causeSetup(t)
	for i := 0; i < causeCycles; i++ {
		causeWorld(t, a, i)
		if code, out, errOut := a.run("reconcile", "--intent", a.intent, "--config", a.config, "--record", a.record); code != cli.ExitOK {
			t.Fatalf("%d cycle 目: exit=%d %s\n%s", i, code, errOut, out)
		}
	}

	b := causeSetup(t)
	n := 0
	wait := func(ctx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		n++
		if n >= causeCycles {
			return false
		}
		causeWorld(t, b, n)
		return true
	}
	onCycle := func(c daemon.Cycle) {
		if c.Result == nil {
			t.Errorf("daemon %d: %v", c.N, c.Err)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"--intent", b.intent, "--config", b.config, "--record", b.record}, &stdout, &stderr,
		cli.WithModule("fake", fake.Module), cli.WithExpander("hosts", hostsExpander{}), cli.WithDaemonWait(wait), cli.WithDaemonCycle(onCycle)); code != cli.ExitOK {
		t.Fatalf("daemon exit=%d %s", code, stderr.String())
	}

	strip := func(ls []auditLine) []auditLine {
		var out []auditLine
		for _, l := range ls {
			if l.Kind == "resource.apply" {
				out = append(out, l)
			}
		}
		return out
	}
	la, lb := strip(readAudit(t, a.record)), strip(readAudit(t, b.record))
	if len(la) != 5 || !reflect.DeepEqual(la, lb) {
		t.Fatalf("audit が違う:\none-shot 実行: %+v\ndaemon: %+v", la, lb)
	}
	ma, _ := record.ReadMarks(a.record)
	mb, _ := record.ReadMarks(b.record)
	if ma.Hashes == nil || !reflect.DeepEqual(ma.Hashes, mb.Hashes) || !reflect.DeepEqual(ma.Causes, mb.Causes) {
		t.Fatalf("marks が違う: %+v / %+v", ma, mb)
	}
}

// TestCausePersists：Apply しなかった変更は、次の cycle も同じ原因のまま（宣言が同じ
// あいだ）。外部入力で出た変更を freeze で止めたあと、ほかに何も変わらない cycle でも
// 外部入力のまま audit に残す。
func TestCausePersists(t *testing.T) {
	e := causeSetup(t)
	if code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record); code != cli.ExitOK {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	seq := uint64(0)
	_, seq = applied(t, e.record, seq, "")
	if code, _, errOut := e.run("freeze", "--record", e.record, "--name", "hold", "--reason", "作業中", "--until", "1h", "--select", "type=dns/record"); code != cli.ExitOK {
		t.Fatalf("freeze exit=%d %s", code, errOut)
	}
	write(t, e.inventory, "hosts: [n1, n2]\n")
	if code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record); code != cli.ExitRemaining {
		t.Fatalf("freeze 中 exit=%d %s", code, errOut)
	}
	if m, _ := record.ReadMarks(e.record); m.Causes["dns/record/n2"].Cause != "input" {
		t.Fatalf("marks の原因: %+v", m.Causes)
	}
	if code, _, errOut := e.run("unfreeze", "hold", "--record", e.record, "--reason", "済んだ"); code != cli.ExitOK {
		t.Fatalf("unfreeze exit=%d %s", code, errOut)
	}
	if code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record); code != cli.ExitOK {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	if got, _ := applied(t, e.record, seq, ""); !reflect.DeepEqual(got, map[string]string{"dns/record/n2": "input"}) {
		t.Fatalf("原因: %v", got)
	}
}

// TestExpectRevision（E-J9・E-L5・N-J9）：--expect-revision が今の intent の revision と違えば、
// その cycle は何もしない（reject、終了コード 2）。plan・reconcile・daemon で同じ。
func TestExpectRevision(t *testing.T) {
	e := causeSetup(t)
	rev := e.revision(t)
	write(t, e.inventory, "hosts: [n1, n2]\n") // plan を見たあとで外部入力が変わった
	before := readFile(t, e.state)
	code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--expect-revision", rev)
	if code != cli.ExitRejected || !strings.Contains(errOut, "--expect-revision") {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	if readFile(t, e.state) != before || len(readAudit(t, e.record)) != 0 {
		t.Fatal("revision が違う cycle が Apply した")
	}
	if h, _ := record.ReadHealth(e.record); !strings.Contains(h.LastError, "--expect-revision") {
		t.Fatalf("health: %+v", h)
	}
	if code, _, _ := e.run("plan", "--intent", e.intent, "--config", e.config, "--expect-revision", rev); code != cli.ExitRejected {
		t.Fatalf("plan exit=%d", code)
	}
	if code, _, _ := e.run("--intent", e.intent, "--config", e.config, "--record", e.record, "--expect-revision", rev); code != cli.ExitRejected {
		t.Fatalf("daemon exit=%d", code)
	}
	if code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--expect-revision", e.revision(t)); code != cli.ExitOK {
		t.Fatalf("今の revision で exit=%d %s", code, errOut)
	}
}

// TestStatusCause（#232）：status も plan と同じ revision と変更ごとの原因を出し、
// --expect-revision が違えば reject する（終了コード 2）。
func TestStatusCause(t *testing.T) {
	e := causeSetup(t)
	if code, _, errOut := e.run("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record); code != cli.ExitOK {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	causeWorld(t, e, 2) // 現実を手で変えた
	rev := e.revision(t)
	code, out, errOut := e.run("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--json", "--expect-revision", rev)
	if code != cli.ExitOK {
		t.Fatalf("exit=%d %s", code, errOut)
	}
	var r struct {
		Revision string `json:"revision"`
		Changes  []struct {
			Resource string `json:"resource"`
			Cause    string `json:"cause"`
		} `json:"changes"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	causes := map[string]string{}
	for _, c := range r.Changes {
		if c.Cause != "" {
			causes[c.Resource] = c.Cause
		}
	}
	if r.Revision != rev || !reflect.DeepEqual(causes, map[string]string{"dns/record/www": "drift"}) {
		t.Fatalf("status: %s", out)
	}
	write(t, e.inventory, "hosts: [n1, n2]\n")
	if code, _, _ := e.run("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--expect-revision", rev); code != cli.ExitRejected {
		t.Fatalf("違う revision で exit=%d", code)
	}
}
