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

package fake_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// state のファイルの偽の provider は、Apply・Delete でファイルを書き換え、
// Observe・List は毎回ファイルを読み直す（観測を持ち越さない）。
func TestModuleStateFile(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	p, err := fake.Module(map[string]any{
		"state": state,
		"kinds": map[string]any{"record": map[string]any{"fields": map[string]any{"value": "string"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	a := core.ID{Type: "dns/record", Name: "www-a"}
	b := core.ID{Type: "dns/record", Name: "mail"}
	got, err := p.Observe(ctx, []core.ID{a})
	if err != nil || got[a].Availability != core.Absent {
		t.Fatalf("%+v %v", got, err)
	}
	if err := p.Apply(ctx, core.WriteContext{}, a, core.Fields{"value": "x"}, got[a]); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(ctx, core.WriteContext{}, b, core.Fields{"value": "y"}, core.Observation{}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(state)
	if !strings.Contains(string(data), `"dns/record/www-a"`) {
		t.Fatalf("%s", data)
	}
	l, err := p.List(ctx, core.Range{Provider: "dns", Args: map[string]string{"prefix": "www"}})
	if err != nil || !l.Complete || len(l.IDs) != 1 || l.IDs[0] != a {
		t.Fatalf("%+v %v", l, err)
	}
	if err := p.Delete(ctx, core.WriteContext{}, a, core.Observation{}); err != nil {
		t.Fatal(err)
	}
	// ファイルを外から書き換えると、次の Observe がそれを読む。
	if err := os.WriteFile(state, []byte(`{"dns/record/mail": {"availability": "converging", "note": "作業中"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = p.Observe(ctx, []core.ID{a, b})
	if err != nil || got[a].Availability != core.Absent || got[b].Availability != core.Converging {
		t.Fatalf("%+v %v", got, err)
	}
	if c := p.(*fake.Provider).Calls(); c != (fake.Calls{Observe: 2, Apply: 2, Delete: 1, List: 1}) {
		t.Fatalf("%+v", c)
	}
	if err := os.WriteFile(state, []byte(`{`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Observe(ctx, []core.ID{a}); err == nil {
		t.Fatal("壊れた state で失敗しなかった")
	}
}

func TestModuleRejectsSettings(t *testing.T) {
	for _, s := range []map[string]any{
		{"stat": "x"},
		{"state": 1},
		{"kinds": map[string]any{"r": map[string]any{"fields": map[string]any{"v": "decimal"}}}},
		{"kinds": map[string]any{"r": map[string]any{"fields": map[string]any{"v": map[string]any{"type": "string", "ident": true}}}}},
		{"kinds": map[string]any{"r": map[string]any{"observe": true}}},
	} {
		if _, err := fake.Module(s); err == nil {
			t.Errorf("%v: reject しなかった", s)
		}
	}
}

// Range の scope は現実のラベルがちょうどそれのものを選ぶ（v2 の scope の書き直し）。
// state のファイルのラベルは Apply・Delete のあとも残る。
func TestScopeRanges(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(state, []byte(`{
  "fake/resource/hpc-head": {"availability": "present", "fields": {"name": "hpc-head"}, "labels": {"pool": "hpc"}},
  "fake/resource/node-1": {"availability": "present", "fields": {"name": "node-1"}, "labels": {"pool": "hpc", "slot": "1"}},
  "fake/resource/other": {"availability": "present", "fields": {"name": "other"}}
}`), 0o644)
	p, err := fake.Module(map[string]any{"state": state, "kinds": map[string]any{"resource": map[string]any{"fields": map[string]any{"name": "string"}}}})
	if err != nil {
		t.Fatal(err)
	}
	list := func(scope string) []core.ID {
		l, err := p.List(context.Background(), core.Range{Provider: "fake", Args: map[string]string{"scope": scope}})
		if err != nil {
			t.Fatal(err)
		}
		return l.IDs
	}
	if ids := list("pool=hpc"); len(ids) != 1 || ids[0].Name != "hpc-head" {
		t.Fatalf("%v", ids)
	}
	if ids := list("pool=hpc,slot=1"); len(ids) != 1 || ids[0].Name != "node-1" {
		t.Fatalf("%v", ids)
	}
	head := core.ID{Type: "fake/resource", Name: "hpc-head"}
	if err := p.Apply(context.Background(), core.WriteContext{}, head, core.Fields{"name": "x"}, core.Observation{}); err != nil {
		t.Fatal(err)
	}
	if ids := list("pool=hpc"); len(ids) != 1 {
		t.Fatalf("Apply がラベルを落とした: %v", ids)
	}
	v := p.(core.Validator)
	ranges := []core.Range{{Provider: "fake", Args: map[string]string{"scope": "pool=hpc"}}, {Provider: "fake", Args: map[string]string{"scope": "pool=hpc"}}}
	diags := v.Validate([]core.Resource{{ID: head, Labels: map[string]string{"pool": "hpc", "slot": "9"}}}, ranges)
	msgs := ""
	for _, d := range diags {
		msgs += d.Message + "\n"
	}
	if !strings.Contains(msgs, "重なる") || !strings.Contains(msgs, "どの Range にも入らない") {
		t.Fatalf("%s", msgs)
	}
}

// 遅さの待ちは context の取り消しで打ち切り、何も変えずに ctx.Err() を返す。
// 呼ばれた回数・記録は待つ前に数える。
func TestDelayCanceled(t *testing.T) {
	p := fake.New(core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"record": {Fields: map[string]core.FieldSpec{"value": {Type: core.String}}}}})
	id := core.ID{Type: "dns/record", Name: "www"}
	p.SetOp("record", "flush", core.OpSpec{}, core.Fields{"value": "flushed"})
	for _, op := range []fake.Op{fake.OpObserve, fake.OpApply, fake.OpDelete, fake.OpList, fake.OpInvoke, fake.OpPrepare} {
		p.SetDelay(op, time.Hour)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.Observe(ctx, []core.ID{id}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Observe: %v", err)
	}
	if err := p.Apply(ctx, core.WriteContext{}, id, core.Fields{"value": "x"}, core.Observation{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Apply: %v", err)
	}
	if err := p.Delete(ctx, core.WriteContext{}, id, core.Observation{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := p.List(ctx, core.Range{Provider: "dns"}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("List: %v", err)
	}
	if err := p.Invoke(ctx, core.WriteContext{}, id, "flush", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Invoke: %v", err)
	}
	if _, err := p.Prepare(ctx, core.WriteContext{}, []core.Change{{ID: id, Desired: core.Fields{"value": "x"}}}, core.TxnOptions{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Prepare: %v", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("待ちを打ち切らなかった（%v）", d)
	}
	if c := p.Calls(); c != (fake.Calls{Observe: 1, Apply: 1, Delete: 1, List: 1, Invoke: 1}) {
		t.Fatalf("%+v", c)
	}
	if w := p.Writes(); len(w) != 2 || w[0].Op != "apply" || w[1].Op != "delete" {
		t.Fatalf("%+v", w)
	}
	if len(p.Txns()) != 0 {
		t.Fatalf("Prepare した: %+v", p.Txns())
	}
	// 何も変えていない。
	for _, op := range []fake.Op{fake.OpObserve, fake.OpApply, fake.OpDelete, fake.OpList, fake.OpInvoke, fake.OpPrepare} {
		p.SetDelay(op, 0)
	}
	got, err := p.Observe(context.Background(), []core.ID{id})
	if err != nil || got[id].Availability != core.Absent {
		t.Fatalf("%+v %v", got, err)
	}
}

// 遅さは計算機の時計で待ってから答える。
func TestDelayWaits(t *testing.T) {
	p := fake.New(core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"record": {Fields: map[string]core.FieldSpec{"value": {Type: core.String}}}}})
	id := core.ID{Type: "dns/record", Name: "www"}
	p.SetDelay(fake.OpApply, 20*time.Millisecond)
	start := time.Now()
	if err := p.Apply(context.Background(), core.WriteContext{}, id, core.Fields{"value": "x"}, core.Observation{}); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 20*time.Millisecond {
		t.Fatalf("待たなかった（%v）", d)
	}
	got, err := p.Observe(context.Background(), []core.ID{id})
	if err != nil || got[id].Fields["value"] != "x" {
		t.Fatalf("%+v %v", got, err)
	}
}

// SetSleep で待ち方を差し替えると、計算機の時計で待たずに長さだけ受け取る。
// 差し替えた待ちのエラーはそのまま返り、何も変えない。
func TestDelaySleep(t *testing.T) {
	p := fake.New(core.Schema{Version: "fake/1", Kinds: map[string]core.KindSchema{"record": {Fields: map[string]core.FieldSpec{"value": {Type: core.String}}}}})
	id := core.ID{Type: "dns/record", Name: "www"}
	var slept []time.Duration
	var fail error
	p.SetSleep(func(_ context.Context, d time.Duration) error {
		slept = append(slept, d)
		return fail
	})
	p.SetDelay(fake.OpObserve, time.Minute)
	p.SetDelay(fake.OpApply, time.Hour)
	if err := p.Apply(context.Background(), core.WriteContext{}, id, core.Fields{"value": "x"}, core.Observation{}); err != nil {
		t.Fatal(err)
	}
	fail = context.Canceled
	if err := p.Apply(context.Background(), core.WriteContext{}, id, core.Fields{"value": "y"}, core.Observation{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	fail = nil
	got, err := p.Observe(context.Background(), []core.ID{id})
	if err != nil || got[id].Fields["value"] != "x" {
		t.Fatalf("%+v %v", got, err)
	}
	if len(slept) != 3 || slept[0] != time.Hour || slept[1] != time.Hour || slept[2] != time.Minute {
		t.Fatalf("待った: %v", slept)
	}
}
