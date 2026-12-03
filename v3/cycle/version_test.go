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
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/cycle"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// acceptVersion は sakutei accept-version を動かす。
func (h *harness) acceptVersion(provider string) (int, string) {
	h.t.Helper()
	var out, errOut bytes.Buffer
	code := cli.Run(context.Background(), []string{"accept-version", provider, "--record", h.rec.Dir(), "--as", "alice", "--reason", "CHG-1"},
		&out, &errOut, cli.WithClock(h.clock))
	return code, out.String() + errOut.String()
}

func versionOf(t *testing.T, h *harness) record.VersionMark {
	t.Helper()
	m, err := h.rec.Marks()
	if err != nil {
		t.Fatal(err)
	}
	return m.ProviderVersions["p"]
}

func auditText(t *testing.T, h *harness) string {
	t.Helper()
	var b strings.Builder
	files, _ := filepath.Glob(filepath.Join(h.rec.Dir(), "audit", "*.jsonl"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
	}
	return b.String()
}

func versionStatus(r plan.Result, provider string) plan.VersionStatus {
	for _, v := range r.Versions {
		if v.Provider == provider {
			return v
		}
	}
	return plan.VersionStatus{}
}

// 不変条件 23：provider のバージョンが変わった cycle に差分が出なければ、Apply せずに新しい
// バージョンを受け入れ、監査に残す（E-J12・N-S1・N-P3）。
func TestVersionChangeWithoutDiffAccepts(t *testing.T) {
	h := newHarness(t)
	id := rid("rec", "a")
	h.in.Resources = []core.Resource{decl("a", "1")}
	h.p.Set(id, present(core.Fields{"value": "1"}))
	h.p.SetVersion("fake/2")

	r := h.run()
	if len(h.p.Writes()) != 0 || r.Halted() || cli.ExitCode(r) != cli.ExitOK {
		t.Fatalf("差分が無いのに止めた・書いた: writes=%v halts=%v", h.p.Writes(), r.Halts)
	}
	if v := versionStatus(r, "p"); v.State != plan.VersionAuto || v.Accepted != "fake/1" || v.Current != "fake/2" {
		t.Fatalf("versions: %+v", r.Versions)
	}
	if m := versionOf(t, h); m != (record.VersionMark{Version: "fake/2"}) {
		t.Fatalf("marks: %+v", m)
	}
	if a := auditText(t, h); !strings.Contains(a, `"kind":"version.accept","result":"ok","reason":"差分が出なかった","provider":"p","version":"fake/2"`) {
		t.Fatalf("監査:\n%s", a)
	}

	// 受け入れたあとは止めない。
	h.p.Set(id, present(core.Fields{"value": "0"}))
	h.clock.t = h.clock.t.Add(time.Minute)
	if r := h.run(); len(h.p.Writes()) != 1 || len(r.Versions) != 0 {
		t.Fatalf("受け入れたあとも止めた: writes=%v versions=%+v", h.p.Writes(), r.Versions)
	}
}

// 不変条件 23：差分が出たら、sakutei accept-version で人が受け入れるまで、その provider に
// Apply・Delete しない（report・Halt・終了コード 4）。受け入れた cycle から進む。plan も同じに出す。
func TestVersionChangeWithDiffWaitsForAccept(t *testing.T) {
	h := newHarness(t)
	upd, gone := rid("rec", "a"), rid("rec", "b")
	h.in.Resources = []core.Resource{decl("a", "1"), absent("b")}
	h.p.Set(upd, present(core.Fields{"value": "0"}))
	h.p.Set(gone, present(core.Fields{"value": "x"}))
	h.p.SetVersion("fake/2")

	for i := 0; i < 2; i++ {
		r := h.run()
		if len(h.p.Writes()) != 0 {
			t.Fatalf("%d cycle 目: 受け入れる前に書いた: %v", i+1, h.p.Writes())
		}
		for _, id := range []core.ID{upd, gone} {
			if c := find(r, id); c.Action != plan.ActReport || !strings.Contains(c.Blocked, "sakutei accept-version p") {
				t.Fatalf("%d cycle 目: %+v", i+1, c)
			}
		}
		if !r.Halted() || r.Halts[0].Scope != "provider p" || cli.ExitCode(r) != cli.ExitHalted {
			t.Fatalf("%d cycle 目: halts=%v exit=%d", i+1, r.Halts, cli.ExitCode(r))
		}
		if v := versionStatus(r, "p"); v.State != plan.VersionPending {
			t.Fatalf("%d cycle 目: versions=%+v", i+1, r.Versions)
		}
		if m := versionOf(t, h); m.Version != "fake/1" || m.Pending != "fake/2" || !m.Since.Equal(time.Date(2026, 11, 5, 22, 0, 0, 0, time.UTC)) {
			t.Fatalf("%d cycle 目: marks=%+v", i+1, m)
		}
		h.clock.t = h.clock.t.Add(time.Minute)
	}

	if code, out := h.acceptVersion("p"); code != cli.ExitOK || !strings.Contains(out, "fake/1 → fake/2") {
		t.Fatalf("accept-version: exit=%d %s", code, out)
	}
	// plan は待っている頼みを効かせて、次の cycle と同じ判定を出す（頼みは消さない）。
	marks, _ := h.rec.Marks()
	pr := cycle.Plan(context.Background(), h.in, h.rec.Dir(), marks, "")
	if c := find(pr, upd); c.Action != plan.ActApply || pr.Halted() {
		t.Fatalf("plan: %+v halts=%v", c, pr.Halts)
	}
	if ents, _ := os.ReadDir(filepath.Join(h.rec.Dir(), "commands")); len(ents) != 1 {
		t.Fatalf("plan が頼みを消した: %v", ents)
	}

	r := h.run()
	if got := h.p.Writes(); len(got) != 2 || r.Halted() {
		t.Fatalf("受け入れた cycle に進まない: writes=%v halts=%v", got, r.Halts)
	}
	if v := versionStatus(r, "p"); v.State != plan.VersionAccepted || v.By != "alice" {
		t.Fatalf("versions: %+v", r.Versions)
	}
	if m := versionOf(t, h); m != (record.VersionMark{Version: "fake/2"}) {
		t.Fatalf("marks: %+v", m)
	}
	if a := auditText(t, h); !strings.Contains(a, `"kind":"version.accept","result":"ok","reason":"CHG-1","by":"alice","provider":"p","version":"fake/2"`) {
		t.Fatalf("監査:\n%s", a)
	}
	if ents, _ := os.ReadDir(filepath.Join(h.rec.Dir(), "commands")); len(ents) != 0 {
		t.Fatalf("頼みを片づけない: %v", ents)
	}
	// 待っているバージョンが無ければ accept-version はエラー。
	if code, out := h.acceptVersion("p"); code != cli.ExitError || !strings.Contains(out, "受け入れを待つバージョンが無い") {
		t.Fatalf("accept-version: exit=%d %s", code, out)
	}
}

// 頼んだあとにバージョンがまた変わったら、受け入れない（人が見ていないバージョンを通さない）。
func TestAcceptVersionIgnoresStaleVersion(t *testing.T) {
	h := newHarness(t)
	h.in.Resources = []core.Resource{decl("a", "1")}
	h.p.Set(rid("rec", "a"), present(core.Fields{"value": "0"}))
	h.p.SetVersion("fake/2")
	h.run()
	if code, out := h.acceptVersion("p"); code != cli.ExitOK {
		t.Fatalf("accept-version: %s", out)
	}
	h.p.SetVersion("fake/3")
	r := h.run()
	if len(h.p.Writes()) != 0 || !r.Halted() {
		t.Fatalf("古い頼みで受け入れた: writes=%v halts=%v", h.p.Writes(), r.Halts)
	}
	if a := auditText(t, h); !strings.Contains(a, `"kind":"version.accept","result":"error","error":"頼んだバージョン fake/2 は今のバージョン fake/3 と違う"`) {
		t.Fatalf("監査:\n%s", a)
	}
	if m := versionOf(t, h); m.Version != "fake/1" || m.Pending != "fake/3" {
		t.Fatalf("marks: %+v", m)
	}
}

// Record を失った（marks が無い）ときは、受け入れを待つ側に寄る（§5.1）。観測できない
// ものがあれば、差分が無いと言えないので受け入れない（不変条件 29）。
func TestVersionWithoutMarks(t *testing.T) {
	h := newHarness(t)
	if err := os.Remove(filepath.Join(h.rec.Dir(), "marks.json")); err != nil {
		t.Fatal(err)
	}
	a, b := rid("rec", "a"), rid("rec", "b")
	h.in.Resources = []core.Resource{decl("a", "1"), decl("b", "1")}
	h.p.Set(a, present(core.Fields{"value": "1"}))
	h.p.Set(b, core.Observation{Availability: core.Unknown, Note: "届かない"})

	r := h.run()
	if v := versionStatus(r, "p"); v.State != plan.VersionWaiting || v.Accepted != "" || r.Halted() {
		t.Fatalf("versions=%+v halts=%v", r.Versions, r.Halts)
	}
	if m := versionOf(t, h); m.Version != "" || m.Pending != "fake/1" {
		t.Fatalf("marks: %+v", m)
	}

	h.p.Set(b, present(core.Fields{"value": "1"}))
	r = h.run()
	if v := versionStatus(r, "p"); v.State != plan.VersionAuto {
		t.Fatalf("versions=%+v", r.Versions)
	}
	if m := versionOf(t, h); m != (record.VersionMark{Version: "fake/1"}) {
		t.Fatalf("marks: %+v", m)
	}
}

// 受け入れていない provider の対象の Procedure は起こさない（不変条件 23）。
func TestVersionHoldsProcedures(t *testing.T) {
	h := newHarness(t)
	sw := rid("rec", "sw1")
	h.in.Resources = []core.Resource{swDecl("sw1", "v2")}
	h.in.Procedures = []core.Procedure{upgrade()}
	h.p.Set(sw, present(core.Fields{"value": "v1"}))
	h.p.SetOp("rec", "upgrade", core.OpSpec{}, core.Fields{"value": "v2"})
	h.p.SetVersion("fake/2")

	r := h.run()
	if s := runOf(r, "up"); s.State != "start" || !strings.Contains(s.Waiting, "sakutei accept-version p") {
		t.Fatalf("run: %+v", s)
	}
	if len(h.p.Invocations()) != 0 || !r.Halted() {
		t.Fatalf("受け入れる前に送った: %v halts=%v", h.p.Invocations(), r.Halts)
	}
	h.acceptVersion("p")
	h.run()
	if len(h.p.Invocations()) != 1 {
		t.Fatalf("受け入れたあとも送らない: %v", h.p.Invocations())
	}
}

// 人がバージョンを受け入れたら、ineffective Apply の数を数え直す（恒久的な失敗は provider
// のバージョンが変わるまで試さない、不変条件 13・14）。
func TestAcceptVersionResetsIneffective(t *testing.T) {
	h := newHarness(t)
	id := rid("rec", "a")
	h.in.Resources = []core.Resource{decl("a", "1")}
	h.p.Set(id, present(core.Fields{"value": "0"}))
	h.p.SetIneffective(id, true)
	for i := 0; i < core.DefaultMaxIneffectiveApplies+1; i++ {
		h.run()
	}
	n := len(h.p.Writes())
	if n != core.DefaultMaxIneffectiveApplies {
		t.Fatalf("writes=%d", n)
	}
	h.p.SetIneffective(id, false)
	h.p.SetVersion("fake/2")
	h.run()
	h.acceptVersion("p")
	h.run()
	if got := len(h.p.Writes()); got != n+1 {
		t.Fatalf("受け入れたあとも試さない: writes=%d", got)
	}
}

// 性質（不変条件 23）：provider のバージョン・ずれ・観測の可否・accept-version をランダムに
// 並べた cycle のどれでも、cycle の初めに受け入れていなかったバージョンの provider には、
// その cycle に人が受け入れない限り書かない。差分が出て受け入れなかった cycle は halt する。
// marks は「受け入れたバージョン」と「待っているバージョン」を正しく持つ。
func TestVersionProperty(t *testing.T) {
	seeds := 100
	if testing.Short() || raceEnabled {
		seeds = 20
	}
	for seed := 1; seed <= seeds; seed++ {
		seed := int64(seed)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel() // 試行は互いに独立（Record は試行ごとの一時ディレクトリ）
			versionProperty(t, seed)
		})
	}
}

