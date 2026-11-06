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

// Package expand は intent から Resource・Range などを作る純粋な変換のインターフェース（設計 §3.8）。
// コアは変換の中身を知らない。intent をそのまま読む Passthrough のあとに、intent の
// expand: に書いた順に Expand を呼び、出力を足していく（Run）。Expand は Go で
// 組み込むもの（cli.WithExpander）と、外のコマンド（Exec）がある。
package expand

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/intent"
)

// ExternalInput は外部入力 1 つ（§3.8、E-K3・E-K4・N-K3・N-S4）。Reachable が
// false なら、Expand はそれに依る宣言を作らず、Uncertain の診断で「宣言が欠けて
// いるかもしれない」と言う（空の desired で消さない）。
type ExternalInput struct {
	Data      any    `json:"data,omitempty"`
	Reachable bool   `json:"reachable"`
	Note      string `json:"note,omitempty"` // 届かない・欠けている理由
}

// Input は Expand に渡すもの。同じ Input に同じ出力を返す（N-P5・不変条件 26）。
// secret の値・世代と採番の値は渡さない（コアが Expand のあとで差し込む）。
type Input struct {
	Intent []intent.Document
	Inputs map[string]ExternalInput
	// Now は cycle の開始時刻を、Expand が NowRound で選んだ単位（時か日）に UTC で
	// 切り捨てたもの（期限つきの宣言を落とす、N-B8・N-R1）。時刻を読まない Expand には
	// 零値。同じ cycle の Expand は同じ時刻から丸めた値を受け取る。
	Now time.Time
	// Prior はそれより前（intent をそのまま読んだものと、前の Expand）の出力。
	// 読むだけ（compatibility table の照合などが使う、E-A7）。
	Prior Output
}

// Output は Expand の結果。Run は前の出力にこれを足す。Diagnostics の Reject は
// 読み込み時にエラーにし（E-B5・E-A7・N-B7）、Warn は通知し（E-B5）、Uncertain は
// その宣言を Unknown にする（E-G4・E-K3）。
type Output struct {
	Resources   []core.Resource
	Ranges      []core.Range
	Policies    []core.Policy
	PolicySets  []core.PolicySet // daemon ごとに使う Policy の組（§3.6）
	Procedures  []core.Procedure
	Cycles      []core.CycleSettings // intent の cycle:。2 つ以上は読み込み時にエラーにする
	Pools       []core.Pool          // 採番のプール（N-B13）
	Allocations []core.Allocation    // 採番のファイル（intent の allocations/、N-B13）
	// DependsOn は前の出力の宣言に足す依存（宣言の ID → 依存）。compatibility table が
	// 途中の組み合わせを辺の Condition で止める（E-A7）。宣言に無い ID は reject する。
	DependsOn   map[core.ID][]core.Dependency
	Diagnostics []core.Diagnostic
}

