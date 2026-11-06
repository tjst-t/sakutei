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
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/cycle"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// slowSchema は settle が 30 秒の type "slow"。
var slowSchema = core.Schema{Version: schema.Version, Kinds: map[string]core.KindSchema{
	"slow": {Settle: 30 * time.Second, Fields: map[string]core.FieldSpec{"value": {Type: core.String}}},
}}

// slowChain は a → b → c と連なる "slow" の宣言。
func slowChain() []core.Resource {
	var out []core.Resource
	for _, n := range []string{"a", "b", "c"} {
		r := core.Resource{ID: rid("slow", n), Fields: core.Fields{"value": "x"}}
		if len(out) > 0 {
			r.DependsOn = []core.Dependency{{On: out[len(out)-1].ID}}
		}
		out = append(out, r)
	}
	return out
}

// 同じ cycle の再観測は 2 分まで。遅い Apply（45 秒）と settle（30 秒）は時計を進め、
// 2 つ目の wave のあとに 2 分を過ぎるので、3 つ連なる依存は 2 つまで進み、残りは次の
// cycle（回数の上限 3 には届かない）。
func TestSlowApplyReobserveTime(t *testing.T) {
	h := newHarness(t)
	h.in.Ranges = nil
	h.p = fake.New(slowSchema)
	h.in.Providers["p"] = h.p
	h.in.Resources = slowChain()
	h.p.SetDelay(fake.OpApply, 45*time.Second)
	h.p.SetSleep(func(_ context.Context, d time.Duration) error {
		h.clock.t = h.clock.t.Add(d)
		return nil
	})
	var settled []time.Duration
	h.in.Sleep = func(_ context.Context, d time.Duration) {
		settled = append(settled, d)
		h.clock.t = h.clock.t.Add(d)
	}
	r := h.run()
	if w := h.p.Writes(); len(w) != 2 || w[1].ID != rid("slow", "b") {
		t.Fatalf("1 cycle 目に Apply した: %v", w)
	}
	if len(settled) != 2 {
		t.Fatalf("settle を待った: %v", settled)
	}
	if c := find(r, rid("slow", "c")); c.Action != plan.ActWait || cli.ExitCode(r) != cli.ExitRemaining {
		t.Fatalf("%+v exit=%d", c, cli.ExitCode(r))
	}
	r = h.run()
	if len(h.p.Writes()) != 3 || cli.ExitCode(r) != cli.ExitOK {
		t.Fatalf("2 cycle 目: %v exit=%d", h.p.Writes(), cli.ExitCode(r))
	}
}

// 遅い Apply の途中で cycle の context が取り消されたら（daemon の停止）、Apply は待ちを
// 打ち切ってエラーになり、settle を待たず、下流にも進まない。現実は変わらない。
func TestSlowApplyCanceled(t *testing.T) {
	h := newHarness(t)
	h.in.Ranges = nil
	h.p = fake.New(slowSchema)
	h.in.Providers["p"] = h.p
	h.in.Resources = slowChain()
	h.p.SetDelay(fake.OpApply, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Apply に入ったら取り消す（待ちは計算機の時計のまま。1 時間は待たない）。
	entered := make(chan struct{})
	go func() {
		<-entered
		cancel()
	}()
	h.p.SetSleep(func(ctx context.Context, d time.Duration) error {
		close(entered)
		tm := time.NewTimer(d)
		defer tm.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tm.C:
			return nil
		}
	})
	var settled []time.Duration
	h.in.Sleep = func(_ context.Context, d time.Duration) { settled = append(settled, d) }
	r, err := cycle.Run(ctx, h.in)
	if err != nil {
		t.Fatal(err)
	}
	if c := find(r, rid("slow", "a")); c.Outcome != plan.OutcomeError || !strings.Contains(c.Error, context.Canceled.Error()) {
		t.Fatalf("%+v", c)
	}
	if w := h.p.Writes(); len(w) != 1 {
		t.Fatalf("Apply した: %v", w)
	}
	if len(settled) != 0 {
		t.Fatalf("settle を待った: %v", settled)
	}
	got, err := h.p.Observe(context.Background(), []core.ID{rid("slow", "a")})
	if err != nil || got[rid("slow", "a")].Availability != core.Absent {
		t.Fatalf("%+v %v", got, err)
	}
}
