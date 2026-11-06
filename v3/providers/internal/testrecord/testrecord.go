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

// Package testrecord はテストの Record の下ごしらえ。新しい Record は provider のバージョンを
// 受け入れていないので、差分が出る最初の cycle は sakutei accept-version まで Apply しない
// （コアの不変条件 23）。最初の cycle から Apply するテストは、AcceptVersions で今の
// バージョンを受け入れた marks を先に置く。
package testrecord

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// AcceptVersions は Record を持たない plan で provider の今のバージョンを読み、それを
// 受け入れた marks を recd に置く。plan は何も書かず、Observe と List だけを呼ぶ。recd に
// marks が既にあれば（2 回目からの cycle）何もしない。plan が通らない intent（reject を
// 確かめるテスト）なら何も置かない（reconcile が同じエラーを出す）。
func AcceptVersions(t testing.TB, intent, config, recd string, opts ...cli.Option) {
	t.Helper()
	AcceptVersionsWith(t, recd, func() ([]byte, bool) {
		var out, errOut bytes.Buffer
		code := cli.Run(context.Background(), []string{"plan", "--intent", intent, "--config", config, "--json"}, &out, &errOut, opts...)
		return out.Bytes(), code == cli.ExitOK
	})
}

// AcceptVersionsWith は AcceptVersions の plan を差し替える（別のプロセスの sakutei）。
// runPlan は Record を持たない plan --json の出力と、通ったかを返す。
func AcceptVersionsWith(t testing.TB, recd string, runPlan func() ([]byte, bool)) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(recd, "marks.json")); err == nil {
		return
	}
	out, ok := runPlan()
	if !ok {
		return
	}
	var r struct {
		Versions []plan.VersionStatus `json:"versions"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("plan の JSON: %v\n%s", err, out)
	}
	rec, err := record.Open(recd)
	if err != nil {
		t.Fatal(err)
	}
	m := record.Marks{ProviderVersions: map[string]record.VersionMark{}}
	for _, v := range r.Versions {
		m.ProviderVersions[v.Provider] = record.VersionMark{Version: v.Current}
	}
	if err := rec.WriteMarks(m); err != nil {
		t.Fatal(err)
	}
}
