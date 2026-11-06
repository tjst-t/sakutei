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

package cycle_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/cycle"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// modes は one-shot 実行と daemon で同じ筋書きを回す（§2.2、不変条件 30）。critical の
// step を使わない筋書きは、どちらでも同じ結果になる。
func modes(t *testing.T, f func(t *testing.T, daemon bool) []string) {
	t.Helper()
	var got [2][]string
	for i, daemon := range []bool{false, true} {
		name := "one-shot"
		if daemon {
			name = "daemon"
		}
		t.Run(name, func(t *testing.T) { got[i] = f(t, daemon) })
	}
	if !reflect.DeepEqual(got[0], got[1]) {
		t.Fatalf("one-shot 実行と daemon で結果が違う:\n%v\n%v", got[0], got[1])
	}
}

func eventsOf(r plan.Result, kind string) []core.Event {
	var out []core.Event
	for _, e := range r.Events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// backupProc は消す前に backup を送る before_delete の Procedure。
func backupProc() core.Procedure {
	return core.Procedure{Name: "final-backup", Target: core.ProcTarget{Type: "p/rec", Labels: map[string]string{"role": "db"}},
		Trigger: core.Trigger{Kind: core.TriggerBeforeDelete}, Concurrency: 2,
		Steps: []core.Step{{Name: "backup", Kind: core.StepInvoke, Op: "backup"}}}
}

// E-C3・N-C3：before_delete の Procedure が走り終わるまで消さない。宣言から消す
// （ensure: absent）ものも、Range の中の宣言に無いもの（prune）も同じ。走り終わった
// 印は Record に置き、消えたら片づける。
func TestBeforeDeleteRunsFirst(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		db, stray := rid("rec", "db1"), rid("rec", "db-old")
		h.in.Ranges = []core.Range{{Provider: "p", Prune: true, MaxDrop: core.DefaultMaxDrop, Labels: map[string]string{"role": "db"}}}
		gone := absent("db1")
		gone.Labels = map[string]string{"role": "db"}
		h.in.Resources = []core.Resource{gone}
		h.in.Procedures = []core.Procedure{backupProc()}
		h.p.Set(db, present(core.Fields{"value": "x"}))
		h.p.Set(stray, present(core.Fields{"value": "y"}))
		h.p.SetOp("rec", "backup", core.OpSpec{}, nil)
		var trace []string

		// 1 cycle 目：消す前に backup を送る。この cycle には消さない。prune は最初の cycle
		// なので（件数を覚えるまで）消さず、Procedure も起こさない。
		r := h.run()
		if c := find(r, db); c.Action != plan.ActWait || !strings.Contains(c.Blocked, "final-backup") || len(c.BeforeDelete) != 1 {
			t.Fatalf("before_delete の前に消す: %+v", c)
		}
		if c := find(r, stray); c.Action != plan.ActHold || len(c.BeforeDelete) != 0 {
			t.Fatalf("%+v", c)
		}
		if len(h.deletes()) != 0 || len(h.p.Invocations()) != 1 {
			t.Fatalf("deletes=%v invocations=%v", h.deletes(), h.p.Invocations())
		}
		if s := runOf(r, "final-backup"); s.State != "cleared" {
			t.Fatalf("走り終わったら消すのを待つ: %+v", s)
		}
		runs, _ := record.ReadRuns(h.rec.Dir())
		if len(runs) != 1 || runs[0].State != record.RunCleared {
			t.Fatalf("走り終わった印: %+v", runs)
		}
		trace = append(trace, "1:"+strings.Join(opsOf(h), ","))

		// 2 cycle 目：db1 を消し、印を片づける。prune の候補は backup を送ってから。
		r = h.run()
		if c := find(r, db); c.Outcome != plan.OutcomeOK {
			t.Fatalf("走り終わったのに消さない: %+v", c)
		}
		if c := find(r, stray); c.Action != plan.ActWait || len(c.BeforeDelete) != 1 {
			t.Fatalf("prune の前に backup を送らない: %+v", c)
		}
		if n := len(h.p.Invocations()); n != 2 {
			t.Fatalf("backup の数: %d", n)
		}
		trace = append(trace, "2:"+strings.Join(opsOf(h), ","))

		// 3 cycle 目：prune の候補を消す。backup を二度送らない。
		r = h.run()
		if c := find(r, stray); c.Outcome != plan.OutcomeOK || len(h.deletes()) != 2 || len(h.p.Invocations()) != 2 {
			t.Fatalf("%+v deletes=%v", c, h.deletes())
		}
		if runs, _ := record.ReadRuns(h.rec.Dir()); len(runs) != 0 {
			t.Fatalf("消したあとに進みが残る: %+v", runs)
		}
		trace = append(trace, "3:"+strings.Join(opsOf(h), ","))
		kinds := auditKinds(t, h)
		if !hasKind(kinds, "procedure.cleared") || !hasKind(kinds, "procedure.done") {
			t.Fatalf("監査: %v", kinds)
		}
		if _, err := record.Verify(h.rec.Dir()); err != nil {
			t.Fatal(err)
		}
		return trace
	})
}

