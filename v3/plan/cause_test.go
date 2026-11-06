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

// TestDecideCause は変更に原因（宣言・外部入力・ずれ）を付ける（§2.1 Phase 4、E-J13）。
// Expand の出力が変わらなければずれ、変わって intent のファイルも変わったなら宣言、
// intent のファイルが同じなら外部入力。前の cycle に残った変更は、宣言が同じなら前の
// 原因のまま。
func TestDecideCause(t *testing.T) {
	ks := core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"record": {Fields: map[string]core.FieldSpec{"value": {Type: core.String}}}}}
	a, b := core.ID{Type: "dns/record", Name: "a"}, core.ID{Type: "dns/record", Name: "b"}
	p := fake.New(ks)
	p.Set(a, core.Observation{Availability: core.Present, Fields: core.Fields{"value": "x"}})
	p.Set(b, core.Observation{Availability: core.Present, Fields: core.Fields{"value": "x"}})
	res := []core.Resource{{ID: a, Fields: core.Fields{"value": "y"}}, {ID: b, Fields: core.Fields{"value": "y"}}}
	h := record.Hashes{Intent: "i1", Inputs: "n1", Output: "o1"}
	decide := func(now record.Hashes, marks record.Marks) map[string]plan.Cause {
		out := plan.Decide(context.Background(), plan.Input{Resources: res, Now: time.Unix(0, 0), Marks: marks, Hashes: now,
			Readers: map[string]core.Reader{"dns": p}})
		got := map[string]plan.Cause{}
		for _, c := range out.Changes {
			got[c.Resource] = c.Cause
		}
		return got
	}
	all := func(want plan.Cause, got map[string]plan.Cause) {
		t.Helper()
		if got["dns/record/a"] != want || got["dns/record/b"] != want {
			t.Fatalf("want %s: %v", want, got)
		}
	}

	all(plan.CauseIntent, decide(h, record.Marks{})) // 前の cycle のハッシュが無い
	all(plan.CauseDrift, decide(h, record.Marks{Hashes: &h}))
	all(plan.CauseIntent, decide(record.Hashes{Intent: "i2", Inputs: "n1", Output: "o2"}, record.Marks{Hashes: &h}))
	all(plan.CauseInput, decide(record.Hashes{Intent: "i1", Inputs: "n2", Output: "o2"}, record.Marks{Hashes: &h}))
	// intent のファイルが変わっても出力が同じ（コメントだけ）ならずれ。
	all(plan.CauseDrift, decide(record.Hashes{Intent: "i2", Inputs: "n1", Output: "o1"}, record.Marks{Hashes: &h}))
	if got := decide(record.Hashes{}, record.Marks{Hashes: &h}); got["dns/record/a"] != "" {
		t.Fatalf("ハッシュを知らない cycle に原因を付けた: %v", got)
	}

	// 前の cycle に残った a（宣言は同じ）は前の原因のまま。b は宣言が変わったので
	// 数え直す（ここでは出力が同じなのでずれ）。
	marks := record.Marks{Hashes: &h, Causes: map[string]record.CauseMark{
		"dns/record/a": {Cause: "input", Desired: plan.DesiredHash(res[0])},
		"dns/record/b": {Cause: "input", Desired: "sha256:前の宣言"},
	}}
	got := decide(h, marks)
	if got["dns/record/a"] != plan.CauseInput || got["dns/record/b"] != plan.CauseDrift {
		t.Fatalf("%v", got)
	}

	// 残った変更と、観測できなかった宣言の前の原因を次の cycle に渡す。宣言どおりに
	// なったものは渡さない。
	r := plan.Result{Changes: []plan.Change{
		{Resource: "dns/record/a", Op: plan.Update, Cause: plan.CauseIntent, DesiredHash: "h-a"},
		{Resource: "dns/record/b", Op: plan.Update, Cause: plan.CauseDrift, Outcome: plan.OutcomeOK, After: plan.None},
		{Resource: "dns/record/c", Op: plan.Unknown, DesiredHash: "h-c"},
		{Resource: "dns/record/d", Op: plan.Update, Cause: plan.CauseInput, Outcome: plan.OutcomeError, DesiredHash: "h-d"},
	}}
	next := plan.NextCauses(r, record.Marks{Causes: map[string]record.CauseMark{"dns/record/c": {Cause: "drift", Desired: "h-c"}}})
	want := map[string]record.CauseMark{
		"dns/record/a": {Cause: "intent", Desired: "h-a"},
		"dns/record/c": {Cause: "drift", Desired: "h-c"},
		"dns/record/d": {Cause: "input", Desired: "h-d"},
	}
	if len(next) != len(want) {
		t.Fatalf("%v", next)
	}
	for k, v := range want {
		if next[k] != v {
			t.Fatalf("%s: %v", k, next)
		}
	}
}
