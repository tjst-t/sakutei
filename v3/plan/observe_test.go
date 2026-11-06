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

package plan_test

import (
	"context"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// observe_every の間引きから外すもの（E-N2・不変条件 3）：消す宣言の下流（下流から消す
// 順序を見る）と、観測する宣言と同じ transaction.group の宣言。ほかの間引ける宣言は観測
// しない。印が無い・宣言が変わった・間隔が来た宣言は観測する。
func TestObserveEverySkipping(t *testing.T) {
	p := fake.New(schema)
	r := func(name, value string) core.Resource {
		x := res("record", name, core.Fields{"value": value})
		x.Labels = map[string]string{"tier": "slow"}
		return x
	}
	gone := core.Resource{ID: id("record", "gone"), Ensure: core.EnsureAbsent, Labels: map[string]string{"tier": "slow"}}
	child := r("child", "a")
	child.DependsOn = []core.Dependency{{On: gone.ID}}
	g1, g2 := r("g1", "a"), r("g2", "a")
	g1.Apply = &core.ApplyOptions{Transaction: &core.TxnSpec{Group: "edge", Timeout: time.Second}}
	g2.Apply = &core.ApplyOptions{Transaction: &core.TxnSpec{Group: "edge", Timeout: time.Second}}
	quiet, changed, due, fresh := r("quiet", "a"), r("changed", "b"), r("due", "a"), r("fresh", "a")
	all := []core.Resource{gone, child, g1, g2, quiet, changed, due, fresh}
	for _, x := range []core.Resource{child, g1, g2, quiet, changed, due, fresh} {
		p.Set(x.ID, present(core.Fields{"value": "a"}))
	}
	p.Set(gone.ID, present(core.Fields{}))

	mark := func(x core.Resource, cycle uint64) record.ConvergedMark {
		return record.ConvergedMark{Cycle: cycle, Desired: plan.DesiredHash(x)}
	}
	marks := record.Marks{Cycle: 9, Converged: map[string]record.ConvergedMark{
		child.ID.String(): mark(child, 9), g2.ID.String(): mark(g2, 9), quiet.ID.String(): mark(quiet, 9),
		changed.ID.String(): mark(r("changed", "a"), 9), due.ID.String(): mark(due, 7),
	}}
	pol := core.Policy{Name: "slow", Select: core.Selector{Labels: map[string]string{"tier": "slow"}}, ObserveEvery: 3}
	out := plan.Decide(context.Background(), plan.Input{Resources: all, Policies: []core.Policy{pol},
		Readers: map[string]core.Reader{"dns": p}, Marks: marks, Now: time.Now()})
	want := map[string]plan.Op{
		"dns/record/gone": plan.Delete, "dns/record/child": plan.None, // 消す宣言の下流は観測する
		"dns/record/g1": plan.None, "dns/record/g2": plan.None, // 同じ group
		"dns/record/quiet": plan.Skipped, "dns/record/changed": plan.Update, "dns/record/due": plan.None, "dns/record/fresh": plan.None,
	}
	for _, c := range out.Changes {
		if want[c.Resource] != c.Op {
			t.Errorf("%s: %s（%s）want %s", c.Resource, c.Op, c.Note, want[c.Resource])
		}
	}
	if out.Cycle != 10 || len(out.Changes) != len(want) {
		t.Fatalf("cycle=%d changes=%d", out.Cycle, len(out.Changes))
	}
	if c := find(out, "dns/record/gone"); c.Action != plan.ActWait {
		t.Fatalf("下流が残る消す宣言: %+v", c)
	}
}

func find(r plan.Result, name string) plan.Change {
	for _, c := range r.Changes {
		if c.Resource == name {
			return c
		}
	}
	return plan.Change{}
}

// Procedure の進みが Record にある対象（Busy）は間引かない（E-N2）。
func TestObserveEveryBusy(t *testing.T) {
	p := fake.New(schema)
	x := res("record", "x", core.Fields{"value": "a"})
	x.Labels = map[string]string{"tier": "slow"}
	p.Set(x.ID, present(core.Fields{"value": "a"}))
	pol := core.Policy{Name: "slow", Select: core.Selector{Labels: map[string]string{"tier": "slow"}}, ObserveEvery: 3}
	in := plan.Input{Resources: []core.Resource{x}, Policies: []core.Policy{pol}, Readers: map[string]core.Reader{"dns": p},
		Marks: record.Marks{Cycle: 1, Converged: map[string]record.ConvergedMark{x.ID.String(): {Cycle: 1, Desired: plan.DesiredHash(x)}}}, Now: time.Now()}
	if c := find(plan.Decide(context.Background(), in), x.ID.String()); c.Op != plan.Skipped {
		t.Fatalf("進みが無い: %+v", c)
	}
	in.Busy = map[core.ID]bool{x.ID: true}
	if c := find(plan.Decide(context.Background(), in), x.ID.String()); c.Op != plan.None {
		t.Fatalf("進みがある: %+v", c)
	}
}