// opsOf は偽の provider に届いた書き込みと操作を順に並べる。
func opsOf(h *harness) []string {
	var out []string
	for _, i := range h.p.Invocations() {
		out = append(out, i.Op+" "+i.ID.String())
	}
	for _, w := range h.p.Writes() {
		out = append(out, w.Op+" "+w.ID.String())
	}
	return out
}

// before_delete の Procedure は、承認がそろうまで起こさない（消すことがほかの理由で止まる
// cycle には起こさない）。失敗すれば halt し、対象を消さない（不変条件 18）。
func TestBeforeDeleteRespectsApprovalAndFailure(t *testing.T) {
	h := newHarness(t)
	h.in.Ranges = nil
	db := rid("rec", "db1")
	gone := absent("db1")
	gone.Labels = map[string]string{"role": "db"}
	h.in.Resources = []core.Resource{gone}
	h.in.Procedures = []core.Procedure{backupProc()}
	h.in.Policies = []core.Policy{{Name: "db", Select: core.Selector{Labels: map[string]string{"role": "db"}}, Approval: &core.Approval{N: 1, Of: []string{"alice"}}}}
	h.p.Set(db, present(core.Fields{"value": "x"}))
	h.p.SetOp("rec", "backup", core.OpSpec{}, nil)
	h.p.OnInvoke(func(core.ID, string, core.Fields) error { return errors.New("容量が足りない") })

	r := h.run()
	c := find(r, db)
	if c.Action != plan.ActPending || len(h.p.Invocations()) != 0 {
		t.Fatalf("承認の前に backup を送った: %+v", c)
	}
	if err := record.WriteDecision(h.rec.Dir(), c.Request, record.Decision{By: "alice", Decision: record.Approve, At: h.clock.t}); err != nil {
		t.Fatal(err)
	}
	r = h.run()
	if s := runOf(r, "final-backup"); s.State != "halted" || len(h.p.Invocations()) != 1 || len(h.deletes()) != 0 {
		t.Fatalf("失敗した backup: %+v deletes=%v", s, h.deletes())
	}
	for i := 0; i < 2; i++ {
		r = h.run()
		if c := find(r, db); c.Action != plan.ActKeep || len(h.deletes()) != 0 || len(h.p.Invocations()) != 1 {
			t.Fatalf("halt した before_delete の対象を消した: %+v", c)
		}
	}
	if a, ok, _ := record.ReadApproval(h.rec.Dir(), c.Request); !ok || a.Request.State == record.RequestUsed {
		t.Fatalf("消していないのに承認を使った: %+v", a.Request)
	}
}

