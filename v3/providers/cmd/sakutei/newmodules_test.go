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

package main

// newmodules_test.go — ledger・secret/generate・probe を CLI から回す。下流（偽の
// provider）は、secret が置かれ、到達の確認が真になるまで待つ（depends_on の when）。
// 台帳に無い資産はずれとして残るが、作りも消しもしない（§7.1、E-I4・N-G9・E-B13）。

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tjst-t/sakutei/v3/cli"
	"github.com/tjst-t/sakutei/v3/providers/internal/testrecord"
)

func TestLedgerSecretGenerateProbe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	ln.Close() // まず閉じたポート（拒否される）

	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets")
	os.MkdirAll(secrets, 0o700)
	ledgerFile := filepath.Join(dir, "ledger.yaml")
	os.WriteFile(ledgerFile, []byte("assets:\n  tape-0001: {verified_at: 2026-10-01}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(fmt.Sprintf(`providers:
  tapes:
    module: ledger
    settings: {file: %s}
  gen:
    module: secret/generate
    settings:
      store: {module: file, settings: {dir: %s}}
  probe:
    module: probe
    settings: {timeout: 1s, hosts: {app1: 127.0.0.1}}
  app:
    module: fake
    settings:
      state: %s
      kinds:
        service:
          fields: {enabled: bool}
secret_backends:
  file: {module: file, settings: {dir: %s}}
`, ledgerFile, secrets, filepath.Join(dir, "state.json"), secrets)), 0o644)
	os.MkdirAll(filepath.Join(dir, "intent"), 0o755)
	os.WriteFile(filepath.Join(dir, "intent", "main.yaml"), []byte(fmt.Sprintf(`resources:
  - type: tapes/asset
    id: tape-0001
  - type: tapes/asset
    id: tape-0002
  - type: gen/password
    id: db/app-password
    fields: {length: 40}
  - type: app/service
    id: web
    fields: {enabled: true}
    depends_on:
      - id: gen/password/db/app-password
      - when: 'observe(probe/tcp/app1:%s).reachable == true and observe(tapes/asset/tape-0001).since_verified > "1h"'
`, port)), 0o644)
	run := func(verb string) (int, string) {
		var out, errOut bytes.Buffer
		args := []string{verb, "--intent", filepath.Join(dir, "intent"), "--config", filepath.Join(dir, "config.yaml")}
		if verb == "reconcile" {
			args = append(args, "--record", filepath.Join(dir, "record"))
		}
		code := cli.Run(context.Background(), args, &out, &errOut, Options()...)
		return code, out.String() + errOut.String()
	}

	// plan は書かない。
	if code, out := run("plan"); code != cli.ExitOK && code != cli.ExitRemaining {
		t.Fatalf("exit=%d\n%s", code, out)
	}
	if _, err := os.Stat(filepath.Join(secrets, "db", "app-password")); err == nil {
		t.Fatal("plan が secret を作った")
	}
	// secret を作る。ポートが閉じている間、下流は待つ。台帳に無い tape-0002 はずれのまま。
	// provider のバージョンは受け入れてあるものとする（コアの不変条件 23）。
	testrecord.AcceptVersions(t, filepath.Join(dir, "intent"), filepath.Join(dir, "config.yaml"), filepath.Join(dir, "record"), Options()...)
	code, out := run("reconcile")
	b, err := os.ReadFile(filepath.Join(secrets, "db", "app-password"))
	if err != nil || len(strings.TrimSpace(string(b))) != 40 {
		t.Fatalf("secret を作らない: %v\nexit=%d\n%s", err, code, out)
	}
	if strings.Contains(out, strings.TrimSpace(string(b))) {
		t.Fatal("secret の値が出力に出た")
	}
	if code != cli.ExitRemaining || !strings.Contains(out, "tapes/asset/tape-0002") {
		t.Fatalf("exit=%d\n%s", code, out)
	}
	if st, _ := os.ReadFile(filepath.Join(dir, "state.json")); strings.Contains(string(st), "app/service/web") {
		t.Fatalf("到達できないのに下流を Apply した\n%s", out)
	}

	// ポートが開けば下流を Apply する。secret は作り直さない。
	ln, err = net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Skipf("同じポートを開き直せない: %v", err)
	}
	defer ln.Close()
	code, out = run("reconcile")
	if st, _ := os.ReadFile(filepath.Join(dir, "state.json")); !strings.Contains(string(st), "app/service/web") {
		t.Fatalf("到達できるのに下流を Apply しない: exit=%d\n%s", code, out)
	}
	if b2, _ := os.ReadFile(filepath.Join(secrets, "db", "app-password")); !bytes.Equal(b, b2) {
		t.Fatal("secret を作り直した")
	}
	if strings.Contains(out, strings.TrimSpace(string(b))) {
		t.Fatal("secret の値が出力に出た")
	}
}
