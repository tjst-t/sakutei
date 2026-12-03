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
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// overrunTrace は cycle に積んだ DisruptionOverrun を "firing"・"resolved" の列にする。
func overrunTrace(r plan.Result) string {
	var out []string
	for _, e := range eventsOf(r, "DisruptionOverrun") {
		out = append(out, e.State)
	}
	return strings.Join(out, ",")
}

// overrunFiring は Record の events/state.json にある firing の DisruptionOverrun。
func overrunFiring(t *testing.T, h *harness) *core.Event {
	t.Helper()
	st, err := h.rec.EventState()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range st.Firing {
		if e.Kind == "DisruptionOverrun" {
			return &e
		}
	}
	return nil
}

// §3.7：disruption の見積もり（estimate）は、notify_before の待ちのあとに最初の書く step を
// 送り始めた時刻から数える。過ぎても走っていれば level Event DisruptionOverrun を firing に
// し（知らせるだけで止めない）、続く cycle には積み直さず、走り終われば resolved にする。
// 判定は Record の時刻と cycle の時刻だけから決まる（one-shot 実行と daemon で同じ）。
func TestDisruptionOverrun(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		sw := rid("rec", "sw1")
		h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
		p := upgrade(core.Step{Name: "upgrade", Kind: core.StepInvoke, Op: "upgrade"},
			core.Step{Name: "settle", Kind: core.StepWait, When: `observe(p/rec/{target}).zone == "ok"`})
		p.Disruption = &core.Disruption{Estimate: 15 * time.Minute, Affects: "拠点 a の外向き通信"}
		h.in.Procedures = []core.Procedure{p}
		h.p.Set(sw, present(core.Fields{"value": "v1"}))
		h.p.SetOp("rec", "upgrade", core.OpSpec{}, nil)
		// upgrade を送るのに 2 分かかる（テストの時計を進める）。cycle の時刻は cycle の
		// 始まりなので、送り始めの時刻はその cycle の時刻になる。
		h.p.SetDelay(fake.OpInvoke, 2*time.Minute)
		h.p.SetSleep(func(_ context.Context, d time.Duration) error { h.clock.t = h.clock.t.Add(d); return nil })
		var trace []string
		t0 := h.clock.t

		// cycle 1：Event Disruption を出す。まだ送らないので見積もりの起点は無い。
		r := h.run()
		if s := runOf(r, "up"); len(eventsOf(r, "Disruption")) != 1 || s.DisruptionStarted != nil || s.Overrun != nil {
			t.Fatalf("%+v", s)
		}
		trace = append(trace, overrunTrace(r))
		// cycle 2：upgrade を送り始める（起点）。
		h.clock.t = t0.Add(time.Minute)
		started := h.clock.t
		r = h.run()
		s := runOf(r, "up")
		if len(h.p.Invocations()) != 1 || s.StepName != "settle" || s.DisruptionStarted == nil || !s.DisruptionStarted.Equal(started) || s.Overrun != nil {
			t.Fatalf("%+v %v", s, h.p.Invocations())
		}
		trace = append(trace, overrunTrace(r))
		// cycle 3：送り始めて 15 分ちょうど。まだ過ぎていない。
		h.clock.t = started.Add(15 * time.Minute)
		r = h.run()
		if s := runOf(r, "up"); s.Overrun != nil || len(eventsOf(r, "DisruptionOverrun")) != 0 {
			t.Fatalf("%+v", s)
		}
		trace = append(trace, overrunTrace(r))
		// cycle 4：16 分。firing にする。止めない。
		h.clock.t = started.Add(16 * time.Minute)
		r = h.run()
		s = runOf(r, "up")
		evs := eventsOf(r, "DisruptionOverrun")
		if s.State != "running" || s.Overrun == nil || s.Overrun.Estimate != 900 || s.Overrun.Elapsed != 960 || len(evs) != 1 || evs[0].State != core.Firing {
			t.Fatalf("%+v %+v", s, evs)
		}
		if e := evs[0]; e.Scope != "procedure up p/rec/sw1" || e.Labels["role"] != "sw" || e.Values["elapsed_s"] != 960 || !strings.Contains(e.Message, "15m0s") || !strings.Contains(e.Message, "16m0s") {
			t.Fatalf("%+v", e)
		}
		var text, js bytes.Buffer
		if err := r.WriteText(&text); err != nil || !strings.Contains(text.String(), "overrun: 止まる見積もり 15m0s を過ぎても終わらない（送り始めてから 16m0s）") {
			t.Fatalf("status に overrun を出す: %v\n%s", err, text.String())
		}
		if err := r.WriteJSON(&js); err != nil || !strings.Contains(js.String(), `"overrun": {`) || !strings.Contains(js.String(), `"elapsed_s": 960`) {
			t.Fatalf("%v\n%s", err, js.String())
		}
		trace = append(trace, overrunTrace(r))
		// cycle 5：続いている。積み直さないが、firing の一覧の経過は今のもの。
		h.clock.t = started.Add(25 * time.Minute)
		r = h.run()
		if len(eventsOf(r, "DisruptionOverrun")) != 0 || runOf(r, "up").Overrun.Elapsed != 1500 {
			t.Fatalf("%+v", r.Events)
		}
		if e := overrunFiring(t, h); e == nil || e.Values["elapsed_s"] != 1500 || !strings.Contains(e.Message, "25m0s") || !e.At.Equal(started.Add(16*time.Minute)) {
			t.Fatalf("%+v", e)
		}
		trace = append(trace, overrunTrace(r))
		// cycle 6：走り終わる。resolved。
		h.p.Set(sw, present(core.Fields{"value": "v2", "zone": "ok"}))
		h.clock.t = started.Add(30 * time.Minute)
		r = h.run()
		if s := runOf(r, "up"); s.State != "done" || s.Overrun != nil || overrunTrace(r) != "resolved" || overrunFiring(t, h) != nil {
			t.Fatalf("%+v %+v", s, r.Events)
		}
		trace = append(trace, overrunTrace(r))
		// cycle 7：もう出さない。
		h.clock.t = started.Add(31 * time.Minute)
		r = h.run()
		trace = append(trace, overrunTrace(r))
		if strings.Join(trace, "|") != "|||firing||resolved|" {
			t.Fatalf("%q", trace)
		}
		return trace
	})
}

