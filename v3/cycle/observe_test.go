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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/cycle"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// seen は Observe に渡された ID を覚える provider。
type seen struct {
	*fake.Provider
	mu  sync.Mutex
	ids map[core.ID]int
}

func (s *seen) Observe(ctx context.Context, ids []core.ID) (map[core.ID]core.Observation, error) {
	s.mu.Lock()
	for _, id := range ids {
		s.ids[id]++
	}
	s.mu.Unlock()
	return s.Provider.Observe(ctx, ids)
}

// take は前に呼んでからこれまでに観測した ID を返し、数え直す。
func (s *seen) take() map[core.ID]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.ids
	s.ids = map[core.ID]int{}
	return out
}

// slowPolicy は labels.tier=slow の宣言を 3 cycle に 1 回観測する Policy。
var slowPolicy = core.Policy{Name: "slow", Select: core.Selector{Labels: map[string]string{"tier": "slow"}}, ObserveEvery: 3}

func slowDecl(name, value string) core.Resource {
	r := decl(name, value)
	r.Labels = map[string]string{"tier": "slow"}
	return r
}

func observeHarness(t *testing.T) (*harness, *seen) {
	h := newHarness(t)
	s := &seen{Provider: h.p, ids: map[core.ID]int{}}
	h.in.Providers = map[string]core.Provider{"p": s}
	h.in.Ranges = nil
	h.in.Policies = []core.Policy{slowPolicy}
	return h, s
}

// TestObserveEvery（E-N2）：observe_every の宣言は、初回に観測して宣言どおりなら、間の
// cycle は観測せず、手で変えられても何もしない（前の観測を使わない、不変条件 1）。間隔が
// 来た cycle に観測して直す。observe_every の無い宣言は毎 cycle 観測する。
func TestObserveEvery(t *testing.T) {
	h, s := observeHarness(t)
	fast, slow := rid("rec", "fast"), rid("rec", "slow")
	h.in.Resources = []core.Resource{decl("fast", "a"), slowDecl("slow", "a")}
	h.p.Set(fast, present(core.Fields{"value": "a"}))
	h.p.Set(slow, present(core.Fields{"value": "a"}))

	r := h.run() // cycle 1：初回は観測する
	if got := s.take(); got[slow] != 1 || got[fast] != 1 {
		t.Fatalf("cycle 1 の観測: %v", got)
	}
	if c := find(r, slow); c.Op != plan.None || c.ObserveEvery != 3 {
		t.Fatalf("cycle 1: %+v", c)
	}
	m, _ := h.rec.Marks()
	if got := m.Converged["p/rec/slow"]; got.Cycle != 1 || got.Desired == "" || len(m.Converged) != 1 {
		t.Fatalf("marks: %+v", m.Converged)
	}
	if data, _ := os.ReadFile(filepath.Join(h.rec.Dir(), "marks.json")); strings.Contains(string(data), `"value"`) {
		t.Fatalf("Record に観測の値がある（不変条件 1）: %s", data)
	}

	h.p.Set(slow, present(core.Fields{"value": "x"})) // 手で変えた
	for n := uint64(2); n <= 3; n++ {
		r = h.run()
		if got := s.take(); got[slow] != 0 || got[fast] != 1 {
			t.Fatalf("cycle %d の観測: %v", n, got)
		}
		c := find(r, slow)
		if c.Op != plan.Skipped || c.Action != "" || c.Observed != 1 || c.NextObserve != 4 || r.Cycle != n {
			t.Fatalf("cycle %d: %+v cycle=%d", n, c, r.Cycle)
		}
		if cli.ExitCode(r) != cli.ExitOK || len(h.p.Writes()) != 0 {
			t.Fatalf("cycle %d: exit=%d writes=%v", n, cli.ExitCode(r), h.p.Writes())
		}
	}

	r = h.run() // cycle 4：間隔が来たので観測して直す
	if got := s.take(); got[slow] < 1 {
		t.Fatalf("cycle 4 の観測: %v", got)
	}
	if c := find(r, slow); c.Op != plan.Update || c.Outcome != plan.OutcomeOK || c.After != plan.None || c.Cause != "" {
		t.Fatalf("cycle 4: %+v", c)
	}
	if m, _ := h.rec.Marks(); m.Converged["p/rec/slow"].Cycle != 4 {
		t.Fatalf("cycle 4 の marks: %+v", m.Converged)
	}
	h.run() // cycle 5：直して宣言どおりだったので、また間引く
	if got := s.take(); got[slow] != 0 {
		t.Fatalf("cycle 5 の観測: %v", got)
	}
}

