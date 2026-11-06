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

package load_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/load"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

const policySetsIntent = `
policies:
  - {name: default, select: {all: true}, budget: {per_cycle: 20}}
  - {name: legacy, select: {labels: {site: legacy}}, mode: report}
policy_sets:
  observer: [default, legacy, {name: all-report, select: {all: true}, mode: report}]
  advance:
    - default
`

func runSet(t *testing.T, set string, intents map[string]string) (*load.Loaded, error) {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(baseConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	intentDir := filepath.Join(dir, "intent")
	if err := os.MkdirAll(intentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range intents {
		if err := os.WriteFile(filepath.Join(intentDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return load.Load(context.Background(), load.Options{IntentDir: intentDir, ConfigFile: cfgPath,
		Modules: map[string]load.Module{"fake": fake.Module}, PolicySet: set})
}

func policyNames(ps []core.Policy) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

// policy_sets と --policy-set（§3.6、E-M5・E-S5）：組を選べば組の Policy だけ、選ば
// なければ policies: の全部（組の中にその場で書いた Policy は使わない）。
func TestLoadPolicySets(t *testing.T) {
	for set, want := range map[string][]string{
		"":         {"default", "legacy"},
		"observer": {"default", "legacy", "all-report"},
		"advance":  {"default"},
	} {
		l, err := runSet(t, set, map[string]string{"p.yaml": policySetsIntent})
		if err != nil {
			t.Fatalf("%q: %v", set, err)
		}
		if got := policyNames(l.Policies); !reflect.DeepEqual(got, want) || l.PolicySet != set {
			t.Errorf("%q: %v（組 %q）", set, got, l.PolicySet)
		}
	}
	l, _ := runSet(t, "observer", map[string]string{"p.yaml": policySetsIntent})
	if p := l.Policies[2]; p.Mode != core.ModeReport || !p.Select.All || p.Origin != (core.Origin{File: "p.yaml", Line: 6}) {
		t.Errorf("その場で書いた Policy: %+v", p)
	}
	if b := l.Policies[0].Budget; b == nil || b.PerCycle != 20 {
		t.Errorf("名前で選んだ Policy: %+v", l.Policies[0])
	}
}

// 宣言に無い組は reject する（E-S5）。
func TestLoadRejectsUnknownPolicySet(t *testing.T) {
	_, err := runSet(t, "nope", map[string]string{"p.yaml": policySetsIntent})
	expectReject(t, err, "--policy-set", `組 "nope" は intent の policy_sets: に無い`, "ある組: advance, observer")
	_, err = runSet(t, "observer", map[string]string{"p.yaml": "policies:\n  - {name: a, select: {all: true}}\n"})
	expectReject(t, err, `組 "observer"`, "intent に policy_sets: が無い")
}

func TestLoadRejectsPolicySets(t *testing.T) {
	const ps = "policies:\n  - {name: a, select: {all: true}}\n"
	cases := []struct {
		name, body string
		wants      []string
	}{
		{"リストでない", ps + "policy_sets:\n  o: a\n", []string{"policy_sets.o", "リストを書く"}},
		{"マップでない", ps + "policy_sets: [a]\n", []string{"policy_sets", "マップを書く"}},
		{"空の組", ps + "policy_sets:\n  o: []\n", []string{"1 つ以上"}},
		{"組の名前", ps + "policy_sets:\n  \"-o\": [a]\n", []string{`組の名前 "-o"`}},
		{"policies: に無い", ps + "policy_sets:\n  o: [a, b]\n", []string{"p.yaml:4", "policy set o", `Policy "b" が無い`}},
		{"2 回", ps + "policy_sets:\n  o: [a, a]\n", []string{`Policy "a" が 2 回`}},
		{"同じ名前の組", ps + "policy_sets:\n  o: [a]\n", []string{"同じ名前の組", "q.yaml"}},
		{"policies: と同じ名前", ps + "policy_sets:\n  o: [{name: a, select: {all: true}}]\n", []string{"同じ名前の Policy が 2 つ"}},
		{"組をまたいで同じ名前", ps + "policy_sets:\n  o: [{name: r, select: {all: true}}]\n  p: [{name: r, select: {all: true}, mode: report}]\n", []string{"同じ名前の Policy が 2 つ"}},
		{"その場の Policy の誤り", ps + "policy_sets:\n  o: [{name: r, select: {all: true}, mode: dry}]\n", []string{"mode は apply か report"}},
		{"知らない type", ps + "policy_sets:\n  o: [{name: r, select: {type: dns/recrd}}]\n", []string{"select の type dns/recrd"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			intents := map[string]string{"p.yaml": tc.body}
			if tc.name == "同じ名前の組" {
				intents["q.yaml"] = "policy_sets:\n  o: [a]\n"
			}
			_, err := runSet(t, "", intents)
			expectReject(t, err, tc.wants...)
		})
	}
}
