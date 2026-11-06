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

import "github.com/tjst-t/sakutei/v3/record"

// Cause は変更の原因（§2.1 Phase 4・§3.8、E-J13）。前の cycle から何が変わってその変更が
// 出たのかを、Expand の入力と出力のハッシュと前の cycle の marks から決める。
type Cause string

const (
	// CauseIntent は宣言が変わった（intent のファイルが変わり、Expand の出力も変わった）。
	// 前の cycle のハッシュが無い（最初の cycle・Record を失った）ときもこれにする。
	CauseIntent Cause = "intent"
	// CauseInput は intent の外の入力が変わった（intent のファイルは同じで、Expand の出力が
	// 変わった。外部入力・secret の世代・Expand のプログラム）。
	CauseInput Cause = "input"
	// CauseDrift は現実がずれた（Expand の出力が前の cycle と同じ）。
	CauseDrift Cause = "drift"
)

var causeLabel = map[Cause]string{CauseIntent: "宣言", CauseInput: "外部入力", CauseDrift: "ずれ"}

// attribute は変更（現実を変える操作と、観測だけの type のずれ）に原因を付ける。前の
// cycle に残った変更で宣言が同じものは、前の原因のまま（Apply を待つ間に原因を変えない）。
// ほかは cycle の単位で決める：Expand の出力が変わらなければずれ、変わったなら intent の
// ファイルが変わっていれば宣言、そうでなければ外部入力。
func attribute(changes []Change, now record.Hashes, marks record.Marks) {
	if now.Output == "" {
		return
	}
	cycleCause := CauseIntent
	if prev := marks.Hashes; prev != nil {
		switch {
		case prev.Output == now.Output:
			cycleCause = CauseDrift
		case prev.Intent == now.Intent:
			cycleCause = CauseInput
		}
	}
	for i := range changes {
		c := &changes[i]
		if !c.Op.Writes() && c.Op != Drift {
			continue
		}
		if m, ok := marks.Causes[c.Resource]; ok && m.Desired == c.DesiredHash && causeLabel[Cause(m.Cause)] != "" {
			c.Cause = Cause(m.Cause)
			continue
		}
		c.Cause = cycleCause
	}
}

// NextCauses は次の cycle に渡す原因の marks。この cycle の終わりにも残った変更（Apply
// しなかった・効かなかった）と、観測できなかった・相手が作業中だった・観測を間引いた宣言の
// 前の原因を置く。
func NextCauses(r Result, marks record.Marks) map[string]record.CauseMark {
	out := map[string]record.CauseMark{}
	for _, c := range r.Changes {
		switch {
		case c.Cause != "" && !c.Final().Settled():
			out[c.Resource] = record.CauseMark{Cause: string(c.Cause), Desired: c.DesiredHash}
		case c.Op == Unknown || c.Op == Converging || c.Op == Skipped:
			if m, ok := marks.Causes[c.Resource]; ok && m.Desired == c.DesiredHash {
				out[c.Resource] = m
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