// TestObserveEveryForced（E-N2）：宣言が変わった cycle・未収束のあいだ・バージョンを受け
// 入れていない provider は、間隔によらず観測する。
func TestObserveEveryForced(t *testing.T) {
	slow := rid("rec", "slow")
	setup := func(t *testing.T) (*harness, *seen) {
		h, s := observeHarness(t)
		h.in.Resources = []core.Resource{slowDecl("slow", "a")}
		h.p.Set(slow, present(core.Fields{"value": "a"}))
		h.run()
		s.take()
		return h, s
	}

	t.Run("宣言が変わった", func(t *testing.T) {
		h, s := setup(t)
		h.in.Resources = []core.Resource{slowDecl("slow", "b")}
		r := h.run()
		if got := s.take(); got[slow] < 1 {
			t.Fatalf("観測: %v", got)
		}
		if c := find(r, slow); c.Op != plan.Update || c.Outcome != plan.OutcomeOK {
			t.Fatalf("%+v", c)
		}
	})

	t.Run("未収束", func(t *testing.T) {
		h, s := setup(t)
		// report の Policy でずれを残す：直らないあいだは毎 cycle 観測して通知し続ける。
		h.in.Policies = []core.Policy{slowPolicy, {Name: "hold", Select: core.Selector{All: true}, Mode: core.ModeReport}}
		h.in.Resources = []core.Resource{slowDecl("slow", "b")}
		for n := 0; n < 4; n++ {
			r := h.run()
			if got := s.take(); got[slow] != 1 {
				t.Fatalf("%d 回目の観測: %v", n, got)
			}
			if c := find(r, slow); c.Op != plan.Update || c.Action != plan.ActReport {
				t.Fatalf("%d 回目: %+v", n, c)
			}
		}
		if m, _ := h.rec.Marks(); len(m.Converged) != 0 {
			t.Fatalf("未収束の宣言に印がある: %+v", m.Converged)
		}
	})

	t.Run("Unknown のあと", func(t *testing.T) {
		h, s := setup(t)
		h.in.Resources = []core.Resource{slowDecl("slow", "b")}
		h.p.Omit(slow)
		if c := find(h.run(), slow); c.Op != plan.Unknown {
			t.Fatalf("%+v", c)
		}
		h.p.Set(slow, present(core.Fields{"value": "b"}))
		h.in.Resources = []core.Resource{slowDecl("slow", "b")}
		s.take()
		if c := find(h.run(), slow); c.Op != plan.None {
			t.Fatalf("Unknown の次の cycle: %+v", c)
		}
		if got := s.take(); got[slow] != 1 {
			t.Fatalf("観測: %v", got)
		}
	})

	t.Run("provider のバージョン", func(t *testing.T) {
		h, s := setup(t)
		h.p.SetVersion("fake/2")
		h.p.Set(slow, present(core.Fields{"value": "x"}))
		r := h.run()
		if got := s.take(); got[slow] != 1 {
			t.Fatalf("観測: %v", got)
		}
		if c := find(r, slow); c.Op != plan.Update || c.Action != plan.ActReport {
			t.Fatalf("%+v", c)
		}
		if len(r.Versions) != 1 || r.Versions[0].State != plan.VersionPending {
			t.Fatalf("versions: %+v", r.Versions)
		}
		// 受け入れを待つあいだも毎 cycle 観測する（間引くと差分が無いと言えない）。
		h.p.Set(slow, present(core.Fields{"value": "a"}))
		r = h.run()
		if got := s.take(); got[slow] != 1 {
			t.Fatalf("観測: %v", got)
		}
		if len(r.Versions) != 1 || r.Versions[0].State != plan.VersionAuto {
			t.Fatalf("versions: %+v", r.Versions)
		}
		h.run()
		if got := s.take(); got[slow] != 0 {
			t.Fatalf("受け入れたあとの観測: %v", got)
		}
	})
}