// E-A9・N-A12：trigger: {policy: …} は allow が開いたときだけ、対象ごとに枠を 1 使って
// 起こす。使い切れば起こさない。済んだかは done_when で決め、Record を失っても二度
// 起こさない。allow が開いている間は、その Procedure の書く step を通常の budget に数えない。
func TestPolicyTriggerUsesLane(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		h.in.Ranges = nil
		rack := map[string]string{"rack": "3"}
		for _, n := range []string{"n1", "n2", "n3"} {
			h.in.Resources = append(h.in.Resources, core.Resource{ID: rid("rec", n), Labels: rack, Fields: core.Fields{}})
			h.p.Set(rid("rec", n), present(core.Fields{"value": "old"}))
		}
		h.p.SetOp("rec", "install", core.OpSpec{Destructive: true}, core.Fields{"value": "installed"})
		h.in.Procedures = []core.Procedure{{Name: "os-install", Target: core.ProcTarget{Type: "p/rec", Labels: rack},
			Trigger: core.Trigger{Kind: core.TriggerPolicy, Policy: "reimage"}, Concurrency: 3,
			DoneWhen: `observe(p/rec/{target}).value == "installed"`,
			Steps:    []core.Step{{Name: "install", Kind: core.StepInvoke, Op: "install"}}}}
		lane := core.Policy{Name: "reimage", Select: core.Selector{Labels: rack}, Allow: &core.Allow{Kind: core.AllowReimage, MaxCount: 2},
			Windows: []core.Window{window(t, "2026-11-05 23:00 .. 2026-11-06 06:00")}}
		h.in.Policies = []core.Policy{
			{Name: "default", Select: core.Selector{All: true}, Budget: &core.Budget{PerCycle: 1, DestructivePerCycle: 0, DestructivePerWindow: core.Unlimited}},
			lane,
		}
		var trace []string

		// window の外：allow が開かないので起こさない。
		r := h.run()
		if len(h.p.Invocations()) != 0 {
			t.Fatalf("window の外で起こした: %+v", r.Runs)
		}
		if len(r.Runs) != 0 || len(r.Lanes) != 1 || r.Lanes[0].Open || cli.ExitCode(r) != 0 {
			t.Fatalf("閉じた allow の対象を残りに数えた: %+v %+v", r.Runs, r.Lanes)
		}
		// window の中：枠の 2 つだけ起こす。壊す操作でも通常の budget（destructive_per_cycle 0）
		// で止めない。
		h.clock.t = h.clock.t.Add(2 * time.Hour)
		r = h.run()
		if n := len(h.p.Invocations()); n != 2 {
			t.Fatalf("枠の数だけ起こす: %d %+v", n, r.Runs)
		}
		if r.Halted() {
			t.Fatalf("allow で起こした Procedure を budget で止めた: %+v", r.Halts)
		}
		if m, _ := h.rec.Marks(); m.Lanes["reimage"].Used != 2 {
			t.Fatalf("使った枠: %+v", m.Lanes)
		}
		for _, s := range r.Runs {
			if s.Target == rid("rec", "n3").String() {
				t.Fatalf("使い切った枠で 3 つ目を出した: %+v", s)
			}
		}
		trace = append(trace, strings.Join(opsOf(h), ","))
		// Record の進みを失っても、済んだ対象には二度起こさない（done_when）。
		if err := os.RemoveAll(filepath.Join(h.rec.Dir(), "runs")); err != nil {
			t.Fatal(err)
		}
		r = h.run()
		if n := len(h.p.Invocations()); n != 2 {
			t.Fatalf("済んだ対象に起こし直した: %d", n)
		}
		// 枠を広げれば残りを起こす。
		h.in.Policies[1].Allow = &core.Allow{Kind: core.AllowReimage, MaxCount: 3}
		r = h.run()
		if n := len(h.p.Invocations()); n != 3 {
			t.Fatalf("広げた枠: %d %+v", n, r.Runs)
		}
		trace = append(trace, strings.Join(opsOf(h), ","))
		kinds := auditKinds(t, h)
		if !hasKind(kinds, "procedure.start") || !hasKind(kinds, "procedure.done") {
			t.Fatalf("監査: %v", kinds)
		}
		return trace
	})
}

