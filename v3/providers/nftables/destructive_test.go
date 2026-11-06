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

package nftables_test

import (
	"context"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// base chain の作成・type・hook・priority・policy の変更・base chain の削除は、
// 破壊的な変更として budget に数える（§7.1、E-B3）。承認は ensure: absent と同じく
// Policy の approval に従う：無ければ承認なしで進み、あれば承認が揃うまで Apply
// しない。regular chain と rules の変更は当たらない。実カーネルは使わない（file の対象）。
func TestBaseChainDestructive(t *testing.T) {
	base := func(policy string, priority int64) core.Fields {
		return core.Fields{"type": "filter", "hook": "input", "priority": priority, "policy": policy, "rules": []any{"jump sakutei_allow"}}
	}
	absent := func(name string) core.Resource {
		r := chain(name, nil)
		r.Ensure = core.EnsureAbsent
		return r
	}
	output := chain("output", base("accept", 0))
	output.Fields["hook"] = "output"
	cases := []struct {
		name        string
		r           core.Resource
		op          plan.Op
		destructive bool
		schema      bool // Schema の FieldSpec.Destructive が理由を言う
	}{
		{"base chain の作成", output, plan.Create, true, true},
		{"policy の変更", chain("input", base("accept", 0)), plan.Update, true, true},
		{"priority の変更", chain("input", base("drop", 10)), plan.Update, true, true},
		{"hook の変更", chain("input", core.Fields{"type": "filter", "hook": "forward", "priority": int64(0), "policy": "drop", "rules": []any{"jump sakutei_allow"}}), plan.Update, true, true},
		{"type の変更", chain("input", core.Fields{"type": "route", "hook": "input", "priority": int64(0), "policy": "drop", "rules": []any{"jump sakutei_allow"}}), plan.Update, true, true},
		{"regular chain を base chain にする", chain("sakutei_allow", core.Fields{"type": "filter", "hook": "forward", "priority": int64(0), "policy": "drop", "rules": []any{"tcp dport 22 accept"}}), plan.Update, true, true},
		{"base chain の削除", absent("input"), plan.Delete, true, true},
		{"base chain の rules の変更", chain("input", core.Fields{"type": "filter", "hook": "input", "priority": int64(0), "policy": "drop", "rules": []any{"jump sakutei_allow", "accept"}}), plan.Update, false, false},
		{"regular chain の作成", chain("extra", core.Fields{"rules": []any{"accept"}}), plan.Create, false, false},
		{"regular chain の rules の変更", chain("sakutei_allow", core.Fields{"rules": []any{"tcp dport 443 accept"}}), plan.Update, false, false},
		{"regular chain の削除", absent("sakutei_allow"), plan.Delete, true, false},
	}
	now := time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC)
	unlimited := core.Budget{PerCycle: core.Unlimited, DestructivePerCycle: core.Unlimited, DestructivePerWindow: core.Unlimited, MaxIneffectiveApplies: core.Unlimited}
	zero := unlimited
	zero.DestructivePerCycle = 0
	budget := core.Policy{Name: "fw", Select: core.Selector{All: true}, Budget: &zero}
	gate := core.Policy{Name: "fw-gate", Select: core.Selector{All: true}, Budget: &unlimited, Approval: &core.Approval{N: 1, Of: []string{"alice"}}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, _ := fileProvider(t, trialRules)
			validate(t, p, c.r)
			decide := func(approvals map[string]record.Approval, pol ...core.Policy) plan.Change {
				out := plan.Decide(context.Background(), plan.Input{Resources: []core.Resource{c.r}, Policies: pol, Approvals: approvals, Now: now,
					Readers: map[string]core.Reader{"fw": p}})
				if len(out.Changes) != 1 {
					t.Fatalf("%+v", out.Changes)
				}
				return out.Changes[0]
			}
			// Policy に approval が無ければ承認なしで進む（空から組む構成が 1 回で収束する、E-J7）。
			ch := decide(nil)
			if ch.Op != c.op || ch.Destructive != c.destructive || ch.NeedsApproval || ch.Action != plan.ActApply || (len(ch.Classified) > 0) != c.schema {
				t.Fatalf("op=%s destructive=%v action=%s classified=%v: %+v", ch.Op, ch.Destructive, ch.Action, ch.Classified, ch)
			}
			// budget の破壊的な変更に数える（destructive_per_cycle: 0 で halt）。
			want := plan.ActApply
			if c.destructive {
				want = plan.ActHalt
			}
			if ch := decide(nil, budget); ch.Action != want {
				t.Fatalf("destructive_per_cycle 0: %+v", ch)
			}
			// Policy に approval があれば承認が揃うまで Apply しない。揃えば Apply する。
			ch = decide(nil, gate)
			if ch.Action != plan.ActPending || ch.NewRequest == nil {
				t.Fatalf("承認なしで進む: %+v", ch)
			}
			appr := map[string]record.Approval{ch.Request: {Request: *ch.NewRequest,
				Decisions: []record.Decision{{By: "alice", Decision: record.Approve, At: now}}}}
			if ch := decide(appr, gate); ch.Action != plan.ActApply || len(ch.ApprovedBy) != 1 {
				t.Fatalf("承認のあと: %+v", ch)
			}
		})
	}
}