// TestObserveEveryDependency（E-N2・不変条件 3）：毎 cycle 観測する宣言が依る上流は、
// observe_every があっても観測し（待ちの判定に要る）、比べて直す。上流に依らない
// observe_every の下流は間引く。
func TestObserveEveryDependency(t *testing.T) {
	h, s := observeHarness(t)
	up, app, leaf := rid("rec", "up"), rid("rec", "app"), rid("rec", "leaf")
	a := decl("app", "v1")
	a.DependsOn = []core.Dependency{{On: up}}
	l := slowDecl("leaf", "a")
	l.DependsOn = []core.Dependency{{On: up}}
	h.in.Resources = []core.Resource{slowDecl("up", "a"), a, l}
	h.p.Set(up, present(core.Fields{"value": "a"}))
	h.p.Set(app, present(core.Fields{"value": "v1"}))
	h.p.Set(leaf, present(core.Fields{"value": "a"}))
	h.run()
	s.take()

	h.p.Set(up, present(core.Fields{"value": "x"}))
	r := h.run()
	got := s.take()
	if got[up] < 1 || got[leaf] != 0 { // up は Apply のあとにも再観測する
		t.Fatalf("観測: %v", got)
	}
	if c := find(r, up); c.Op != plan.Update || c.Outcome != plan.OutcomeOK {
		t.Fatalf("上流: %+v", c)
	}
	if c := find(r, leaf); c.Op != plan.Skipped {
		t.Fatalf("下流: %+v", c)
	}
}

