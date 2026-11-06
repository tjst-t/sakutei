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
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// TestCompareMatch は provider が決めた比べ方（FieldSpec.Match）で比べる
// （E-I7・E-D1）。観測に無い field も Match が等しいと言えば差分にしない（作る
// ときだけ使う field）。
func TestCompareMatch(t *testing.T) {
	ks := core.KindSchema{Fields: map[string]core.FieldSpec{
		"memory":   {Type: core.String, Match: func(d, o any) bool { return strings.TrimSuffix(d.(string), "M") == o }},
		"template": {Type: core.String, Match: func(any, any) bool { return true }},
	}}
	r := core.Resource{ID: core.ID{Type: "pve/vm", Name: "a"}, Fields: core.Fields{"memory": "2048M", "template": "debian"}}
	if c := plan.Compare(r, ks, present(core.Fields{"memory": "2048"})); c.Op != plan.None {
		t.Fatalf("%+v", c)
	}
	c := plan.Compare(r, ks, present(core.Fields{"memory": "4096"}))
	if c.Op != plan.Update || len(c.Fields) != 1 || c.Fields[0].Name != "memory" {
		t.Fatalf("%+v", c)
	}
	if c := plan.Compare(r, ks, core.Observation{Availability: core.Absent}); c.Op != plan.Create || len(c.Fields) != 2 {
		t.Fatalf("作るときは template も渡す: %+v", c)
	}
}

type classified struct {
	*fake.Provider
	hints []core.Hint
}

func (c classified) Classify(core.ID, core.Observation, core.Fields) []core.Hint { return c.hints }

// TestDecideClassifier は provider が状況で言った壊す変更を budget の壊す変更に数え、
// 承認が要る変更を承認が揃うまで Apply しない（§3.3、E-C2・E-B6・不変条件 9・21）。
func TestDecideClassifier(t *testing.T) {
	ks := core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"vm": {Fields: map[string]core.FieldSpec{"disk": {Type: core.String}}}}}
	vm := core.ID{Type: "pve/vm", Name: "a"}
	newP := func(h ...core.Hint) classified {
		p := fake.New(ks)
		p.Set(vm, core.Observation{Availability: core.Present, Fields: core.Fields{"disk": "a"}})
		return classified{Provider: p, hints: h}
	}
	res := []core.Resource{{ID: vm, Fields: core.Fields{"disk": "b"}}}
	decide := func(p classified, pol ...core.Policy) plan.Change {
		out := plan.Decide(context.Background(), plan.Input{Resources: res, Policies: pol, Now: time.Unix(0, 0),
			Readers: map[string]core.Reader{"pve": p}})
		return out.Changes[0]
	}

	c := decide(newP(core.Hint{Field: "disk", Destructive: true, Reason: "規則を変える"}))
	if !c.Destructive || c.Action != plan.ActApply || len(c.Classified) != 1 {
		t.Fatalf("%+v", c)
	}
	budget := core.Policy{Name: "b", Select: core.Selector{All: true}, Budget: &core.Budget{PerCycle: core.Unlimited,
		DestructivePerCycle: 0, DestructivePerWindow: core.Unlimited, MaxIneffectiveApplies: core.Unlimited}}
	if c := decide(newP(core.Hint{Destructive: true}), budget); c.Action != plan.ActHalt {
		t.Fatalf("壊す変更が budget に数えられない: %+v", c)
	}

	c = decide(newP(core.Hint{Field: "disk", NeedsApproval: true, Reason: "volume を付け替える"}))
	if c.Action != plan.ActPending || c.NewRequest == nil || len(c.NewRequest.Rules) != 1 || c.NewRequest.Rules[0].N != 1 {
		t.Fatalf("承認を求めない: %+v", c)
	}
	if c := decide(newP()); c.Action != plan.ActApply || c.NeedsApproval {
		t.Fatalf("%+v", c)
	}
}

