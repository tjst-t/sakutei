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

package cycle

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// provider のバージョンでの停止（§3.3・§3.6、E-J12・N-S1・N-P3・不変条件 23）。Schema の
// バージョンが marks の受け入れたバージョンと違う provider は、その cycle の変更を report
// にする。差分が出なければ受け入れ、出れば sakutei accept-version まで report にする。
// 受け入れたかどうかは Record の marks に置く（one-shot 実行と daemon で同じ）。

// CommandAcceptVersion は sakutei accept-version の頼み（commands/）の種類。
const CommandAcceptVersion = "accept-version"

// versions はこの cycle のバージョンの扱い。hold は受け入れていない provider → 状態。
type versions struct {
	current map[string]string
	hold    map[string]*plan.VersionStatus
	done    []plan.VersionStatus // この cycle に受け入れたもの
}

// checkVersions は provider の今のバージョンを marks と比べる。marks に無い provider
// （初めての cycle・Record を失った）も受け入れていないものとする（§5.1）。
func checkVersions(providers map[string]core.Provider, marks record.Marks) versions {
	v := versions{current: map[string]string{}, hold: map[string]*plan.VersionStatus{}}
	for name, p := range providers {
		cur := p.Schema().Version
		v.current[name] = cur
		if prev := marks.ProviderVersions[name]; prev.Version != cur {
			v.hold[name] = &plan.VersionStatus{Provider: name, Accepted: prev.Version, Current: cur, State: plan.VersionWaiting}
		}
	}
	return v
}

// reasons は Decide と Procedure に渡す、report にする理由。
func (v versions) reasons() map[string]string {
	if len(v.hold) == 0 {
		return nil
	}
	out := make(map[string]string, len(v.hold))
	for name, s := range v.hold {
		if s.Accepted == "" {
			out[name] = fmt.Sprintf("provider %s のバージョン %s をまだ受け入れていない。差分が出なければ受け入れ、出れば sakutei accept-version %s まで Apply しない", name, s.Current, name)
		} else {
			out[name] = fmt.Sprintf("provider %s のバージョンが %s から %s に変わった。差分が出なければ受け入れ、出れば sakutei accept-version %s まで Apply しない", name, s.Accepted, s.Current, name)
		}
	}
	return out
}

// splitCommands は sakutei accept-version の頼みとほか（Procedure の start・cancel）を分ける。
func splitCommands(cmds []record.Command) (accept, rest []record.Command) {
	for _, c := range cmds {
		if c.Kind == CommandAcceptVersion {
			accept = append(accept, c)
		} else {
			rest = append(rest, c)
		}
	}
	return accept, rest
}

// accept は sakutei accept-version の頼みを効かせる。頼んだバージョンが今のバージョンで、
// 受け入れていなければ受け入れる。exec が nil なら読むだけ（plan：次の cycle と同じ判定を
// 出す）。exec があれば監査に残してから頼みを消す。監査に書けなければ受け入れない。
func (v *versions) accept(cmds []record.Command, exec *stateExec, now time.Time, errs *[]string) {
	for _, c := range cmds {
		e := record.Entry{At: now, Kind: "version.accept", Provider: c.Provider, Version: c.Version, By: c.By, Reason: c.Reason, Result: "ok"}
		cur, known := v.current[c.Provider]
		s := v.hold[c.Provider]
		switch {
		case !known:
			e.Result, e.Error = "error", "その provider は接続設定に無い"
		case s == nil:
			e.Result, e.Error = "error", fmt.Sprintf("バージョン %s は受け入れてある", cur)
		case c.Version != cur:
			e.Result, e.Error = "error", fmt.Sprintf("頼んだバージョン %s は今のバージョン %s と違う", c.Version, cur)
		}
		if exec != nil {
			if _, err := exec.audit.Append(e); err != nil {
				*errs = append(*errs, "監査に書けない: "+err.Error())
				continue // 受け入れず、頼みも残す
			}
			if err := exec.rec.RemoveCommand(c.File); err != nil {
				*errs = append(*errs, "command を片づけられない: "+err.Error())
			}
		}
		if e.Result != "ok" {
			continue
		}
		s.State, s.By = plan.VersionAccepted, c.By
		v.done = append(v.done, *s)
		delete(v.hold, c.Provider)
	}
}

