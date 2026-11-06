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
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// TestFieldDestructiveBudgetAndPolicyApproval は Schema が壊すとした field
// （FieldSpec.Destructive）を変える変更を、budget の壊す変更と window に数える
// （§3.3、不変条件 9）。承認は ensure: absent と同じく Policy の approval に従う：
// approval が無ければ 1 cycle で Apply し（E-J7）、あれば承認が揃うまで Apply しない
// （不変条件 21）。壊さない field の変更は壊す変更に数えない。
func TestFieldDestructiveBudgetAndPolicyApproval(t *testing.T) {
	h := newHarness(t)
	h.p = fake.New(core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"chain": {Fields: map[string]core.FieldSpec{
		"rules":  {Type: core.List},
		"policy": {Type: core.String, Destructive: core.DestructiveOnUpdate},
	}}}})
	h.in.Providers = map[string]core.Provider{"p": h.p}
	h.in.Ranges = nil
	h.in.Policies = []core.Policy{{Name: "default", Select: core.Selector{All: true},
		Budget: &core.Budget{PerCycle: core.Unlimited, DestructivePerCycle: 1, DestructivePerWindow: 5, Window: 24 * time.Hour}}}
	id := rid("chain", "input")
	h.p.Set(id, present(core.Fields{"policy": "accept", "rules": []any{"accept"}}))

	// 壊さない field（rules）は壊す変更に数えない。
	h.in.Resources = []core.Resource{{ID: id, Fields: core.Fields{"policy": "accept", "rules": []any{"drop"}}}}
	r := h.run()
	if c := find(r, id); c.Destructive || c.Outcome != plan.OutcomeOK || len(h.p.Writes()) != 1 || r.Budgets[0].Destructive != 0 {
		t.Fatalf("壊さない field: %+v %+v", c, r.Budgets)
	}

	// 壊す field（policy）：approval の無い Policy なら承認なしで 1 cycle で Apply し、
	// 壊す変更と window に数える。
	h.in.Resources[0].Fields["policy"] = "drop"
	r = h.run()
	if c := find(r, id); !c.Destructive || c.NeedsApproval || c.Request != "" || c.Outcome != plan.OutcomeOK || len(h.p.Writes()) != 2 || r.Budgets[0].Destructive != 1 {
		t.Fatalf("approval の無い Policy: %+v %+v", c, r.Budgets)
	}
	if m, _ := h.rec.Marks(); m.BudgetWindows["default"].Destructive != 1 {
		t.Fatalf("window に数えない: %+v", m.BudgetWindows)
	}

	// approval のある Policy なら、承認が揃うまで Apply しない。
	h.in.Policies[0].Approval = &core.Approval{N: 1, Of: []string{"alice"}}
	h.in.Resources[0].Fields["policy"] = "accept"
	r = h.run()
	c := find(r, id)
	if !c.Destructive || c.Action != plan.ActPending || c.Request == "" || len(h.p.Writes()) != 2 {
		t.Fatalf("承認なしで進んだ: %+v %v", c, h.p.Writes())
	}
	if a, ok, _ := record.ReadApproval(h.rec.Dir(), c.Request); !ok || a.Request.Kind != "change" {
		t.Fatalf("依頼が無い: %+v %v", a, ok)
	}
	r = h.run()
	if len(h.p.Writes()) != 2 || find(r, id).Action != plan.ActPending {
		t.Fatalf("承認なしで進んだ: %v", h.p.Writes())
	}
	if err := record.WriteDecision(h.rec.Dir(), c.Request, record.Decision{By: "alice", Decision: record.Approve, At: h.clock.t}); err != nil {
		t.Fatal(err)
	}
	r = h.run()
	if c := find(r, id); c.Outcome != plan.OutcomeOK || len(h.p.Writes()) != 3 || r.Budgets[0].Destructive != 1 {
		t.Fatalf("承認のあと: %+v %+v", c, r.Budgets)
	}
	if m, _ := h.rec.Marks(); m.BudgetWindows["default"].Destructive != 2 {
		t.Fatalf("window に数えない: %+v", m.BudgetWindows)
	}
}