// TestDecideFieldDestructive は Schema が壊すとした field（FieldSpec.Destructive）の
// 変更を budget の壊す変更に数える（§3.3、E-C1・不変条件 9）。承認は ensure: absent と
// 同じく、該当する Policy に approval があるときだけ求める（不変条件 21）。作る・変える・
// 消すのどれで壊すかは field ごとに決まる。
func TestDecideFieldDestructive(t *testing.T) {
	ks := core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"chain": {Fields: map[string]core.FieldSpec{
		"rules":  {Type: core.List},
		"hook":   {Type: core.String, Destructive: core.DestructiveOnCreate | core.DestructiveOnDelete},
		"policy": {Type: core.String, Destructive: core.DestructiveOnUpdate},
	}}}}
	id := core.ID{Type: "fw/chain", Name: "a"}
	decide := func(r core.Resource, o core.Observation, in plan.Input) plan.Change {
		p := fake.New(ks)
		p.Set(id, o)
		r.ID = id
		in.Resources, in.Now = []core.Resource{r}, time.Unix(0, 0)
		in.Readers = map[string]core.Reader{"fw": p}
		return plan.Decide(context.Background(), in).Changes[0]
	}
	cur := core.Observation{Availability: core.Present, Fields: core.Fields{"hook": "input", "policy": "accept", "rules": []any{"accept"}}}
	gone := core.Observation{Availability: core.Absent}
	plain := core.Observation{Availability: core.Present, Fields: core.Fields{"rules": []any{"accept"}}}
	unlimited := core.Budget{PerCycle: core.Unlimited, DestructivePerCycle: core.Unlimited, DestructivePerWindow: core.Unlimited, MaxIneffectiveApplies: core.Unlimited}
	zero := unlimited
	zero.DestructivePerCycle = 0
	budget := core.Policy{Name: "b", Select: core.Selector{All: true}, Budget: &zero}
	gate := core.Policy{Name: "g", Select: core.Selector{All: true}, Budget: &unlimited, Approval: &core.Approval{N: 1, Of: []string{"alice"}}}

	cases := []struct {
		name        string
		r           core.Resource
		o           core.Observation
		op          plan.Op
		destructive bool
	}{
		{"壊す field を変える", core.Resource{Fields: core.Fields{"policy": "drop"}}, cur, plan.Update, true},
		{"壊さない field を変える", core.Resource{Fields: core.Fields{"rules": []any{"drop"}}}, cur, plan.Update, false},
		{"壊す field を宣言して作る", core.Resource{Fields: core.Fields{"hook": "input", "policy": "drop"}}, gone, plan.Create, true},
		{"壊す field の無い作成", core.Resource{Fields: core.Fields{"policy": "drop"}}, gone, plan.Create, false},
		{"壊す field を持つものを消す", core.Resource{Ensure: core.EnsureAbsent}, cur, plan.Delete, true},
		{"壊す field の無いものを消す", core.Resource{Ensure: core.EnsureAbsent}, plain, plan.Delete, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Policy に approval が無ければ承認なしで進む（強制で承認を求めない）。
			c := decide(tc.r, tc.o, plan.Input{})
			if c.Op != tc.op || c.Destructive != tc.destructive || c.NeedsApproval || c.Action != plan.ActApply {
				t.Fatalf("approval の無いとき: %+v", c)
			}
			if tc.destructive && tc.op != plan.Delete && len(c.Classified) != 1 {
				t.Fatalf("理由が無い: %+v", c)
			}
			// budget の壊す変更に数える。
			c = decide(tc.r, tc.o, plan.Input{Policies: []core.Policy{budget}})
			if want := map[bool]plan.Action{true: plan.ActHalt, false: plan.ActApply}[tc.destructive]; c.Action != want {
				t.Fatalf("destructive_per_cycle 0: %+v", c)
			}
			// Policy に approval があれば承認まで Apply しない。揃えば Apply する。
			c = decide(tc.r, tc.o, plan.Input{Policies: []core.Policy{gate}})
			if c.Action != plan.ActPending || c.NewRequest == nil {
				t.Fatalf("approval のある Policy で承認なしで進んだ: %+v", c)
			}
			appr := map[string]record.Approval{c.Request: {Request: *c.NewRequest, Decisions: []record.Decision{{By: "alice", Decision: record.Approve, At: time.Unix(0, 0)}}}}
			if c := decide(tc.r, tc.o, plan.Input{Policies: []core.Policy{gate}, Approvals: appr}); c.Action != plan.ActApply || len(c.ApprovedBy) != 1 {
				t.Fatalf("承認のあと: %+v", c)
			}
		})
	}

	// prune も同じ（観測にある field で決める）。
	ch := plan.Change{Op: plan.Prune, Current: cur}
	if fs := plan.DestructiveFields(ch, ks.Kinds["chain"]); len(fs) != 1 || fs[0] != "hook" {
		t.Fatalf("prune: %v", fs)
	}
}
