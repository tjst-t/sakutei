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

package cli_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tjst-t/sakutei/v3/cli"
)

// setupObserve は www（tier: slow）と api の宣言に、組 slow（www を 3 cycle に 1 回観測する）
// を足す。組を選ばなければ observe_every は効かない（組の中にその場で書いた Policy は使わない）。
func setupObserve(t *testing.T) env {
	t.Helper()
	e := setup(t)
	write(t, filepath.Join(e.intent, "dns.yaml"), `resources:
  - type: dns/record
    id: www
    labels: {tier: slow}
    fields: {value: 192.0.2.10}
  - type: dns/record
    id: api
    fields: {value: 192.0.2.20}
policies:
  - {name: default, select: {all: true}}
policy_sets:
  slow: [default, {name: slow-observe, select: {labels: {tier: slow}}, observe_every: 3}]
`)
	write(t, e.state, `{
  "dns/record/www": {"availability": "present", "fields": {"value": "192.0.2.10"}},
  "dns/record/api": {"availability": "present", "fields": {"value": "192.0.2.20"}}
}
`)
	acceptVersions(t, e.record, "dns")
	return e
}

type observeView struct {
	Cycle   uint64 `json:"cycle"`
	Changes []struct {
		Resource     string `json:"resource"`
		Op           string `json:"op"`
		ObserveEvery int    `json:"observe_every"`
		Observed     uint64 `json:"observed_cycle"`
		NextObserve  uint64 `json:"next_observe"`
	} `json:"changes"`
}

func (v observeView) op(res string) (string, uint64) {
	for _, c := range v.Changes {
		if c.Resource == res {
			return c.Op, c.NextObserve
		}
	}
	return "", 0
}

// observe_every（E-N2）を --policy-set の組で選び、間の cycle に手で変えられても reconcile は
// 触らない。status・plan の JSON に、間引いたことと次に観測する cycle を出す。
func TestObserveEveryCLI(t *testing.T) {
	e := setupObserve(t)
	reconcile := func(want int) {
		t.Helper()
		if code, out, errOut := runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "slow"); code != want {
			t.Fatalf("reconcile exit=%d want %d %s\n%s", code, want, errOut, out)
		}
	}
	reconcile(cli.ExitOK) // cycle 1：観測して宣言どおり
	write(t, e.state, `{
  "dns/record/www": {"availability": "present", "fields": {"value": "192.0.2.99"}},
  "dns/record/api": {"availability": "present", "fields": {"value": "192.0.2.20"}}
}
`)
	before := readFile(t, e.state)
	for _, verb := range []string{"status", "plan"} {
		code, out, errOut := runCLI(verb, "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "slow", "--json")
		if code != cli.ExitOK {
			t.Fatalf("%s exit=%d %s", verb, code, errOut)
		}
		var v observeView
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if op, next := v.op("dns/record/www"); op != "skipped" || next != 4 || v.Cycle != 2 {
			t.Fatalf("%s: %s", verb, out)
		}
		if op, _ := v.op("dns/record/api"); op != "none" {
			t.Fatalf("%s: %s", verb, out)
		}
	}
	reconcile(cli.ExitOK) // cycle 2
	_, out, _ := runCLI("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "slow")
	if !strings.Contains(out, "観測を間引いた 1") {
		t.Fatalf("status の文:\n%s", out)
	}
	reconcile(cli.ExitOK) // cycle 3
	if got := readFile(t, e.state); got != before {
		t.Fatalf("間引いた cycle に現実を変えた:\n%s", got)
	}
	reconcile(cli.ExitOK) // cycle 4：観測して直す
	if got := readFile(t, e.state); !strings.Contains(got, "192.0.2.10") {
		t.Fatalf("間隔が来た cycle に直さない:\n%s", got)
	}

	// 組を選ばない plan は observe_every を使わず、毎回観測する。
	write(t, e.state, `{
  "dns/record/www": {"availability": "present", "fields": {"value": "192.0.2.99"}},
  "dns/record/api": {"availability": "present", "fields": {"value": "192.0.2.20"}}
}
`)
	code, out, errOut := runCLI("plan", "--intent", e.intent, "--config", e.config, "--json")
	var v observeView
	if code != cli.ExitOK || json.Unmarshal([]byte(out), &v) != nil {
		t.Fatalf("plan exit=%d %s\n%s", code, errOut, out)
	}
	if op, _ := v.op("dns/record/www"); op != "update" || v.Cycle != 0 {
		t.Fatalf("組を選ばない plan: %s", out)
	}
}