// TestObserveEveryEvents（不変条件 29）：観測を間引いた cycle は、その宣言の Event を
// resolved にしない。
func TestObserveEveryEvents(t *testing.T) {
	h, _ := observeHarness(t)
	slow := rid("rec", "slow")
	h.in.Resources = []core.Resource{slowDecl("slow", "a")}
	h.p.Set(slow, present(core.Fields{"value": "a"}))
	h.run()
	if err := h.rec.WriteEventState(record.EventState{Seq: 100, Firing: []core.Event{{Kind: "Unknown", Resource: slow.String(),
		Type: core.StateEvent, State: core.Firing, Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	r := h.run()
	if c := find(r, slow); c.Op != plan.Skipped {
		t.Fatalf("%+v", c)
	}
	for _, e := range r.Events {
		if e.State == core.Resolved {
			t.Fatalf("間引いた cycle に resolved にした: %+v", e)
		}
	}
	st, _ := h.rec.EventState()
	if len(st.Firing) != 1 || st.Firing[0].Count != 1 {
		t.Fatalf("firing: %+v", st.Firing)
	}
}

// TestObserveEveryOnceEqualsRestart（不変条件 30）：cycle をまたぐ間引きの状態は Record に
// だけ置く。cycle ごとに Record を開き直しても（cron の one-shot 実行）、同じ Record を
// 使い続けても（daemon）、観測と結果が同じ。
func TestObserveEveryOnceEqualsRestart(t *testing.T) {
	trace := func(reopen bool) []string {
		h, s := observeHarness(t)
		slow := rid("rec", "slow")
		h.in.Resources = []core.Resource{slowDecl("slow", "a"), decl("fast", "a")}
		h.p.Set(slow, present(core.Fields{"value": "a"}))
		h.p.Set(rid("rec", "fast"), present(core.Fields{"value": "a"}))
		var out []string
		for n := 1; n <= 8; n++ {
			if n == 3 {
				h.p.Set(slow, present(core.Fields{"value": "x"}))
			}
			if reopen {
				rec, err := record.Open(h.rec.Dir())
				if err != nil {
					t.Fatal(err)
				}
				h.in.Record = rec
			}
			r, err := cycle.Run(context.Background(), h.in)
			if err != nil {
				t.Fatal(err)
			}
			c := find(r, slow)
			out = append(out, string(c.Op)+"/"+string(c.Outcome)+"/"+string(rune('0'+s.take()[slow])))
		}
		return out
	}
	a, b := trace(true), trace(false)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("one-shot 実行 %v\ndaemon %v", a, b)
	}
	want := []string{"none//1", "skipped//0", "skipped//0", "update/ok/2", "skipped//0", "skipped//0", "none//1", "skipped//0"}
	if !reflect.DeepEqual(a, want) {
		t.Fatalf("got %v want %v", a, want)
	}
}

// TestObserveEveryPlan（不変条件 30）：plan は reconcile と同じく間引き、何も書かない。
func TestObserveEveryPlan(t *testing.T) {
	h, s := observeHarness(t)
	slow := rid("rec", "slow")
	h.in.Resources = []core.Resource{slowDecl("slow", "a")}
	h.p.Set(slow, present(core.Fields{"value": "a"}))
	h.run()
	s.take()
	before, _ := h.rec.Marks()
	m, _ := record.ReadMarks(h.rec.Dir())
	r := cycle.Plan(context.Background(), h.in, h.rec.Dir(), m, "")
	if c := find(r, slow); c.Op != plan.Skipped || c.NextObserve != 4 || r.Cycle != 2 {
		t.Fatalf("plan: %+v cycle=%d", c, r.Cycle)
	}
	if got := s.take(); got[slow] != 0 {
		t.Fatalf("plan の観測: %v", got)
	}
	if after, _ := h.rec.Marks(); !reflect.DeepEqual(before, after) {
		t.Fatalf("plan が marks を変えた")
	}
	// Record なしの plan は前の印を持たないので観測する。
	r = cycle.Plan(context.Background(), h.in, "", record.Marks{}, "")
	if c := find(r, slow); c.Op != plan.None {
		t.Fatalf("Record なしの plan: %+v", c)
	}
}

// TestObserveEveryBeforeDelete（E-N2・E-C3）：before_delete の Procedure と observe_every を
// 合わせても、消す前に Procedure を走らせ、消すまで毎 cycle 観測する。消して宣言どおりに
// なったあとで間引く。
func TestObserveEveryBeforeDelete(t *testing.T) {
	h, s := observeHarness(t)
	db := rid("rec", "db1")
	gone := absent("db1")
	gone.Labels = map[string]string{"role": "db", "tier": "slow"}
	h.in.Resources = []core.Resource{gone}
	h.in.Procedures = []core.Procedure{backupProc()}
	h.p.Set(db, present(core.Fields{"value": "x"}))
	h.p.SetOp("rec", "backup", core.OpSpec{}, nil)

	r := h.run() // cycle 1：backup を送って走り終わる。消さない
	if c := find(r, db); c.Op != plan.Delete || c.Action != plan.ActWait || runOf(r, "final-backup").State != "cleared" {
		t.Fatalf("cycle 1: %+v %+v", c, runOf(r, "final-backup"))
	}
	r = h.run() // cycle 2：消して、走り終わった印を片づける
	if c := find(r, db); c.Outcome != plan.OutcomeOK || c.After != plan.None {
		t.Fatalf("cycle 2: %+v", c)
	}
	if runs, _ := record.ReadRuns(h.rec.Dir()); len(runs) != 0 {
		t.Fatalf("進みが残る: %+v", runs)
	}
	s.take()
	r = h.run() // cycle 3：消して宣言どおりになったので間引く
	if c := find(r, db); c.Op != plan.Skipped || len(h.p.Invocations()) != 1 || len(h.deletes()) != 1 {
		t.Fatalf("cycle 3: %+v", c)
	}
	if got := s.take(); got[db] != 0 {
		t.Fatalf("cycle 3 の観測: %v", got)
	}
}

// TestObserveEveryBusyProcedure（E-N2）：Procedure の進みが Record にある対象（ここでは
// before_delete で走り終わって消すのを待つ cleared）は、印があっても間引かずに観測する。
// 観測して消えたと確かめてから、進みを片づける（間引いた対象を「消した」と読まない）。
func TestObserveEveryBusyProcedure(t *testing.T) {
	h, s := observeHarness(t)
	db := rid("rec", "db1")
	gone := absent("db1")
	gone.Labels = map[string]string{"role": "db", "tier": "slow"}
	h.in.Resources = []core.Resource{gone}
	h.in.Procedures = []core.Procedure{backupProc()}
	h.run() // cycle 1：無いので宣言どおり。印を書く
	if m, _ := h.rec.Marks(); m.Converged[db.String()].Cycle != 1 {
		t.Fatalf("marks: %+v", m.Converged)
	}
	if err := h.rec.WriteRun(record.Run{Procedure: "final-backup", Target: db.String(), RunID: "r-1", Step: 1, State: record.RunCleared}); err != nil {
		t.Fatal(err)
	}
	s.take()
	r := h.run() // cycle 2：進みがあるので観測する
	if got := s.take(); got[db] != 1 {
		t.Fatalf("観測: %v", got)
	}
	if c := find(r, db); c.Op != plan.None {
		t.Fatalf("%+v", c)
	}
	if st := runOf(r, "final-backup"); st.State != "done" {
		t.Fatalf("進み: %+v", st)
	}
	if runs, _ := record.ReadRuns(h.rec.Dir()); len(runs) != 0 {
		t.Fatalf("進みが残る: %+v", runs)
	}
	h.run() // cycle 3：進みが無くなったので間引く
	if got := s.take(); got[db] != 0 {
		t.Fatalf("cycle 3 の観測: %v", got)
	}
}
