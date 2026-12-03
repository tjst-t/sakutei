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

// Package procedure は Procedure を cycle をまたいで 1 step ずつ進める（設計 §3.7）。
// 進みは Record の runs/ に置き、メモリには持たない（E-O3）。「済んだ」は観測
// （done_when）で決め、Record を失っても二度走らない（不変条件 18）。一回きりの
// 操作は送る前に送信中の記録を書き、再開のときに記録があれば二度送らず halt する
// （不変条件 16）。
//
// Run は plan（Exec が nil：何も書かず、次に何をするかを出す）と reconcile
// （Exec あり：進めて Record と監査に書く）で同じ判定をする（不変条件 30）。
package procedure

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tjst-t/sakutei/v3/approval"
	"github.com/tjst-t/sakutei/v3/condition"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/graph"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// cycle の結果の Procedure の状態（plan.RunStatus.State）。
const (
	StateStart     = "start"
	StateRunning   = "running"
	StateHalted    = "halted"
	StateDone      = "done"
	StateCancelled = "cancelled"
	// StateCleared は before_delete の Procedure が走り終わり、対象を消すのを待つ。
	StateCleared = "cleared"
)

// Input は Procedure の step の入力。
type Input struct {
	Procedures []core.Procedure
	// Resources は宣言（Procedure が受け持つ field を外す前のもの。desired.field を引く）。
	Resources []core.Resource
	Readers   map[string]core.Reader
	// Policies は今の cycle に効く Policy（intent・一時的な Policy・Procedure の step の policy）。
	Policies  []core.Policy
	Runs      []record.Run
	Approvals map[string]record.Approval
	// Changes はこの cycle の収束の判定（Procedure を起こすきっかけ：Handover）。
	Changes []plan.Change
	Now     time.Time
	// Cycle は cycle の番号（Record の marks）。run の ID に入れて、同じ時刻に同じ対象の
	// Procedure を起こし直しても ID を重ねない。
	Cycle  uint64
	Checks map[string]core.CheckFunc
	// Daemon は daemon の cycle か。one-shot 実行は critical の step を進めない（§2.2）。
	Daemon bool
	// VersionHold はバージョンをまだ受け入れていない provider → 理由。その provider の
	// 対象の Procedure を起こさず、書く step を進めない（不変条件 23）。
	VersionHold map[string]string
	// Lanes はこの cycle の allow の状態（trigger: {policy: …}、E-A9）。
	Lanes []plan.LaneStatus
	// Exec が nil なら何も書かない（plan・進めない cycle）。
	Exec *Exec
}

// Exec は Procedure を進めるときに要るもの（ロックを持つ cycle だけ）。
type Exec struct {
	Record    *record.Record
	Audit     *record.Audit
	Providers map[string]core.Provider
	Commands  []record.Command
	// Reserve は書く step の前に、該当する Policy の budget を確かめて使う（不変条件 20）。
	// 通らなければ理由を返し、その step を進めない。
	Reserve func(policies []string, destructive bool) string
	// Write は書き込みの文脈（secret backend を持つ、E-G2・E-G5）。
	Write core.WriteContext
	// UseLane は trigger: {policy: …} の Procedure を起こす前に、allow の枠を 1 使って
	// Record の marks に書く（E-A9・E-J2）。使えなければ理由を返す。
	UseLane func(policy string) string
	// Programs は step exec のコマンドの名前 → 在りか（接続設定の commands、N-T3）。
	Programs map[string]string
}

// Output は Procedure の step の結果。
type Output struct {
	Runs   []plan.RunStatus
	Halts  []plan.Halt
	Errors []string
}

// Targets は Procedure の対象の ID を名前順で返す。ID で名指しなら宣言に無くてもよい。
// select なら宣言した Resource から選ぶ。
func Targets(p core.Procedure, g *graph.Graph) []core.ID {
	if p.Target.ID != "" {
		return []core.ID{{Type: p.Target.Type, Name: p.Target.ID}}
	}
	return g.Select(core.Selection{Type: p.Target.Type, Labels: p.Target.Labels})
}

// DeleteGuard は、消す対象のうち before_delete の Procedure が走り終わっていないものに、
// その Procedure の名前を返す関数を返す（E-C3・N-C3）。before_delete の Procedure が
// 無ければ nil。走り終わった（cleared の）進みが Record にあれば消してよい。
func DeleteGuard(procs []core.Procedure, runs []record.Run) func(core.ID, map[string]string) []string {
	var bd []core.Procedure
	for _, p := range procs {
		if p.Trigger.Kind == core.TriggerBeforeDelete {
			bd = append(bd, p)
		}
	}
	if len(bd) == 0 {
		return nil
	}
	cleared := map[string]bool{}
	for _, r := range runs {
		if r.State == record.RunCleared {
			cleared[key(r.Procedure, r.Target)] = true
		}
	}
	return func(id core.ID, labels map[string]string) []string {
		var out []string
		for _, p := range bd {
			if matches(p.Target, id, labels) && !cleared[key(p.Name, id.String())] {
				out = append(out, p.Name)
			}
		}
		return out
	}
}