// add は o に x を足す。
func (o *Output) add(x Output) {
	o.Resources = append(o.Resources, x.Resources...)
	o.Ranges = append(o.Ranges, x.Ranges...)
	o.Policies = append(o.Policies, x.Policies...)
	o.PolicySets = append(o.PolicySets, x.PolicySets...)
	o.Procedures = append(o.Procedures, x.Procedures...)
	o.Cycles = append(o.Cycles, x.Cycles...)
	o.Pools = append(o.Pools, x.Pools...)
	o.Allocations = append(o.Allocations, x.Allocations...)
	o.Diagnostics = append(o.Diagnostics, x.Diagnostics...)
	if len(x.DependsOn) == 0 {
		return
	}
	at := make(map[core.ID]int, len(o.Resources))
	for i, r := range o.Resources {
		at[r.ID] = i
	}
	ids := make([]core.ID, 0, len(x.DependsOn))
	for id := range x.DependsOn {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	for _, id := range ids {
		i, ok := at[id]
		if !ok {
			o.Diagnostics = append(o.Diagnostics, reject(core.Origin{}, id.String(), "Expand が宣言に無い %s に依存を足そうとした", id))
			continue
		}
		r := o.Resources[i]
		r.DependsOn = append(append([]core.Dependency(nil), r.DependsOn...), x.DependsOn[id]...)
		o.Resources[i] = r
	}
}

// Expander は intent と外部入力から宣言を作る（E-A11・N-A14・N-E7・N-B15）。
// 同じ入力に同じ出力を返す（N-P5・不変条件 26）。乱数・外への問い合わせを使わず、
// 時刻は Input.Now（NowReader の Expand だけ）だけを読む。返すのは足す分だけ（Prior を返し直さない。前の宣言を変えるのは依存を
// 足す DependsOn だけ）。
type Expander interface {
	// Keys は intent の最上位で、この Expand が読む field（network_policy: など）。
	// Passthrough はこれを読まず、reject もしない。
	Keys() []string
	Expand(ctx context.Context, in Input) (Output, error)
}

// Round は Expand に渡す時刻の丸めの単位（§3.8 の Now）。
type Round string

// 時刻の丸めの単位。
const (
	RoundHour Round = "hour" // 時に切り捨てる
	RoundDay  Round = "day"  // 日（UTC の 0 時）に切り捨てる
)

// Valid は知っている単位か。
func (r Round) Valid() bool { return r == RoundHour || r == RoundDay }

// Of は t を UTC でこの単位に切り捨てる。単位が無い・知らないなら零値。
func (r Round) Of(t time.Time) time.Time {
	switch r {
	case RoundHour:
		return t.UTC().Truncate(time.Hour)
	case RoundDay:
		return t.UTC().Truncate(24 * time.Hour)
	}
	return time.Time{}
}

// NowReader は時刻を読む Expand（期限つきの宣言を落とすなど、N-B8・N-R1）。これを
// 持つ Expand だけが Input.Now を受け取る。丸めるので、出力が変わるのは多くて単位ごとに
// 1 回（intent の revision もそのときだけ変わる）。空を返せば時刻を受け取らない。
type NowReader interface {
	NowRound() Round
}

// Passthrough は intent に書いた最上位の field をそのまま読む。Claimed は Expand の
// モジュールが読む field。
type Passthrough struct {
	Claimed []string
}

// Expand は文書の順に読み、診断も文書の順に返す。
func (p Passthrough) Expand(_ context.Context, in Input) (Output, error) {
	var out Output
	for _, doc := range in.Intent {
		d, diags := intent.Decode(doc, p.Claimed...)
		out.Resources = append(out.Resources, d.Resources...)
		out.Ranges = append(out.Ranges, d.Ranges...)
		out.Policies = append(out.Policies, d.Policies...)
		out.PolicySets = append(out.PolicySets, d.PolicySets...)
		out.Procedures = append(out.Procedures, d.Procedures...)
		if d.Cycle != nil {
			out.Cycles = append(out.Cycles, *d.Cycle)
		}
		out.Pools = append(out.Pools, d.Pools...)
		out.Allocations = append(out.Allocations, d.Allocations...)
		out.Diagnostics = append(out.Diagnostics, diags...)
	}
	return out, nil
}

// Keys は Passthrough が読む field。
func (Passthrough) Keys() []string { return intent.TopKeys }

// Run は Passthrough と、intent の expand: に書いた順の Expand を呼び、出力を
// 足していく（§2.1 の Stage 2）。now は cycle の開始時刻で、NowReader の Expand に
// 丸めて渡す。gos は Go で組み込んだ Expand、execs は接続設定の expanders（名前 →
// コマンドのパス）。名前の無い Expand・同じ field を 2 つの Expand が読む宣言・知らない
// 丸めの単位は Reject の診断にして、Expand を呼ばずに返す。
func Run(ctx context.Context, docs []intent.Document, inputs map[string]ExternalInput, now time.Time, gos map[string]Expander, execs map[string]string) (Output, error) {
	steps := intent.ScanExpand(docs)
	var chain []Expander
	var claimed []string
	owner := map[string]string{}
	for _, k := range intent.TopKeys {
		owner[k] = "intent"
	}
	var diags []core.Diagnostic
	for _, s := range steps {
		kind, name := s.Module()
		var ex Expander
		var keys []string
		switch kind {
		case "go":
			ex = gos[name]
			if ex == nil {
				diags = append(diags, reject(s.Origin, "expand", "Go の Expand %q が組み込まれていない（組み込まれているもの: %s）", name, names(gos)))
				continue
			}
			keys = ex.Keys()
		case "exec":
			path, ok := execs[name]
			if !ok {
				diags = append(diags, reject(s.Origin, "expand", "外の Expand %q が接続設定の expanders に無い", name))
				continue
			}
			ex = &Exec{Name: name, Path: path, Claimed: s.Keys, Now: Round(s.Now)}
			keys = s.Keys
		}
		if nr, ok := ex.(NowReader); ok {
			if r := nr.NowRound(); r != "" && !r.Valid() {
				diags = append(diags, reject(s.Origin, "expand", "%s が知らない時刻の丸め %q を返した（hour か day）", s.Kind, r))
			}
		}
		for _, k := range keys {
			if o, dup := owner[k]; dup {
				diags = append(diags, reject(s.Origin, "expand", "intent の field %q を %s と %s の 2 つが読む", k, o, s.Kind))
				continue
			}
			owner[k] = s.Kind
			claimed = append(claimed, k)
		}
		chain = append(chain, ex)
	}
	out, err := Passthrough{Claimed: claimed}.Expand(ctx, Input{Intent: docs, Inputs: inputs})
	if err != nil {
		return Output{}, err
	}
	if len(diags) > 0 {
		out.Diagnostics = append(out.Diagnostics, diags...)
		return out, nil
	}
	for i, ex := range chain {
		in := Input{Intent: docs, Inputs: inputs, Prior: out}
		if nr, ok := ex.(NowReader); ok {
			in.Now = nr.NowRound().Of(now)
		}
		got, err := ex.Expand(ctx, in)
		if err != nil {
			return Output{}, fmt.Errorf("%s: %w", steps[i].Kind, err)
		}
		out.add(got)
	}
	return out, nil
}

// Sections は文書の最上位の field key の値を、文書の順に集める（Expand のモジュールが
// 自分の field を読む）。
func Sections(docs []intent.Document, key string) []Section {
	var out []Section
	for _, d := range docs {
		if d.Root == nil || d.Root.Map[key] == nil {
			continue
		}
		n := d.Root.Map[key]
		out = append(out, Section{Doc: d.Path, Line: n.Line, Value: n.Value()})
	}
	return out
}

// Section は文書 1 つの中の Expand の field。
type Section struct {
	Doc   string
	Line  int
	Value any
}

// Origin は Section の場所。
func (s Section) Origin() core.Origin { return core.Origin{File: s.Doc, Line: s.Line} }

func reject(o core.Origin, target, format string, a ...any) core.Diagnostic {
	return core.Diagnostic{Severity: core.Reject, Origin: o, Target: target, Message: fmt.Sprintf(format, a...)}
}

func names(m map[string]Expander) string {
	out := make([]string, 0, len(m))
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	if len(out) == 0 {
		return "無い"
	}
	return fmt.Sprint(out)
}
