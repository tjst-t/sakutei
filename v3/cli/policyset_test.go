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
	"bytes"
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/daemon"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/sdk/fake"
)

// setupPolicySets は setup に、観測だけの組 observer と進める組 advance を足す。
func setupPolicySets(t *testing.T) env {
	t.Helper()
	e := setup(t)
	write(t, filepath.Join(e.intent, "policies.yaml"), `policies:
  - {name: default, select: {all: true}}
policy_sets:
  observer: [default, {name: all-report, select: {all: true}, mode: report}]
  advance: [default]
`)
	return e
}

// policy_sets と --policy-set（§3.6、E-M5・N-M7・E-S5）：同じ intent を、観測だけの
// 組では Apply せず、進める組では Apply する。Record は組ごとに分け、別の組の Record
// は使わない。
func TestReconcilePolicySet(t *testing.T) {
	e := setupPolicySets(t)
	state := readFile(t, e.state)

	code, out, errOut := runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "observer", "--json")
	if code != cli.ExitRemaining {
		t.Fatalf("observer exit=%d %s\n%s", code, errOut, out)
	}
	if !strings.Contains(out, "policy all-report は report") {
		t.Errorf("observer の判定:\n%s", out)
	}
	if got := readFile(t, e.state); got != state {
		t.Fatalf("観測だけの組が現実を変えた:\n%s", got)
	}

	// plan は組を選んで判定する。Record には書かないので、別の組の Record も読める。
	code, out, _ = runCLI("plan", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "advance", "--json")
	if code != cli.ExitOK || !strings.Contains(out, `"action": "apply"`) || strings.Contains(out, "all-report") {
		t.Fatalf("plan exit=%d\n%s", code, out)
	}

	// 別の組の Record は使わない。何も変えずに終える。
	code, _, errOut = runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "advance")
	if code != cli.ExitError || !strings.Contains(errOut, `組 "observer" の daemon が使っている`) {
		t.Fatalf("別の組の Record: exit=%d %s", code, errOut)
	}
	code, _, errOut = runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record)
	if code != cli.ExitError || !strings.Contains(errOut, "--policy-set なしの daemon には別の Record") {
		t.Fatalf("組を選ばない reconcile: exit=%d %s", code, errOut)
	}
	if got := readFile(t, e.state); got != state {
		t.Fatalf("別の組の Record で現実を変えた:\n%s", got)
	}

	rec2 := filepath.Join(e.root, "record-advance")
	acceptVersions(t, rec2, "dns") // 新しい Record の最初の cycle が provider のバージョンの受け入れで止まらないように
	code, out, errOut = runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", rec2, "--policy-set", "advance")
	if code == cli.ExitRejected || code == cli.ExitError {
		t.Fatalf("advance exit=%d %s\n%s", code, errOut, out)
	}
	if got := readFile(t, e.state); !strings.Contains(got, `"dns/record/www"`) || !strings.Contains(got, "192.0.2.20") {
		t.Fatalf("進める組が Apply しない:\n%s", got)
	}
	// 同じ組なら同じ Record を使い続ける。
	if code, _, errOut = runCLI("reconcile", "--intent", e.intent, "--config", e.config, "--record", rec2, "--policy-set", "advance"); code == cli.ExitError {
		t.Fatalf("同じ組の 2 回目 exit=%d %s", code, errOut)
	}
}

// 宣言に無い組は reject する（終了コード 2、E-S5）。plan・reconcile・daemon で同じ。
func TestPolicySetRejectsUnknown(t *testing.T) {
	e := setupPolicySets(t)
	for _, args := range [][]string{
		{"plan", "--intent", e.intent, "--config", e.config},
		{"reconcile", "--intent", e.intent, "--config", e.config, "--record", e.record},
		{"--intent", e.intent, "--config", e.config, "--record", e.record},
	} {
		code, _, errOut := runCLI(append(args, "--policy-set", "nope")...)
		if code != cli.ExitRejected || !strings.Contains(errOut, `組 "nope" は intent の policy_sets: に無い（ある組: advance, observer）`) {
			t.Errorf("%s: exit=%d %s", args[0], code, errOut)
		}
	}
}

// daemon でも組が効く（E-M5・N-M7）：同じ intent で、観測だけの daemon と進める daemon
// を、それぞれの Record で並べる。
func TestDaemonPolicySet(t *testing.T) {
	e := setupPolicySets(t)
	state := readFile(t, e.state)
	runDaemon := func(set, recd string) []daemon.Cycle {
		t.Helper()
		var cycles []daemon.Cycle
		wait := func(context.Context, time.Duration, <-chan struct{}) bool { return len(cycles) < 2 }
		var stdout, stderr bytes.Buffer
		code := cli.Run(context.Background(), []string{"--intent", e.intent, "--config", e.config, "--record", recd, "--policy-set", set}, &stdout, &stderr,
			cli.WithModule("fake", fake.Module), cli.WithDaemonWait(wait), cli.WithDaemonCycle(func(cy daemon.Cycle) { cycles = append(cycles, cy) }))
		if code != cli.ExitOK || len(cycles) != 2 {
			t.Fatalf("%s: exit=%d cycles=%d %s", set, code, len(cycles), stderr.String())
		}
		for _, cy := range cycles {
			if cy.Err != nil {
				t.Fatalf("%s: cycle %d: %v", set, cy.N, cy.Err)
			}
		}
		return cycles
	}
	for _, cy := range runDaemon("observer", e.record) {
		for _, c := range cy.Result.Changes {
			if c.Action == plan.ActApply {
				t.Errorf("観測だけの daemon が Apply した: %+v", c)
			}
		}
	}
	if got := readFile(t, e.state); got != state {
		t.Fatalf("観測だけの daemon が現実を変えた:\n%s", got)
	}
	rec2 := filepath.Join(e.root, "record-advance")
	acceptVersions(t, rec2, "dns")
	runDaemon("advance", rec2)
	if got := readFile(t, e.state); !strings.Contains(got, `"dns/record/www"`) {
		t.Fatalf("進める daemon が Apply しない:\n%s", got)
	}
	// 進める daemon は、観測だけの daemon の Record では始めない。
	code, _, errOut := runCLI("--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "advance")
	if code != cli.ExitError || !strings.Contains(errOut, `組 "observer" の daemon が使っている`) {
		t.Fatalf("exit=%d %s", code, errOut)
	}
}

// status も組を選んで判定する（§5.5、#232）。plan と同じく何も書かないので、どの組の
// Record も読める。宣言に無い組は reject する。
func TestStatusPolicySet(t *testing.T) {
	e := setupPolicySets(t)
	before := snapshot(t, e.root)
	code, out, errOut := runCLI("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "observer", "--json")
	if code != cli.ExitOK || !strings.Contains(out, "policy all-report は report") || strings.Contains(out, `"action": "apply"`) {
		t.Fatalf("observer exit=%d %s\n%s", code, errOut, out)
	}
	code, out, errOut = runCLI("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "advance", "--json")
	if code != cli.ExitOK || !strings.Contains(out, `"action": "apply"`) || strings.Contains(out, "all-report") {
		t.Fatalf("advance exit=%d %s\n%s", code, errOut, out)
	}
	if !reflect.DeepEqual(snapshot(t, e.root), before) {
		t.Fatal("status が書いた")
	}
	code, _, errOut = runCLI("status", "--intent", e.intent, "--config", e.config, "--record", e.record, "--policy-set", "nope")
	if code != cli.ExitRejected || !strings.Contains(errOut, `組 "nope" は intent の policy_sets: に無い`) {
		t.Fatalf("exit=%d %s", code, errOut)
	}
}