// writeScript は step exec で動かすシェルスクリプトを書く。
func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func startCmd(t *testing.T, h *harness, proc string) {
	t.Helper()
	if _, err := record.WriteCommand(h.rec.Dir(), record.Command{Kind: "start", Procedure: proc, By: "alice", At: h.clock.t}); err != nil {
		t.Fatal(err)
	}
}

func execProc(name, command string, timeout time.Duration, args ...string) core.Procedure {
	return core.Procedure{Name: name, Target: core.ProcTarget{Type: "p/rec", ID: "sw1"}, Trigger: core.Trigger{Kind: core.TriggerManual},
		Concurrency: 1, Steps: []core.Step{{Name: "run", Kind: core.StepExec, Command: command, CommandArgs: args, Timeout: timeout}}}
}

// N-T3・E-T1：step exec は外のコマンドを 1 回動かす。引数の {target} を置き換え、
// SAKUTEI_* と PATH などだけを渡す（Sakutei の環境の credential を渡さない）。出力は
// Record・audit・Event・結果に出さない。失敗・時間切れは二度動かさず halt し、動かせ
// なかった（無い）なら次の cycle に動かし直す。
func TestExecStep(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		dir := t.TempDir()
		out := filepath.Join(dir, "out")
		t.Setenv("SAKUTEI_TEST_TOKEN", "do-not-pass")
		ok := writeScript(t, dir, "ok.sh", `echo "$@" >> `+out+`
env >> `+out+`
echo printed-secret-value
echo printed-secret-value >&2
`)
		fail := writeScript(t, dir, "fail.sh", "echo ran >> "+out+".fail\nexit 3\n")
		slow := writeScript(t, dir, "slow.sh", "echo ran >> "+out+".slow\nexec sleep 10\n")
		h := newHarness(t)
		h.in.Daemon = daemon
		h.in.Ranges = nil
		h.in.Resources = []core.Resource{decl("sw1", "v1")}
		h.p.Set(rid("rec", "sw1"), present(core.Fields{"value": "v1"}))
		h.in.Commands = map[string]string{"ok": ok, "fail": fail, "slow": slow, "missing": filepath.Join(dir, "missing.sh")}
		h.in.Procedures = []core.Procedure{
			execProc("ok", "ok", time.Minute, "{target}", "--value={desired.value}"),
			execProc("fail", "fail", time.Minute),
			execProc("slow", "slow", 200*time.Millisecond),
			execProc("missing", "missing", time.Minute),
		}
		var trace []string

		startCmd(t, h, "ok")
		r := h.run()
		if s := runOf(r, "ok"); s.State != "done" {
			t.Fatalf("%+v", s)
		}
		data, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		got := string(data)
		if !strings.Contains(got, "sw1 --value=v1\n") || !strings.Contains(got, "SAKUTEI_TARGET=p/rec/sw1") ||
			!strings.Contains(got, "SAKUTEI_STEP=run") || !strings.Contains(got, "PATH=") || strings.Contains(got, "do-not-pass") {
			t.Fatalf("引数と環境:\n%s", got)
		}
		trace = append(trace, "ok:"+runOf(r, "ok").State)

		startCmd(t, h, "fail")
		r = h.run()
		s := runOf(r, "fail")
		if s.State != "halted" || !strings.Contains(s.Reason, "終了コード 3") || s.Request == "" {
			t.Fatalf("失敗は halt して続ける承認を頼む: %+v", s)
		}
		trace = append(trace, "fail:"+s.State)

		startCmd(t, h, "slow")
		began := time.Now()
		r = h.run()
		s = runOf(r, "slow")
		if s.State != "halted" || !strings.Contains(s.Reason, "timeout") {
			t.Fatalf("時間切れ: %+v", s)
		}
		if d := time.Since(began); d > 8*time.Second {
			t.Fatalf("時間切れで止めない: %s", d)
		}
		trace = append(trace, "slow:"+s.State)

		startCmd(t, h, "missing")
		r = h.run()
		s = runOf(r, "missing")
		if s.State != "running" || !strings.Contains(s.Waiting, "送れていない") {
			t.Fatalf("動かせないなら次の cycle に動かし直す: %+v", s)
		}
		trace = append(trace, "missing:"+s.State)

		// 次の cycle：失敗・時間切れのコマンドを二度動かさない。
		r = h.run()
		for _, f := range []string{out + ".fail", out + ".slow"} {
			if data, _ := os.ReadFile(f); strings.Count(string(data), "ran") != 1 {
				t.Fatalf("%s を二度動かした: %q", f, data)
			}
		}
		if s := runOf(r, "missing"); s.State != "running" {
			t.Fatalf("%+v", s)
		}

		// 出力は Record・audit・Event・結果のどこにも出さない。
		js, _ := json.Marshal(r)
		if strings.Contains(string(js), "printed-secret-value") {
			t.Fatal("結果にコマンドの出力が出た")
		}
		err = filepath.Walk(h.rec.Dir(), func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			if err == nil && strings.Contains(string(b), "printed-secret-value") {
				t.Errorf("Record の %s にコマンドの出力が出た", p)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		kinds := auditKinds(t, h)
		if !hasKind(kinds, "procedure.exec") || !hasKind(kinds, "procedure.exec:error") || !hasKind(kinds, "procedure.exec:not_sent") {
			t.Fatalf("監査: %v", kinds)
		}
		return trace
	})
}