// settle は Decide の結果から、受け入れていない provider に差分が出たかを見る。差分が
// 無く、全部を観測できたなら受け入れる。差分が出たら halt にする（受け入れを待つ）。
// 観測できないもの・List が不完全な Range があれば、差分が無いと言えないので待つ
// （不変条件 29）。全体を report に寄せた cycle（Record が読めない・ロックがほかにある）は
// halt も受け入れもしない（止める理由はそちら）。exec があれば自動の受け入れを監査に残す。
func (v *versions) settle(r *plan.Result, exec *stateExec, now time.Time, errs *[]string) {
	if len(v.hold) == 0 {
		r.Versions = v.done
		return
	}
	diff, unsure := map[string]bool{}, map[string]bool{}
	for _, c := range r.Changes {
		p := c.ID.Provider()
		switch {
		case c.Op.Writes() || len(c.Handover) > 0:
			diff[p] = true
		case c.Op == plan.Unknown || c.Op == plan.Converging || c.Op == plan.Skipped:
			// 受け入れを待つ provider の宣言は観測を間引かない（plan の skipping）。
			unsure[p] = true
		}
	}
	for _, st := range r.Ranges {
		if !st.Complete {
			unsure[st.Provider] = true
		}
	}
	reasons := v.reasons()
	names := make([]string, 0, len(v.hold))
	for name := range v.hold {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		s := v.hold[name]
		switch {
		case diff[name]:
			s.State = plan.VersionPending
			if r.ReportOnly == "" {
				r.Halts = append(r.Halts, plan.Halt{Scope: "provider " + name, Reason: reasons[name] + "（差分が出た）"})
			}
		case unsure[name] || r.ReportOnly != "":
			s.State = plan.VersionWaiting
		default:
			if exec != nil {
				if _, err := exec.audit.Append(record.Entry{At: now, Kind: "version.accept", Provider: name, Version: s.Current,
					Reason: "差分が出なかった", Result: "ok"}); err != nil {
					*errs = append(*errs, "監査に書けない: "+err.Error())
					continue
				}
			}
			s.State = plan.VersionAuto
			v.done = append(v.done, *s)
			delete(v.hold, name)
			continue
		}
		v.done = append(v.done, *s)
	}
	sort.Slice(v.done, func(i, j int) bool { return v.done[i].Provider < v.done[j].Provider })
	r.Versions = v.done
}

// marks は次の cycle の provider のバージョンの marks。この cycle の provider に無いものは
// 前の値を保つ（接続設定から一時的に外しても、戻したときに受け入れ直さない）。
func (v versions) marks(prev record.Marks, now time.Time) map[string]record.VersionMark {
	out := make(map[string]record.VersionMark, len(prev.ProviderVersions)+len(v.current))
	for name, m := range prev.ProviderVersions {
		out[name] = m
	}
	for name, cur := range v.current {
		if _, held := v.hold[name]; !held {
			out[name] = record.VersionMark{Version: cur}
			continue
		}
		m := out[name]
		if m.Pending != cur {
			m.Since = now
		}
		m.Pending = cur
		out[name] = m
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// forgetIneffective は人がバージョンを受け入れた provider の ineffective Apply の数を
// 消す（恒久的な失敗は provider のバージョンが変われば試し直す、不変条件 13）。
func forgetIneffective(m map[string]record.IneffectiveMark, accepted []plan.VersionStatus) map[string]record.IneffectiveMark {
	if len(m) == 0 || len(accepted) == 0 {
		return m
	}
	drop := map[string]bool{}
	for _, s := range accepted {
		drop[s.Provider] = true
	}
	out := make(map[string]record.IneffectiveMark, len(m))
	for res, mark := range m {
		if p, _, _ := strings.Cut(res, "/"); drop[p] {
			continue
		}
		out[res] = mark
	}
	return out
}
