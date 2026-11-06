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

package plan

import (
	"fmt"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/graph"
	"github.com/tjst-t/sakutei/v3/record"
)

// observeEvery は宣言ごとの observe_every（該当する Policy のうち書いたものの最も小さい
// もの、E-N2）。2 以上のものだけを返す。allow の Policy は該当する宣言を縛らない。
func observeEvery(res []core.Resource, policies []core.Policy) map[core.ID]int {
	out := map[core.ID]int{}
	for _, r := range res {
		n := 0
		for _, p := range policies {
			if p.Allow == nil && p.ObserveEvery > 0 && p.Select.Matches(r.ID.Type, r.Labels) && (n == 0 || p.ObserveEvery < n) {
				n = p.ObserveEvery
			}
		}
		if n > 1 {
			out[r.ID] = n
		}
	}
	return out
}

// skipping は観測を間引く宣言（→ 最後に観測して宣言どおりだった cycle の marks）を返す
// （E-N2）。cycle は今の cycle の番号。間引くのは、observe_every が 2 以上で、前に観測して
// 宣言どおりだった印が Record にあり、宣言がそのときと同じで、間隔がまだ来ていないもの
// だけ。初回（印が無い）・未収束（前の cycle に宣言どおりでなかったので印が無い）・宣言が
// 変わった cycle は観測する。次のものも観測する：
//   - バージョンを受け入れていない provider の宣言（差分が出ないことを全部で確かめる、
//     不変条件 23）
//   - Procedure の進みが Record にある対象（走っている・rollback の step を流している・
//     halt した・before_delete で走り終わって消すのを待つ）
//   - 観測する宣言の待ちの判定に要る宣言（上流・when の参照・confirm（before）の参照・
//     消す宣言の下流）と、同じ transaction.group の宣言（その先もたどる）
func skipping(res []core.Resource, every map[core.ID]int, in Input, g *graph.Graph, cycle uint64) map[core.ID]record.ConvergedMark {
	skip := map[core.ID]record.ConvergedMark{}
	if len(every) == 0 {
		return skip
	}
	for _, r := range res {
		n := every[r.ID]
		m, ok := in.Marks.Converged[r.ID.String()]
		switch {
		case n < 2 || !ok || m.Desired != DesiredHash(r) || cycle < m.Cycle || cycle-m.Cycle >= uint64(n):
		case in.VersionHold[r.ID.Provider()] != "":
		case in.Held[r.ID] != "" || in.Busy[r.ID]:
		default:
			skip[r.ID] = m
		}
	}
	if len(skip) == 0 {
		return skip
	}
	groups := map[string][]core.ID{}
	for _, r := range res {
		if t := r.Txn(); t != nil && t.Group != "" {
			groups[t.Group] = append(groups[t.Group], r.ID)
		}
	}
	var stack []core.ID
	for _, r := range res {
		if _, ok := skip[r.ID]; !ok {
			stack = append(stack, r.ID)
		}
	}
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		r := g.Resource(id)
		if r == nil {
			continue
		}
		need := append(g.Refs(id), ConfirmRefs(*r, core.ConfirmBefore, g)...)
		if r.Ensure == core.EnsureAbsent {
			need = append(need, g.Dependents(id)...)
		}
		if t := r.Txn(); t != nil && t.Group != "" {
			need = append(need, groups[t.Group]...)
		}
		for _, n := range need {
			if _, ok := skip[n]; ok {
				delete(skip, n)
				stack = append(stack, n)
			}
		}
	}
	return skip
}

// skippedChange は観測を間引いた宣言 1 件の結果。観測していないので比べない。
func skippedChange(r core.Resource, every int, m record.ConvergedMark, desired string) Change {
	next := m.Cycle + uint64(every)
	return Change{Resource: r.ID.String(), ID: r.ID, Op: Skipped, Reason: r.Reason, Origin: r.Origin.String(),
		Note:         fmt.Sprintf("observe_every %d：cycle %d に観測して宣言どおりだった。次は cycle %d に観測する", every, m.Cycle, next),
		ObserveEvery: every, Observed: m.Cycle, NextObserve: next, DesiredHash: desired, labels: r.Labels}
}

// NextConverged は次の cycle に渡す、観測を間引くための marks（E-N2）。observe_every が
// 2 以上の宣言のうち、この cycle に観測して（Apply したなら再観測して）宣言どおりだった
// ものはこの cycle の番号、観測を間引いたものは前の印を置く。宣言どおりでなかった・
// 観測できなかったものは置かない（次の cycle に必ず観測する）。Procedure が受け持つ
// field がずれているもの・halt した Procedure の対象も置かない。
func NextConverged(r Result, marks record.Marks, cycle uint64) map[string]record.ConvergedMark {
	out := map[string]record.ConvergedMark{}
	for _, c := range r.Changes {
		if c.ObserveEvery < 2 {
			continue
		}
		switch {
		case c.Op == Skipped:
			if m, ok := marks.Converged[c.Resource]; ok {
				out[c.Resource] = m
			}
		case c.Final() == None && len(c.Handover) == 0:
			out[c.Resource] = record.ConvergedMark{Cycle: cycle, Desired: c.DesiredHash}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