// step exec は壊す変更として budget に数える（何を変えるかコアには分からない）。
func TestExecCountsAsDestructive(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t)
	h.in.Ranges = nil
	h.in.Resources = []core.Resource{decl("sw1", "v1")}
	h.p.Set(rid("rec", "sw1"), present(core.Fields{"value": "v1"}))
	h.in.Commands = map[string]string{"ok": writeScript(t, dir, "ok.sh", "echo ran >> "+filepath.Join(dir, "out")+"\n")}
	h.in.Procedures = []core.Procedure{execProc("ok", "ok", time.Minute)}
	h.in.Policies = []core.Policy{{Name: "default", Select: core.Selector{All: true},
		Budget: &core.Budget{PerCycle: core.Unlimited, DestructivePerCycle: 0, DestructivePerWindow: core.Unlimited}}}
	startCmd(t, h, "ok")
	r := h.run()
	if s := runOf(r, "ok"); s.State != "running" || !strings.Contains(s.Waiting, "destructive_per_cycle") {
		t.Fatalf("%+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "out")); err == nil {
		t.Fatal("budget を超えて動かした")
	}
}

// E-F2：on_failure の rollback。失敗したら rollback の step を流してから halt する。
// rollback の最中は Procedure の timeout・done_when を見ない。送る途中で止まった（送れたか
// 分からない）ときは rollback せず、人が決める（不変条件 16）。
func TestRollbackOnFailure(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		sw := rid("rec", "sw1")
		h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
		p := upgrade(core.Step{Name: "migrate", Kind: core.StepInvoke, Op: "upgrade"})
		p.Rollback = []core.Step{{Name: "revert", Kind: core.StepInvoke, Op: "revert"}, {Name: "settle", Kind: core.StepWait, For: 5 * time.Minute}}
		h.in.Procedures = []core.Procedure{p}
		h.p.Set(sw, present(core.Fields{"value": "v1"}))
		h.p.SetOp("rec", "upgrade", core.OpSpec{}, core.Fields{"value": "v2"})
		h.p.SetOp("rec", "revert", core.OpSpec{}, core.Fields{"value": "v1"})
		h.p.OnInvoke(func(_ core.ID, op string, _ core.Fields) error {
			if op == "upgrade" {
				return errors.New("migration 3 で失敗")
			}
			return nil
		})
		var trace []string

		r := h.run()
		s := runOf(r, "up")
		if !s.Rollback || s.StepName != "settle" || s.State != "running" {
			t.Fatalf("失敗したら同じ cycle に rollback を流す: %+v", s)
		}
		if ops := opsOf(h); !reflect.DeepEqual(ops, []string{"upgrade p/rec/sw1", "revert p/rec/sw1"}) {
			t.Fatalf("%v", ops)
		}
		trace = append(trace, strings.Join(opsOf(h), ","))
		h.clock.t = h.clock.t.Add(6 * time.Minute)
		r = h.run()
		s = runOf(r, "up")
		if s.State != "halted" || !strings.Contains(s.Reason, "migration 3 で失敗") || !strings.Contains(s.Reason, "rollback を流し終えた") || s.Request != "" {
			t.Fatalf("rollback のあとは halt（続ける承認は頼まない）: %+v", s)
		}
		// halt した対象は収束でも戻さず、二度流さない。
		r = h.run()
		if n := len(h.p.Invocations()); n != 2 || len(h.p.Writes()) != 0 || runOf(r, "up").State != "halted" {
			t.Fatalf("%v %v", h.p.Invocations(), h.p.Writes())
		}
		kinds := auditKinds(t, h)
		if !hasKind(kinds, "procedure.rollback") || !hasKind(kinds, "procedure.halt:halted") {
			t.Fatalf("監査: %v", kinds)
		}
		trace = append(trace, strings.Join(opsOf(h), ","))
		return trace
	})
}