// 見積もりを過ぎたあと、step が失敗して rollback を流している間は走っているので firing の
// まま。rollback を流し終えて halt したら（走っていないので）resolved にする。
func TestDisruptionOverrunResolvedOnHalt(t *testing.T) {
	modes(t, func(t *testing.T, daemon bool) []string {
		h := newHarness(t)
		h.in.Daemon = daemon
		sw := rid("rec", "sw1")
		h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
		p := upgrade(core.Step{Name: "upgrade", Kind: core.StepInvoke, Op: "upgrade"},
			core.Step{Name: "confirm", Kind: core.StepWait, When: `observe(p/rec/{target}).zone == "ok"`, Timeout: 30 * time.Minute})
		p.Rollback = []core.Step{{Name: "revert", Kind: core.StepInvoke, Op: "revert"}, {Name: "settle", Kind: core.StepWait, For: 5 * time.Minute}}
		p.Disruption = &core.Disruption{Estimate: 15 * time.Minute, Affects: "拠点 a の外向き通信", NotifyBefore: 10 * time.Minute}
		h.in.Procedures = []core.Procedure{p}
		h.p.Set(sw, present(core.Fields{"value": "v1"}))
		h.p.SetOp("rec", "upgrade", core.OpSpec{}, nil)
		h.p.SetOp("rec", "revert", core.OpSpec{}, nil)
		var trace []string
		t0 := h.clock.t

		h.run() // Event Disruption を出す
		// notify_before の待ちの間は起点に数えない。
		h.clock.t = t0.Add(9 * time.Minute)
		if s := runOf(h.run(), "up"); s.DisruptionStarted != nil || len(h.p.Invocations()) != 0 {
			t.Fatalf("%+v", s)
		}
		h.clock.t = t0.Add(10 * time.Minute)
		started := h.clock.t
		if s := runOf(h.run(), "up"); s.DisruptionStarted == nil || !s.DisruptionStarted.Equal(started) {
			t.Fatalf("%+v", s)
		}
		h.clock.t = started.Add(20 * time.Minute)
		r := h.run()
		trace = append(trace, overrunTrace(r))
		// confirm の timeout で rollback を流す。rollback の最中は firing のまま。
		h.clock.t = started.Add(31 * time.Minute)
		r = h.run()
		s := runOf(r, "up")
		if !s.Rollback || s.State != "running" || s.Overrun == nil || len(eventsOf(r, "DisruptionOverrun")) != 0 || overrunFiring(t, h) == nil {
			t.Fatalf("%+v %+v", s, r.Events)
		}
		if s.DisruptionStarted == nil || !s.DisruptionStarted.Equal(started) {
			t.Fatalf("rollback の step は起点を変えない: %+v", s)
		}
		trace = append(trace, overrunTrace(r))
		// rollback を流し終えて halt：resolved。
		h.clock.t = started.Add(37 * time.Minute)
		r = h.run()
		if s := runOf(r, "up"); s.State != "halted" || s.Overrun != nil || overrunTrace(r) != "resolved" || overrunFiring(t, h) != nil {
			t.Fatalf("%+v %+v", s, r.Events)
		}
		trace = append(trace, overrunTrace(r))
		if strings.Join(trace, "|") != "firing||resolved" {
			t.Fatalf("%q", trace)
		}
		return trace
	})
}