func versionProperty(t *testing.T, seed int64) {
	rng := rand.New(rand.NewSource(seed))
	h := newHarness(t)
	ids := []core.ID{rid("rec", "a"), rid("rec", "b")}
	h.in.Resources = []core.Resource{decl("a", "1"), decl("b", "1")}
	accepted := schema.Version
	version := accepted
	for cycleNo := 0; cycleNo < 12; cycleNo++ {
		if rng.Intn(3) == 0 {
			version = fmt.Sprintf("fake/%d", 1+rng.Intn(3))
		}
		h.p.SetVersion(version)
		unknown := false
		diff := false
		for _, id := range ids {
			switch rng.Intn(4) {
			case 0:
				h.p.Set(id, present(core.Fields{"value": "0"}))
				diff = true
			case 1:
				h.p.Set(id, core.Observation{Availability: core.Unknown, Note: "届かない"})
				unknown = true
			default:
				h.p.Set(id, present(core.Fields{"value": "1"}))
			}
		}
		human := false
		if rng.Intn(3) == 0 {
			code, _ := h.acceptVersion("p")
			m := versionOf(t, h)
			human = code == cli.ExitOK && m.Pending == version
		}
		before := len(h.p.Writes())
		r := h.run()
		wrote := len(h.p.Writes()) > before
		held := version != accepted && !human

		if held && wrote {
			t.Fatalf("cycle %d: 受け入れていないバージョン %s（受け入れたのは %s）で書いた", cycleNo, version, accepted)
		}
		switch {
		case !held:
			accepted = version
		case diff:
			if !r.Halted() || versionStatus(r, "p").State != plan.VersionPending {
				t.Fatalf("cycle %d: 差分が出たのに halt しない: %+v %+v", cycleNo, r.Halts, r.Versions)
			}
		case unknown:
			if versionStatus(r, "p").State != plan.VersionWaiting {
				t.Fatalf("cycle %d: 観測できないのに受け入れた: %+v", cycleNo, r.Versions)
			}
		default:
			accepted = version
		}
		m := versionOf(t, h)
		if m.Version != accepted || (accepted == version) != (m.Pending == "") || (m.Pending != "" && m.Pending != version) {
			t.Fatalf("cycle %d: marks=%+v accepted=%s version=%s", cycleNo, m, accepted, version)
		}
		// 次の cycle に古い頼みを残さない（受け入れなかった頼みも監査に残して消す）。
		if ents, _ := os.ReadDir(filepath.Join(h.rec.Dir(), "commands")); len(ents) != 0 {
			t.Fatalf("cycle %d: 頼みが残る: %v", cycleNo, ents)
		}
		h.clock.t = h.clock.t.Add(time.Minute)
	}
	if _, err := record.Verify(h.rec.Dir()); err != nil {
		t.Fatal(err)
	}
}