// step の timeout（wait・gate の拒否なども）でも rollback を流す。送る途中で止まったときは
// rollback せず、続ける承認を頼む。
func TestRollbackOnTimeoutNotOnInterruption(t *testing.T) {
	h := newHarness(t)
	sw := rid("rec", "sw1")
	h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
	p := upgrade(core.Step{Name: "migrate", Kind: core.StepInvoke, Op: "upgrade"},
		core.Step{Name: "confirm", Kind: core.StepWait, When: `observe(p/rec/{target}).zone == "ok"`, Timeout: 10 * time.Minute})
	p.Rollback = []core.Step{{Name: "revert", Kind: core.StepInvoke, Op: "revert"}}
	h.in.Procedures = []core.Procedure{p}
	h.p.Set(sw, present(core.Fields{"value": "v1"}))
	h.p.SetOp("rec", "upgrade", core.OpSpec{}, nil)
	h.p.SetOp("rec", "revert", core.OpSpec{}, nil)
	h.run()
	h.clock.t = h.clock.t.Add(11 * time.Minute)
	r := h.run()
	if s := runOf(r, "up"); s.State != "halted" || !strings.Contains(s.Reason, "timeout") || len(h.p.Invocations()) != 2 {
		t.Fatalf("%+v %v", s, h.p.Invocations())
	}

	h2 := newHarness(t)
	h2.in.Resources = []core.Resource{swDecl("sw1", "v2")}
	h2.in.Procedures = []core.Procedure{p}
	h2.p.Set(sw, present(core.Fields{"value": "v1"}))
	h2.p.SetOp("rec", "upgrade", core.OpSpec{}, nil)
	h2.p.SetOp("rec", "revert", core.OpSpec{}, nil)
	h2.p.OnInvoke(func(core.ID, string, core.Fields) error { panic(crash{}) })
	if _, crashed := h2.runCrash(); !crashed {
		t.Fatal("送る途中で止まるはず")
	}
	h2.p.OnInvoke(nil)
	r = h2.run()
	if s := runOf(r, "up"); s.State != "halted" || s.Rollback || s.Request == "" || len(h2.p.Invocations()) != 1 {
		t.Fatalf("送る途中で止まったら rollback せず人が決める: %+v", s)
	}
}