// matches は対象の選び方が id（ラベルは labels）に当たるか。宣言に無いもの（Range の
// 中の消すもの）は Range のラベルで選ぶ。
func matches(t core.ProcTarget, id core.ID, labels map[string]string) bool {
	if t.Type != id.Type {
		return false
	}
	if t.ID != "" {
		return t.ID == id.Name
	}
	for k, v := range t.Labels {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// Prepare は Procedure が受け持つ field（on_drift の drift_fields、E-F2・E-A5・N-A4）と、
// halt した Procedure の対象（収束でも宣言どおりに戻さない、不変条件 18・E-A9）を返す。
func Prepare(procs []core.Procedure, res []core.Resource, runs []record.Run) (map[core.ID][]string, map[core.ID]string) {
	g := graph.New(res)
	handover := map[core.ID][]string{}
	for _, p := range procs {
		if p.Trigger.Kind != core.TriggerOnDrift {
			continue
		}
		for _, id := range Targets(p, g) {
			if g.Resource(id) != nil {
				handover[id] = append(handover[id], p.Trigger.Fields...)
			}
		}
	}
	held := map[core.ID]string{}
	for _, r := range runs {
		if r.State != record.RunHalted {
			continue
		}
		if id, err := core.ParseRef(r.Target); err == nil {
			held[id] = fmt.Sprintf("Procedure %s（%s）が halt している: %s", r.Procedure, r.RunID, r.Reason)
		}
	}
	return handover, held
}

// Busy は Procedure の進みが Record にある対象（走っている・rollback の step を流している・
// halt した・before_delete で走り終わって消すのを待つ）。observe_every でも観測を間引かない
// （Procedure を進める判定が今の cycle の観測に依る、E-N2）。
func Busy(runs []record.Run) map[core.ID]bool {
	out := map[core.ID]bool{}
	for _, r := range runs {
		if id, err := core.ParseRef(r.Target); err == nil {
			out[id] = true
		}
	}
	return out
}

// Policies は Procedure の step policy が足した、Procedure の間だけ効く Policy（E-Q3・N-D4）。
func Policies(runs []record.Run) []core.Policy {
	var out []core.Policy
	for _, r := range runs {
		for _, t := range r.Policies {
			p := t.Policy()
			p.Until = time.Time{}
			out = append(out, p)
		}
	}
	return out
}

// Temporary は Procedure の step policy を一時的な Policy の一覧の形にする。
func Temporary(runs []record.Run) []plan.Temporary {
	var out []plan.Temporary
	for _, r := range runs {
		for _, t := range r.Policies {
			out = append(out, plan.Temporary{Name: t.Name, Select: t.Select.String(), Reason: t.Reason, By: t.By,
				Source: "procedure " + r.RunID})
		}
	}
	return out
}

type engine struct {
	in      Input
	g       *graph.Graph
	out     Output
	running map[string]int // Procedure → 済んでいない対象の数（concurrency）
	starts  map[string][]record.Command
	cancels map[string][]record.Command
	lanes   map[string]plan.LaneStatus
	// laneLeft は plan で、この cycle に起こす Procedure が使ったあとの allow の残り。
	laneLeft map[string]int
}

// Run は Procedure ごと・対象ごとに、起こすか・進めるか・halt するか・済んだかを決める。
// Exec があれば進めて書く。
func Run(ctx context.Context, in Input) Output {
	e := &engine{in: in, g: graph.New(in.Resources), running: map[string]int{},
		starts: map[string][]record.Command{}, cancels: map[string][]record.Command{},
		lanes: map[string]plan.LaneStatus{}, laneLeft: map[string]int{}}
	for _, l := range in.Lanes {
		e.lanes[l.Policy] = l
		e.laneLeft[l.Policy] = l.MaxCount - l.Used - l.Admitted
	}
	runs := map[string]record.Run{}
	for _, r := range in.Runs {
		runs[key(r.Procedure, r.Target)] = r
		if r.State != record.RunCleared {
			e.running[r.Procedure]++ // 消すのを待つだけの進みは concurrency に数えない
		}
	}
	if in.Exec != nil {
		e.commands(runs)
	}
	procs := map[string]bool{}
	for _, p := range in.Procedures {
		procs[p.Name] = true
		targets := e.targets(p)
		seen := map[string]bool{}
		for _, id := range targets {
			seen[id.String()] = true
			r, ok := runs[key(p.Name, id.String())]
			var rp *record.Run
			if ok {
				rp = &r
			}
			e.one(ctx, p, id, rp)
		}
		// 対象から外れた（宣言・ラベルが変わった）未完了の Procedure も進め続ける。
		for _, r := range in.Runs {
			if r.Procedure == p.Name && !seen[r.Target] {
				if id, err := core.ParseRef(r.Target); err == nil {
					r := r
					e.one(ctx, p, id, &r)
				}
			}
		}
	}
	// intent から消えた Procedure の進みは触らない（halt したまま見せる）。
	for _, r := range in.Runs {
		if procs[r.Procedure] {
			continue
		}
		if cs := e.cancels[r.RunID]; len(cs) > 0 {
			x := &run{e: e, p: core.Procedure{Name: r.Procedure}, r: &r,
				st: plan.RunStatus{Procedure: r.Procedure, Target: r.Target, RunID: r.RunID}}
			x.cancel(cs)
			e.out.Runs = append(e.out.Runs, x.st)
			continue
		}
		e.out.Runs = append(e.out.Runs, plan.RunStatus{Procedure: r.Procedure, Target: r.Target, RunID: r.RunID,
			State: StateHalted, Step: r.Step + 1, StepName: r.StepName, Reason: "Procedure が intent に無い（sakutei cancel で片づける）"})
		e.out.Halts = append(e.out.Halts, plan.Halt{Scope: scope(r.Procedure, r.Target), Reason: "Procedure が intent に無い"})
	}
	// 片づけなかった start（対象・Procedure が無い）をエラーにする。
	if in.Exec != nil {
		for _, list := range e.starts {
			for _, c := range list {
				e.audit(record.Entry{Kind: "procedure.start", Procedure: c.Procedure, By: c.By, Result: "error",
					Error: fmt.Sprintf("起こせない：Procedure %q が無いか trigger: manual でない、対象 %q が無い、または同じ対象に未完了の Procedure がある", c.Procedure, c.Target)})
				e.removeCommand(c)
			}
		}
	}
	return e.out
}

func key(proc, target string) string { return proc + "\x00" + target }

// targets は Procedure の対象。before_delete はこの cycle に消すのを待たせたものだけ。
func (e *engine) targets(p core.Procedure) []core.ID {
	if p.Trigger.Kind != core.TriggerBeforeDelete {
		return Targets(p, e.g)
	}
	var out []core.ID
	for _, c := range e.in.Changes {
		if contains(c.BeforeDelete, p.Name) {
			out = append(out, c.ID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// deletePending は対象を消す操作がまだ残っているか（消して確かめていない）。観測できない
// 対象は残っているとみる（不変条件 3）。
func (e *engine) deletePending(id core.ID) bool {
	for _, c := range e.in.Changes {
		if c.ID != id {
			continue
		}
		switch c.Op {
		case plan.Delete, plan.Prune:
			return c.Outcome != plan.OutcomeOK
		case plan.Unknown, plan.Converging, plan.Skipped:
			return true // 観測できない・観測を間引いた対象は消したと確かめていない
		}
	}
	return false
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func scope(proc, target string) string { return "procedure " + proc + " " + target }

// commands は CLI の command（start・cancel）を分ける。
func (e *engine) commands(runs map[string]record.Run) {
	for _, c := range e.in.Exec.Commands {
		switch c.Kind {
		case "start":
			e.starts[c.Procedure] = append(e.starts[c.Procedure], c)
		case "cancel":
			e.cancels[c.RunID] = append(e.cancels[c.RunID], c)
		default:
			e.audit(record.Entry{Kind: "procedure.command", By: c.By, Result: "error", Error: fmt.Sprintf("知らない command %q", c.Kind)})
			e.removeCommand(c)
		}
	}
	// 取り消す run が無い command はエラーにして片づける。
	ids := map[string]bool{}
	for _, r := range runs {
		ids[r.RunID] = true
	}
	for id, list := range e.cancels {
		if ids[id] {
			continue
		}
		for _, c := range list {
			e.audit(record.Entry{Kind: "procedure.cancel", Run: id, By: c.By, Reason: c.Reason, Result: "error", Error: "その run は無い（済んだか取り消した）"})
			e.removeCommand(c)
		}
		delete(e.cancels, id)
	}
}

func (e *engine) removeCommand(c record.Command) {
	if err := e.in.Exec.Record.RemoveCommand(c.File); err != nil {
		e.out.Errors = append(e.out.Errors, "command を片づけられない: "+err.Error())
	}
}

func (e *engine) audit(en record.Entry) bool {
	if e.in.Exec == nil {
		return true
	}
	en.At = e.in.Now
	if _, err := e.in.Exec.Audit.Append(en); err != nil {
		e.out.Errors = append(e.out.Errors, "audit に書けない: "+err.Error())
		return false
	}
	return true
}

// run は 1 つの Procedure・対象の判定の文脈。
type run struct {
	e       *engine
	p       core.Procedure
	target  core.ID
	r       *record.Run // 無ければ始まっていない
	st      plan.RunStatus
	desired core.Fields
	labels  map[string]string
	// switched は失敗して rollback の step に移った（同じ cycle に続けて進める）。
	switched bool
}

func (e *engine) one(ctx context.Context, p core.Procedure, id core.ID, r *record.Run) {
	x := &run{e: e, p: p, target: id, r: r}
	if res := e.g.Resource(id); res != nil {
		x.desired, x.labels = res.Fields, res.Labels
	} else {
		for _, c := range e.in.Changes {
			if c.ID == id {
				x.labels = c.Labels() // 宣言に無いもの（Range のラベル）
			}
		}
	}
	x.st = plan.RunStatus{Procedure: p.Name, Target: id.String(), Steps: len(p.Steps), Labels: x.labels}
	if p.Disruption != nil {
		x.st.Disruption = p.Disruption.String()
	}
	if !x.decide(ctx) {
		return
	}
	x.overrun()
	e.out.Runs = append(e.out.Runs, x.st)
}

// overrun は disruption の見積もりの起点（最初の書く step を送り始めた時刻）を status に
// 載せ、cycle の終わりに走っていて見積もりを過ぎていれば Overrun を付ける（§3.7）。
// 知らせるだけで、Procedure を止めも取り消しもしない。判定は Record の時刻と cycle の
// 時刻だけから決まる（one-shot 実行の列と daemon が同じ、不変条件 30）。
func (x *run) overrun() {
	d := x.p.Disruption
	if d == nil || x.r == nil || x.r.Disrupted == nil {
		return
	}
	at := *x.r.Disrupted
	x.st.DisruptionStarted = &at
	if !x.st.Active() {
		return // 済んだ・halt した・取り消した
	}
	if el := x.e.in.Now.Sub(at); el > d.Estimate {
		x.st.Overrun = &plan.Overrun{Estimate: int64(d.Estimate / time.Second), Elapsed: int64(el / time.Second)}
	}
}

// steps は今流している step の並び（rollback の最中なら rollback の step）。
func (x *run) steps() []core.Step {
	if x.r != nil && x.r.Rollback {
		return x.p.Rollback
	}
	return x.p.Steps
}

// decide は 1 つの Procedure・対象を進める。出すものが無ければ false。
func (x *run) decide(ctx context.Context) bool {
	e := x.e
	if x.r != nil {
		x.st.RunID, x.st.State = x.r.RunID, StateRunning
		x.st.Step, x.st.StepName = x.r.Step+1, x.r.StepName
		x.st.Rollback, x.st.Steps = x.r.Rollback, len(x.steps())
		if cs := e.cancels[x.r.RunID]; len(cs) > 0 && e.in.Exec != nil {
			return x.cancel(cs)
		}
		if x.r.State == record.RunCleared {
			x.cleared()
			return true
		}
		if x.r.State == record.RunHalted {
			if !x.resume() {
				return true
			}
		} else if x.r.Sending != nil {
			// 前の cycle が送る途中で止まった。送れたか分からないので二度送らない
			// （不変条件 16、E-A2・N-A2・E-K5）。
			steps := x.steps()
			s := steps[min(x.r.Sending.Step, len(steps)-1)]
			x.halt(fmt.Sprintf("step %s（%s）を送る途中で止まった。送れたか分からないので送り直さない", s.Name, x.r.Sending.Op), true)
			x.e.audit(record.Entry{Kind: "procedure.interrupted", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target,
				Step: s.Name, Op: x.r.Sending.Op, Result: "halted"})
			return true
		}
		x.advance(ctx)
		return true
	}
	return x.maybeStart(ctx)
}

// maybeStart は始まっていない対象を起こすかを決める。
func (x *run) maybeStart(ctx context.Context) bool {
	e := x.e
	var by string
	var cmd *record.Command
	switch x.p.Trigger.Kind {
	case core.TriggerOnDrift:
		var handover []string
		for _, c := range e.in.Changes {
			if c.ID == x.target {
				handover = c.Handover
			}
		}
		if len(handover) == 0 {
			return false
		}
		x.st.Waiting = "ずれ: " + strings.Join(handover, ", ")
	case core.TriggerManual:
		list := e.starts[x.p.Name]
		for i, c := range list {
			if c.Target == "" || c.Target == x.target.Name {
				c := c
				cmd, by = &c, c.By
				e.starts[x.p.Name] = append(list[:i:i], list[i+1:]...)
				break
			}
		}
		if cmd == nil {
			return false
		}
	case core.TriggerBeforeDelete:
		// 収束が消すのを待たせた対象だけ（e.targets）。
		x.st.Waiting = "消す前に走らせる"
	case core.TriggerPolicy:
		// allow が開いて枠が残るときだけ（下で枠を使う）。閉じている間・この Policy の組に
		// allow が無いときは対象を出さない（allow の状態は Result の lanes に出る）。
		if l, ok := e.lanes[x.p.Trigger.Policy]; !ok || !l.Open || e.laneLeft[l.Policy] < 1 {
			return false
		}
	}
	x.st.State = StateStart
	// 済んでいれば起こさない（Record を失っても二度走らない、不変条件 18、E-A9）。
	if x.p.DoneWhen != "" {
		if t, _ := x.eval(ctx, x.p.DoneWhen); t == core.TriTrue {
			if cmd != nil {
				e.audit(record.Entry{Kind: "procedure.start", Procedure: x.p.Name, Resource: x.target.String(), By: by,
					Result: "skipped", Reason: "done_when が真（済んでいる）"})
				e.removeCommand(*cmd)
			}
			if x.p.Trigger.Kind == core.TriggerBeforeDelete {
				x.clear("done_when が真なので起こさない", false)
				return true
			}
			if x.p.Trigger.Kind == core.TriggerPolicy {
				return false // 済んだ対象は枠の一覧に出さない
			}
			x.st.State, x.st.Waiting, x.st.Reason = StateDone, "", "done_when が真なので起こさない"
			return true
		}
	}
	if why := x.blocked(); why != "" {
		x.st.Waiting = why
		return true
	}
	if x.p.Precondition != "" {
		if t, note := x.eval(ctx, x.p.Precondition); t != core.TriTrue {
			x.st.Waiting = fmt.Sprintf("precondition %q が %s%s", x.p.Precondition, t, note)
			return true
		}
	}
	if e.running[x.p.Name] >= x.p.Concurrency {
		x.st.Waiting = fmt.Sprintf("concurrency %d：ほかの対象の Procedure が済むのを待つ", x.p.Concurrency)
		return true
	}
	var lane string
	if x.p.Trigger.Kind == core.TriggerPolicy {
		// allow の枠を起こす直前に使い、失敗しても戻さない（E-A9・E-J2）。
		if why := x.useLane(); why != "" {
			x.st.Waiting = why
			return true
		}
		lane = x.p.Trigger.Policy
	}
	e.running[x.p.Name]++
	if e.in.Exec == nil {
		x.st.Step, x.st.StepName = 1, x.p.Steps[0].Name
		x.st.Waiting = "起こす（step " + x.p.Steps[0].Name + " から）"
		if lane != "" {
			x.st.Waiting += "。allow " + lane + " の枠を 1 使う"
		}
		return true
	}
	x.r = &record.Run{Procedure: x.p.Name, Target: x.target.String(), RunID: runID(x.p.Name, x.target, e.in.Now, e.in.Cycle),
		StartedAt: e.in.Now, StartedBy: by, StepName: x.p.Steps[0].Name, StepStartedAt: e.in.Now, State: record.RunRunning, Lane: lane}
	x.st.State, x.st.RunID, x.st.Step, x.st.StepName, x.st.Waiting = StateRunning, x.r.RunID, 1, x.r.StepName, ""
	if !x.save() {
		return true
	}
	e.audit(record.Entry{Kind: "procedure.start", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.target.String(), By: by,
		Policies: nonEmpty(lane), Result: "ok"})
	if cmd != nil {
		e.removeCommand(*cmd)
	}
	x.advance(ctx)
	return true
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

// useLane は trigger: {policy: …} の allow の枠を 1 使う。使えなければ理由を返す。
func (x *run) useLane() string {
	e := x.e
	name := x.p.Trigger.Policy
	l := e.lanes[name]
	if e.laneLeft[name] < 1 {
		return fmt.Sprintf("allow %s の max_count %d を使い切った", name, l.MaxCount)
	}
	if e.in.Exec != nil {
		if e.in.Exec.UseLane == nil {
			return "allow の枠を使えない"
		}
		if why := e.in.Exec.UseLane(name); why != "" {
			return why
		}
	}
	e.laneLeft[name]--
	return ""
}

// laneOpen は allow の枠で起こした Procedure で、その allow が今も開いているか。開いて
// いれば書く step を通常の budget に数えない（宣言した作業、E-J2）。
func (x *run) laneOpen() bool {
	if x.r == nil || x.r.Lane == "" {
		return false
	}
	l, ok := x.e.lanes[x.r.Lane]
	return ok && l.Open
}

func runID(proc string, target core.ID, now time.Time, cycle uint64) string {
	sum := sha256.Sum256([]byte(target.String()))
	return fmt.Sprintf("%s-%s-%s-c%d", proc, hex.EncodeToString(sum[:3]), now.UTC().Format("20060102T150405Z"), cycle)
}

// blocked は対象に該当する Policy が Procedure を進めない理由（report・Record が読めない）。
// window の外・freeze は Procedure の起動と書く step にも効く（E-J3・E-J4）。
func (x *run) blocked() string {
	if why := x.e.in.VersionHold[x.target.Provider()]; why != "" {
		return why
	}
	var report []string
	for _, p := range x.e.in.Policies {
		if p.Mode == core.ModeReport && p.Select.Matches(x.target.Type, x.labels) {
			report = append(report, p.Name)
		}
	}
	if len(report) > 0 {
		return fmt.Sprintf("policy %s は report", strings.Join(report, "・"))
	}
	return ""
}

func (x *run) policies() []string {
	var out []string
	for _, p := range x.e.in.Policies {
		if p.Select.Matches(x.target.Type, x.labels) {
			out = append(out, p.Name)
		}
	}
	return out
}

// save は進みを書く。書けなければ cycle のエラーにして進めない。
func (x *run) save() bool {
	if x.e.in.Exec == nil {
		return true
	}
	if err := x.e.in.Exec.Record.WriteRun(*x.r); err != nil {
		x.e.out.Errors = append(x.e.out.Errors, fmt.Sprintf("Procedure %s の進みを書けない: %v", x.r.RunID, err))
		x.st.Error = "進みを Record に書けない: " + err.Error()
		return false
	}
	return true
}

// advance は step を進められるだけ進める。待つ step・承認・書く step の失敗で止まる。
// rollback の最中は、Procedure の timeout・done_when・invariant を見ずに rollback の
// step を流し終え、halt する（E-F2）。
func (x *run) advance(ctx context.Context) {
	e := x.e
	for i := 0; ; i++ {
		if i > len(x.p.Steps)+len(x.p.Rollback)+2 {
			return // step の数より多く回らない（念のため）
		}
		steps := x.steps()
		if x.r.Rollback {
			if x.r.Step >= len(steps) {
				x.halt(fmt.Sprintf("失敗した（%s）。on_failure の rollback を流し終えた", x.r.Failure), false)
				return
			}
		} else {
			if x.p.Timeout > 0 && !e.in.Now.Before(x.r.StartedAt.Add(x.p.Timeout)) {
				if x.fail(fmt.Sprintf("Procedure の timeout %s を過ぎた", x.p.Timeout), false) {
					continue
				}
				return
			}
			// 済んだかは観測で決める。不明は済んでいない（不変条件 18）。
			if x.p.DoneWhen != "" {
				if t, _ := x.eval(ctx, x.p.DoneWhen); t == core.TriTrue {
					x.finish("done_when が真")
					return
				}
			}
			if x.r.Step >= len(steps) {
				if x.p.DoneWhen == "" {
					x.finish("step が全部済んだ")
					return
				}
				x.st.Step, x.st.StepName = len(steps), steps[len(steps)-1].Name
				x.st.Waiting = fmt.Sprintf("done_when %q が真になるのを待つ", x.p.DoneWhen)
				return
			}
		}
		s := steps[x.r.Step]
		x.st.Step, x.st.StepName = x.r.Step+1, s.Name
		if x.p.Invariant != "" && !x.r.Rollback {
			if t, note := x.eval(ctx, x.p.Invariant); t != core.TriTrue {
				x.st.Waiting = fmt.Sprintf("invariant %q が %s%s", x.p.Invariant, t, note)
				return
			}
		}
		if s.SkipIf != "" {
			if t, _ := x.eval(ctx, s.SkipIf); t == core.TriTrue {
				if !x.next("skipped") {
					return
				}
				continue
			}
		}
		if !x.step(ctx, s) {
			if x.switched {
				x.switched = false
				continue
			}
			return
		}
	}
}

// fail は失敗を扱う。on_failure の rollback があれば rollback の step に移り（同じ cycle に
// 続けて進めるなら true）、無ければ（rollback の最中なら）halt する（E-F2）。送る途中で
// 止まった（送れたか分からない）ときは fail でなく halt にし、人が決める（不変条件 16）。
func (x *run) fail(reason string, resumable bool) bool {
	e := x.e
	if len(x.p.Rollback) == 0 || x.r.Rollback {
		x.halt(reason, resumable)
		return false
	}
	x.st.Reason = reason
	if e.in.Exec == nil {
		x.st.Rollback, x.st.Waiting = true, fmt.Sprintf("失敗する（%s）。on_failure の rollback を流す", reason)
		return false
	}
	x.r.Rollback, x.r.Failure, x.r.Sending = true, reason, nil
	x.r.Step, x.r.StepName, x.r.StepStartedAt = 0, x.p.Rollback[0].Name, e.in.Now
	x.st.Rollback, x.st.Steps, x.st.Passed = true, len(x.p.Rollback), nil
	x.st.Step, x.st.StepName, x.st.Waiting, x.st.Error = 1, x.r.StepName, "", ""
	if !x.save() {
		return false
	}
	e.audit(record.Entry{Kind: "procedure.rollback", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Reason: reason, Result: "ok"})
	x.switched = true
	return true
}

// next は今の step を済ませて次の step へ進め、書く。
func (x *run) next(result string) bool {
	steps := x.steps()
	s := steps[x.r.Step]
	x.st.Passed = append(x.st.Passed, s.Name)
	if x.e.in.Exec == nil {
		return false // plan は 1 step 先までしか見ない
	}
	x.r.Step++
	x.r.StepStartedAt = x.e.in.Now
	x.r.StepName = ""
	if x.r.Step < len(steps) {
		x.r.StepName = steps[x.r.Step].Name
	}
	if !x.save() {
		return false
	}
	x.e.audit(record.Entry{Kind: "procedure.step", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Step: s.Name, Result: result})
	return true
}

// step は step 1 つを判定し、進めたら true。
func (x *run) step(ctx context.Context, s core.Step) bool {
	e := x.e
	since := x.r.StepStartedAt
	switch s.Kind {
	case core.StepWait:
		if s.When != "" {
			t, note := x.eval(ctx, s.When)
			if t == core.TriTrue {
				return x.next("ok")
			}
			if x.timedOut(s, since) {
				return false
			}
			x.st.Waiting = fmt.Sprintf("when %q が %s%s", s.When, t, note)
			return false
		}
		if e.in.Now.Before(since.Add(s.For)) {
			x.st.Waiting = fmt.Sprintf("%s まで待つ（for %s）", since.Add(s.For).Format(time.RFC3339), s.For)
			return false
		}
		return x.next("ok")
	case core.StepManual:
		// 人の「やった」は閉じる根拠にしない。done_when で閉じる（E-A6・E-Q3）。
		if x.timedOut(s, since) {
			return false
		}
		x.st.Instruction, x.st.URL = core.Substitute(s.Instruction, x.target.Name, x.desired), s.URL
		x.st.Waiting = fmt.Sprintf("人の作業を待つ。done_when %q が真になれば閉じる", x.p.DoneWhen)
		return false
	case core.StepGate:
		return x.gate(s)
	case core.StepPolicy:
		if e.in.Exec != nil {
			t := record.TempPolicy{Name: x.p.Name + "/" + s.Name, Select: s.Policy.Select, Mode: "report",
				Reason: s.Policy.Reason, By: "procedure " + x.r.RunID, At: e.in.Now}
			if t.Reason == "" {
				t.Reason = "Procedure " + x.p.Name + " の step " + s.Name
			}
			x.r.Policies = append(x.r.Policies, t)
		}
		return x.next("ok")
	case core.StepApply, core.StepInvoke, core.StepExec:
		return x.write(ctx, s)
	}
	return false
}

// timedOut は step の timeout を過ぎたら失敗にする。rollback に移れば x.switched。
func (x *run) timedOut(s core.Step, since time.Time) bool {
	if s.Timeout > 0 && !x.e.in.Now.Before(since.Add(s.Timeout)) {
		x.fail(fmt.Sprintf("step %s の timeout %s を過ぎた", s.Name, s.Timeout), false)
		return true
	}
	return false
}

// gate は承認を待つ step（E-A5・E-L2・E-J8）。
func (x *run) gate(s core.Step) bool {
	e := x.e
	id := x.r.RunID + "-" + s.Name
	x.st.Request = id
	a, ok := e.in.Approvals[id]
	st := approval.Evaluate(a, ok, e.in.Now)
	switch st.State {
	case approval.Approved:
		if e.in.Exec != nil {
			req := a.Request
			req.State = record.RequestUsed
			if err := e.in.Exec.Record.WriteRequest(req, false); err != nil {
				// 使った印を書けなければ承認を使わない（不変条件 21）。
				e.out.Errors = append(e.out.Errors, "承認を使った印を書けない: "+err.Error())
				x.st.Waiting = "承認を使った印を Record に書けない"
				return false
			}
			e.audit(record.Entry{Kind: "approval.used", Request: id, Procedure: x.p.Name, Run: x.r.RunID, Step: s.Name, ApprovedBy: st.Approvers, Result: "ok"})
		}
		return x.next("approved")
	case approval.Rejected:
		x.fail(fmt.Sprintf("step %s の承認 %s を %s が拒否した", s.Name, id, strings.Join(st.RejectedBy, "・")), false)
		return false
	case approval.Expired:
		x.fail(fmt.Sprintf("step %s の承認 %s の期限が切れた", s.Name, id), false)
		return false
	case approval.Pending:
		x.st.Waiting = fmt.Sprintf("sakutei approve %s（%s）", id, st.Summary())
		return false
	}
	// 無い・使った（同じ step にもう一度来た）：頼む。
	x.request(id, "gate", s.Name, []record.Rule{approval.Rules("gate "+s.Name, s.Gate)}, s.Gate.Timeout, ok)
	return false
}

// request は承認の依頼を書く。
func (x *run) request(id, kind, step string, rules []record.Rule, timeout time.Duration, fresh bool) {
	e := x.e
	x.st.Request = id
	x.st.Waiting = fmt.Sprintf("承認を頼む: sakutei approve %s", id)
	if e.in.Exec == nil {
		return
	}
	subject := fmt.Sprintf("Procedure %s %s step %s", x.p.Name, x.r.Target, step)
	if d := x.p.Disruption; d != nil && kind == "gate" {
		subject += "（" + d.String() + "）" // 止める作業の見積もりと影響を承認者に見せる（E-J8）
	}
	req := record.ApprovalRequest{ID: id, Kind: kind, Subject: subject,
		Applicant: x.r.StartedBy, Rules: rules, CreatedAt: e.in.Now, State: record.RequestPending}
	if timeout > 0 {
		exp := e.in.Now.Add(timeout)
		req.Expires = &exp
	}
	if err := e.in.Exec.Record.WriteRequest(req, fresh); err != nil {
		e.out.Errors = append(e.out.Errors, "承認の依頼を書けない: "+err.Error())
		return
	}
	e.audit(record.Entry{Kind: "approval.request", Request: id, Procedure: x.p.Name, Run: x.r.RunID, Step: step, By: x.r.StartedBy, Result: "ok"})
}

// write は書く step（apply・invoke）。
func (x *run) write(ctx context.Context, s core.Step) bool {
	e := x.e
	if s.Critical && !e.in.Daemon {
		// 止まったときに見張る者がいる daemon だけが進める（§2.2、不変条件 16）。
		x.st.NeedsDaemon = true
		x.st.Waiting = fmt.Sprintf("step %s は critical。daemon だけが進める", s.Name)
		return false
	}
	if why := x.blocked(); why != "" {
		x.st.Waiting = why
		return false
	}
	var target core.ID
	var res *core.Resource
	var destructive bool
	if s.Kind == core.StepApply {
		r := *s.Apply
		r.ID.Name = core.Substitute(r.ID.Name, x.target.Name, x.desired)
		f, err := x.fields(r)
		if err != nil {
			x.fail(fmt.Sprintf("step %s の宣言: %v", s.Name, err), false)
			return false
		}
		r.Fields = f
		res, target = &r, r.ID
		// 現実を見て、宣言どおりなら Apply せずに進む。分からなければ書かない（不変条件 3）。
		ks := e.in.Readers[target.Provider()].Schema().Kinds[target.Kind()]
		c := plan.Compare(r, ks, plan.Observe(ctx, []core.ID{target}, e.in.Readers)[target])
		switch c.Op {
		case plan.None:
			return x.next("already")
		case plan.Unknown, plan.Converging:
			x.st.Waiting = fmt.Sprintf("step %s の %s が %s（%s）", s.Name, target, c.Op, c.Note)
			return false
		}
		// Schema が壊すとした field の変更も壊す変更に数える（§3.3、不変条件 9）。
		destructive = c.Op == plan.Delete || c.Replace || len(plan.DestructiveFields(c, ks)) > 0
		x.st.Waiting = fmt.Sprintf("Apply する: %s %s", c.Op, target)
		if !x.notify(s) || e.in.Exec == nil {
			return false
		}
		return x.send(ctx, s, "apply", destructive, func(w core.WriteContext) error {
			return e.in.Exec.Providers[target.Provider()].Apply(ctx, w, target, res.Fields, c.Current)
		}, target)
	}
	target = x.target
	if s.Kind == core.StepExec {
		return x.exec(ctx, s)
	}
	inv, _ := e.in.Readers[target.Provider()].(core.Invoker)
	if inv == nil {
		x.fail(fmt.Sprintf("provider %q は一回きりの操作を持たない", target.Provider()), false)
		return false
	}
	spec, ok := inv.Ops(target.Kind())[s.Op]
	if !ok {
		x.fail(fmt.Sprintf("provider %q の type %q に操作 %q が無い", target.Provider(), target.Kind(), s.Op), false)
		return false
	}
	destructive = spec.Destructive
	args := core.Fields{}
	for k, v := range s.Args {
		if str, ok := v.(string); ok {
			v = core.Substitute(str, x.target.Name, x.desired)
		}
		args[k] = v
	}
	x.st.Waiting = fmt.Sprintf("送る: %s %s", s.Op, target)
	if !x.notify(s) || e.in.Exec == nil {
		return false
	}
	pinv, _ := e.in.Exec.Providers[target.Provider()].(core.Invoker)
	return x.send(ctx, s, s.Op, destructive, func(w core.WriteContext) error {
		return pinv.Invoke(ctx, w, target, s.Op, args)
	}, target)
}

// exec は外のコマンドを 1 回動かす step（N-T3・E-T1）。何を変えるかコアには分からない
// ので、budget の壊す変更に数える。
func (x *run) exec(ctx context.Context, s core.Step) bool {
	e := x.e
	args := make([]string, len(s.CommandArgs))
	for i, a := range s.CommandArgs {
		args[i] = core.Substitute(a, x.target.Name, x.desired)
	}
	x.st.Waiting = fmt.Sprintf("動かす: %s", strings.Join(append([]string{s.Command}, args...), " "))
	if !x.notify(s) || e.in.Exec == nil {
		return false
	}
	path, ok := e.in.Exec.Programs[s.Command]
	if !ok {
		x.fail(fmt.Sprintf("step %s: コマンド %q が接続設定の commands に無い", s.Name, s.Command), false)
		return false
	}
	env := []string{"SAKUTEI_PROCEDURE=" + x.p.Name, "SAKUTEI_RUN_ID=" + x.r.RunID, "SAKUTEI_STEP=" + s.Name, "SAKUTEI_TARGET=" + x.target.String()}
	return x.send(ctx, s, "exec "+s.Command, true, func(core.WriteContext) error {
		return RunCommand(ctx, path, args, env, s.Timeout)
	}, x.target)
}

// notify は disruption を宣言した Procedure の書く step の前に、Event Disruption を出して
// notify_before だけ待つ（E-J8・E-H6・N-J8）。知らせた cycle には書かない（Event は
// cycle の終わりに積むので、書く前に届くように次の cycle から）。書いてよければ true。
func (x *run) notify(s core.Step) bool {
	e := x.e
	d := x.p.Disruption
	if d == nil || x.r == nil || x.r.Rollback {
		return true
	}
	if x.r.Notified == nil {
		x.st.Waiting = fmt.Sprintf("止める前に Event Disruption を出す（%s）", d)
		if e.in.Exec == nil {
			return false
		}
		now := e.in.Now
		x.r.Notified = &now
		if !x.save() {
			x.r.Notified = nil
			return false
		}
		e.audit(record.Entry{Kind: "procedure.disruption", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Step: s.Name,
			Reason: d.String(), Result: "ok"})
		x.st.Notice = fmt.Sprintf("%s: step %s から止める（%s）", x.r.RunID, s.Name, d)
		x.st.Waiting = fmt.Sprintf("Event Disruption を出した。%s から step %s を進める", now.Add(d.NotifyBefore).Format(time.RFC3339), s.Name)
		if d.NotifyBefore == 0 {
			x.st.Waiting = fmt.Sprintf("Event Disruption を出した。次の cycle から step %s を進める", s.Name)
		}
		return false
	}
	if at := x.r.Notified.Add(d.NotifyBefore); e.in.Now.Before(at) {
		x.st.Waiting = fmt.Sprintf("Event Disruption を出した。%s から step %s を進める（notify_before %s）", at.Format(time.RFC3339), s.Name, d.NotifyBefore)
		return false
	}
	return true
}

// send は送信中の記録を先に書いてから送る（不変条件 16）。critical でない apply は
// 冪等なので記録を書かない。allow の枠で起こした Procedure は、allow が開いている間は
// 通常の budget に数えない（E-J2）。
func (x *run) send(ctx context.Context, s core.Step, op string, destructive bool, f func(core.WriteContext) error, target core.ID) bool {
	e := x.e
	if e.in.Exec.Reserve != nil && !x.laneOpen() {
		if why := e.in.Exec.Reserve(x.policies(), destructive); why != "" {
			x.st.Waiting = why
			return false
		}
	}
	// disruption の見積もりの起点：最初に送る書く step の時刻を、送る前に書く（rollback は除く）。
	started := x.p.Disruption != nil && !x.r.Rollback && x.r.Disrupted == nil
	if started {
		now := e.in.Now
		x.r.Disrupted = &now
	}
	mark := s.Kind == core.StepInvoke || s.Kind == core.StepExec || s.Critical
	if mark {
		x.r.Sending = &record.Sending{Step: x.r.Step, Op: op, At: e.in.Now}
	}
	if (mark || started) && !x.save() {
		x.r.Sending = nil
		if started {
			x.r.Disrupted = nil
		}
		return false
	}
	err := f(e.in.Exec.Write)
	kind := "procedure." + s.Kind.String()
	en := record.Entry{Kind: kind, Procedure: x.p.Name, Run: x.r.RunID, Resource: target.String(), Step: s.Name, Op: op, Policies: x.policies()}
	switch {
	case err == nil:
		x.r.Sending = nil
		en.Result = "ok"
		e.audit(en)
		x.st.Waiting = ""
		return x.next("ok")
	case errors.Is(err, core.ErrNotSent):
		// 送れていない：記録を消して次の cycle に送り直す（E-A2）。
		x.r.Sending = nil
		x.save()
		en.Result, en.Error = "not_sent", err.Error()
		e.audit(en)
		x.st.Waiting = "送れていない（次の cycle に送り直す）: " + err.Error()
		return false
	default:
		// 送れたか分からない：二度送らず halt する（不変条件 16）。
		x.r.Sending = nil
		en.Result, en.Error = "error", err.Error()
		e.audit(en)
		x.st.Error = err.Error()
		x.fail(fmt.Sprintf("step %s が失敗した（送れたか分からない）: %v", s.Name, err), true)
		return false
	}
}

// fields は apply step の field を置き換えて正規形にする。
func (x *run) fields(r core.Resource) (core.Fields, error) {
	ks := x.e.in.Readers[r.ID.Provider()].Schema().Kinds[r.ID.Kind()]
	out := core.Fields{}
	for k, v := range r.Fields {
		if s, ok := v.(string); ok {
			v = core.Substitute(s, x.target.Name, x.desired)
		}
		n, err := core.Normalize(ks.Fields[k].Type, v)
		if err != nil {
			return nil, fmt.Errorf("field %q: %w", k, err)
		}
		out[k] = n
	}
	return out, nil
}

// halt は Procedure を halt する。resumable なら続けるための承認を頼む（送れたか分からない・
// critical の step で止まった、E-A5・E-K5）。halt した対象は収束でも戻さない（E-A9）。
func (x *run) halt(reason string, resumable bool) {
	e := x.e
	x.st.State, x.st.Reason, x.st.Waiting = StateHalted, reason, ""
	e.out.Halts = append(e.out.Halts, plan.Halt{Scope: scope(x.p.Name, x.target.String()), Reason: reason})
	if e.in.Exec == nil {
		return
	}
	x.r.State, x.r.Reason = record.RunHalted, reason
	if resumable {
		steps := x.steps()
		x.r.Resume = x.r.RunID + "-resume-" + steps[min(x.r.Step, len(steps)-1)].Name
	}
	if !x.save() {
		return
	}
	e.audit(record.Entry{Kind: "procedure.halt", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Reason: reason, Result: "halted"})
	if resumable {
		_, ok := e.in.Approvals[x.r.Resume]
		x.request(x.r.Resume, "resume", x.r.StepName, x.resumeRules(), 0, ok)
		x.st.Waiting = fmt.Sprintf("続けるなら sakutei approve %s（step %s をもう一度送る）・やめるなら sakutei cancel %s", x.r.Resume, x.r.StepName, x.r.RunID)
	}
}

// resumeRules は halt した Procedure を続ける承認の要件：Procedure の最初の gate と同じ。gate が
// 無ければ申請者でない 1 人。
func (x *run) resumeRules() []record.Rule {
	for _, s := range x.p.Steps {
		if s.Kind == core.StepGate {
			return []record.Rule{approval.Rules("resume（gate "+s.Name+" と同じ）", s.Gate)}
		}
	}
	return []record.Rule{{From: "resume", N: 1}}
}

// resume は halt した Procedure を続けるか。続けるなら true。
func (x *run) resume() bool {
	e := x.e
	x.st.State, x.st.Reason = StateHalted, x.r.Reason
	if x.r.Resume == "" {
		x.st.Waiting = fmt.Sprintf("やめるなら sakutei cancel %s", x.r.RunID)
		e.out.Halts = append(e.out.Halts, plan.Halt{Scope: scope(x.p.Name, x.target.String()), Reason: x.r.Reason})
		return false
	}
	x.st.Request = x.r.Resume
	a, ok := e.in.Approvals[x.r.Resume]
	st := approval.Evaluate(a, ok, e.in.Now)
	if st.State != approval.Approved {
		x.st.Waiting = fmt.Sprintf("続けるなら sakutei approve %s（%s）・やめるなら sakutei cancel %s", x.r.Resume, st.Summary(), x.r.RunID)
		if st.State == approval.Missing && e.in.Exec != nil {
			x.request(x.r.Resume, "resume", x.r.StepName, x.resumeRules(), 0, false)
		}
		e.out.Halts = append(e.out.Halts, plan.Halt{Scope: scope(x.p.Name, x.target.String()), Reason: x.r.Reason})
		return false
	}
	if e.in.Exec == nil {
		x.st.State, x.st.Waiting = StateRunning, "承認されたので続ける"
		return false
	}
	req := a.Request
	req.State = record.RequestUsed
	if err := e.in.Exec.Record.WriteRequest(req, false); err != nil {
		e.out.Errors = append(e.out.Errors, "承認を使った印を書けない: "+err.Error())
		e.out.Halts = append(e.out.Halts, plan.Halt{Scope: scope(x.p.Name, x.target.String()), Reason: x.r.Reason})
		return false
	}
	x.r.State, x.r.Reason, x.r.Resume, x.r.Sending = record.RunRunning, "", "", nil
	x.r.StepStartedAt = e.in.Now
	if !x.save() {
		return false
	}
	e.audit(record.Entry{Kind: "procedure.resume", Request: req.ID, Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target,
		ApprovedBy: st.Approvers, Result: "ok"})
	x.st.State, x.st.Reason = StateRunning, ""
	return true
}

// finish は Procedure が済んだ。before_delete なら対象を消すのを待つ（cleared）。
func (x *run) finish(why string) {
	if x.p.Trigger.Kind == core.TriggerBeforeDelete {
		x.clear(why, true)
		return
	}
	x.done(why)
}

// clear は before_delete の Procedure が走り終わった印を Record に書く。次の cycle から
// 収束が対象を消す（E-C3・N-C3）。running は進みが concurrency に数えてあるか。
func (x *run) clear(why string, running bool) {
	e := x.e
	x.st.State, x.st.Waiting, x.st.Reason, x.st.Cleared = StateCleared, "", why+"。対象を消すのを待つ", true
	if e.in.Exec == nil {
		return
	}
	if x.r == nil {
		x.r = &record.Run{Procedure: x.p.Name, Target: x.target.String(), RunID: runID(x.p.Name, x.target, e.in.Now, e.in.Cycle),
			StartedAt: e.in.Now, StepStartedAt: e.in.Now, Step: len(x.p.Steps)}
		x.st.RunID = x.r.RunID
	}
	x.r.State, x.r.Sending = record.RunCleared, nil
	if !x.save() {
		return
	}
	if running {
		e.running[x.p.Name]--
	}
	e.audit(record.Entry{Kind: "procedure.cleared", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Reason: why, Result: "ok"})
}

// cleared は走り終わった before_delete の Procedure の、対象を消すのを待つ cycle。消えた
// （消すのをやめた）なら済んだにして Record から消す。
func (x *run) cleared() {
	x.st.State = StateCleared
	if x.e.deletePending(x.target) {
		x.st.Reason = "走り終わった。対象を消すのを待つ"
		return
	}
	x.done("対象を消した（消すのをやめた）")
}

func (x *run) done(why string) {
	e := x.e
	x.st.State, x.st.Waiting = StateDone, ""
	x.st.Reason = why
	if e.in.Exec == nil {
		return
	}
	if err := e.in.Exec.Record.RemoveRun(x.r.Procedure, x.r.Target); err != nil {
		e.out.Errors = append(e.out.Errors, "済んだ Procedure の進みを消せない: "+err.Error())
		return
	}
	if x.r.State != record.RunCleared {
		e.running[x.p.Name]--
	}
	e.audit(record.Entry{Kind: "procedure.done", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, Reason: why, Result: "ok"})
}

func (x *run) cancel(cs []record.Command) bool {
	e := x.e
	if err := e.in.Exec.Record.RemoveRun(x.r.Procedure, x.r.Target); err != nil {
		e.out.Errors = append(e.out.Errors, "取り消した Procedure の進みを消せない: "+err.Error())
		return true
	}
	if x.r.State != record.RunCleared {
		e.running[x.p.Name]--
	}
	for _, c := range cs {
		e.audit(record.Entry{Kind: "procedure.cancel", Procedure: x.p.Name, Run: x.r.RunID, Resource: x.r.Target, By: c.By, Reason: c.Reason, Result: "ok"})
		e.removeCommand(c)
	}
	delete(e.cancels, x.r.RunID)
	x.st.State, x.st.Reason = StateCancelled, cs[0].Reason
	return true
}

// eval は式を対象に合わせて読み、今の観測で評価する（plan と reconcile で同じ、
// E-J9）。参照する対象をこのとき観測する（cycle をまたいで持ち越さない、不変条件 1）。
func (x *run) eval(ctx context.Context, src string) (core.Tri, string) {
	c, err := condition.Parse(core.Substitute(src, x.target.Name, x.desired))
	if err != nil {
		return core.TriUnknown, "（" + err.Error() + "）"
	}
	refs := c.Refs(x.e.g.Select)
	obs := plan.Observe(ctx, refs, x.e.in.Readers)
	env := &env{obs: obs, g: x.e.g, desired: x.desired, checks: map[string]core.Tri{}}
	var notes []string
	for _, name := range c.Checks() {
		f, ok := x.e.in.Checks[name]
		if !ok {
			env.checks[name] = core.TriUnknown
			continue
		}
		t, why := f(ctx, env)
		env.checks[name] = t
		if why != "" {
			notes = append(notes, fmt.Sprintf("check(%s): %s", name, why))
		}
	}
	note := ""
	if len(notes) > 0 {
		sort.Strings(notes)
		note = "（" + strings.Join(notes, "・") + "）"
	}
	return c.Eval(env), note
}

type env struct {
	obs     map[core.ID]core.Observation
	g       *graph.Graph
	desired core.Fields
	checks  map[string]core.Tri
}

func (e *env) Observation(id core.ID) (core.Observation, bool) {
	o, ok := e.obs[id]
	return o, ok
}

func (e *env) Select(s core.Selection) []core.ID { return e.g.Select(s) }
func (e *env) Desired() core.Fields              { return e.desired }
func (e *env) Check(name string) core.Tri        { return e.checks[name] }