// E-J8・E-H6・N-J8：disruption の見積もりと影響を gate に見せ、最初の書く step の前に
// Event Disruption を出して notify_before だけ待つ。
func TestDisruptionNotifiesBeforeWrite(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		sw := rid("rec", "sw1")
		h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
		p := upgrade(core.Step{Name: "approve", Kind: core.StepGate, Gate: &core.Approval{N: 1, Of: []string{"alice"}}},
			core.Step{Name: "upgrade", Kind: core.StepInvoke, Op: "upgrade"})
		p.Disruption = &core.Disruption{Estimate: 15 * time.Minute, Affects: "拠点 a の外向き通信", NotifyBefore: 30 * time.Minute}
		h.in.Procedures = []core.Procedure{p}
		h.p.Set(sw, present(core.Fields{"value": "v1"}))
		h.p.SetOp("rec", "upgrade", core.OpSpec{}, core.Fields{"value": "v2"})
		var trace []string
		var notices int

		r := h.run()
		s := runOf(r, "up")
		a, ok, _ := record.ReadApproval(h.rec.Dir(), s.Request)
		if !ok || !strings.Contains(a.Request.Subject, "拠点 a の外向き通信") || !strings.Contains(a.Request.Subject, "15m") || s.Disruption == "" {
			t.Fatalf("gate に見積もりと影響を見せる: %+v %+v", a.Request, s)
		}
		if err := record.WriteDecision(h.rec.Dir(), s.Request, record.Decision{By: "alice", Decision: record.Approve, At: h.clock.t}); err != nil {
			t.Fatal(err)
		}
		r = h.run()
		notices += len(eventsOf(r, "Disruption"))
		if len(h.p.Invocations()) != 0 || notices != 1 || !strings.Contains(eventsOf(r, "Disruption")[0].Message, "拠点 a") {
			t.Fatalf("知らせた cycle に送った・知らせない: %v %+v", h.p.Invocations(), r.Events)
		}
		trace = append(trace, runOf(r, "up").Waiting)
		h.clock.t = h.clock.t.Add(20 * time.Minute)
		r = h.run()
		notices += len(eventsOf(r, "Disruption"))
		if len(h.p.Invocations()) != 0 || !strings.Contains(runOf(r, "up").Waiting, "notify_before") {
			t.Fatalf("notify_before の前に送った: %+v", runOf(r, "up"))
		}
		h.clock.t = h.clock.t.Add(11 * time.Minute)
		r = h.run()
		notices += len(eventsOf(r, "Disruption"))
		if s := runOf(r, "up"); s.State != "done" || len(h.p.Invocations()) != 1 || notices != 1 {
			t.Fatalf("%+v notices=%d", s, notices)
		}
		if !hasKind(auditKinds(t, h), "procedure.disruption") {
			t.Fatal("監査に残す")
		}
		trace = append(trace, runOf(r, "up").State)
		return trace
	})
}

// plan は Procedure を進めず、before_delete・allow の枠・disruption の判定を reconcile と
// 同じに出す（不変条件 30）。
func TestPlanShowsProcedureExtensions(t *testing.T) {
	h := newHarness(t)
	h.in.Ranges = nil
	gone := absent("db1")
	gone.Labels = map[string]string{"role": "db"}
	h.in.Resources = []core.Resource{gone}
	h.in.Procedures = []core.Procedure{backupProc()}
	h.p.Set(rid("rec", "db1"), present(core.Fields{"value": "x"}))
	h.p.SetOp("rec", "backup", core.OpSpec{}, nil)
	marks, _ := h.rec.Marks()
	r := cycle.Plan(context.Background(), h.in, h.rec.Dir(), marks, "")
	if c := find(r, rid("rec", "db1")); c.Action != plan.ActWait || len(c.BeforeDelete) != 1 {
		t.Fatalf("%+v", c)
	}
	if s := runOf(r, "final-backup"); s.State != "start" || len(h.p.Invocations()) != 0 {
		t.Fatalf("%+v", s)
	}
	if runs, _ := record.ReadRuns(h.rec.Dir()); len(runs) != 0 || cli.ExitCode(r) != cli.ExitRemaining {
		t.Fatalf("plan が書いた: %+v", runs)
	}
}
