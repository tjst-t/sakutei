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
package record_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tjst-t/sakutei/v3/record"
)

// commandFiles は commands/ のファイルの名前（「.」で始まるものも）。
func commandFiles(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, "commands"))
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// 書きかけの一時ファイル（「.」で始まる、空や途中のもの）があっても、cycle は読まずに
// 書き終えた頼みだけを読む（#245）。
func TestCommandsIgnoreHalfWritten(t *testing.T) {
	r := open(t)
	at := time.Date(2026, 11, 6, 1, 2, 3, 0, time.UTC)
	name, err := record.WriteCommand(r.Dir(), record.Command{Kind: "start", Procedure: "p", By: "alice", At: at})
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
		t.Fatalf("name = %q", name)
	}
	root := filepath.Join(r.Dir(), "commands")
	for n, data := range map[string]string{
		".20261106T010203.000000000-start-1.json": "",
		".20261106T010203.000000000-start-2.json": `{"kind": "sta`,
	} {
		if err := os.WriteFile(filepath.Join(root, n), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := r.Commands()
	if err != nil {
		t.Fatalf("Commands: %v", err)
	}
	if len(cs) != 1 || cs[0].File != name || cs[0].Procedure != "p" || cs[0].By != "alice" {
		t.Fatalf("Commands = %+v", cs)
	}
	for p := range record.RequestFiles(r.Dir()) {
		if strings.HasPrefix(filepath.Base(p), ".") {
			t.Fatalf("RequestFiles has %s", p)
		}
	}
}

// 最終の名前に付けるのは書き終えてから。付けるところで失敗すれば、最終の名前も一時
// ファイルも残さない（#245）。
func TestWriteCommandFailureLeavesNothing(t *testing.T) {
	r := open(t)
	var seen []byte
	defer record.SetCommandHooks(func(oldname, newname string) error {
		// 付ける時点で一時ファイルは書き終わっている。
		data, err := os.ReadFile(oldname)
		if err != nil {
			t.Fatal(err)
		}
		seen = data
		if !strings.HasPrefix(filepath.Base(oldname), ".") {
			t.Errorf("temp name = %s", oldname)
		}
		return errors.New("link failed")
	}, nil)()
	if _, err := record.WriteCommand(r.Dir(), record.Command{Kind: "cancel", RunID: "run-1", By: "bob", At: time.Now()}); err == nil {
		t.Fatal("WriteCommand succeeded")
	}
	if !strings.Contains(string(seen), `"run_id": "run-1"`) {
		t.Fatalf("temp content = %q", seen)
	}
	if files := commandFiles(t, r.Dir()); len(files) != 0 {
		t.Fatalf("commands/ = %v", files)
	}
}

// 最終の名前が既にあれば上書きせず、別の名前で書く（#245）。
func TestWriteCommandKeepsExisting(t *testing.T) {
	r := open(t)
	at := time.Date(2026, 11, 6, 1, 2, 3, 0, time.UTC)
	suffixes := []string{"1", "1", "2"}
	defer record.SetCommandHooks(nil, func() string {
		s := suffixes[0]
		suffixes = suffixes[1:]
		return s
	})()
	first, err := record.WriteCommand(r.Dir(), record.Command{Kind: "start", Procedure: "a", By: "alice", At: at})
	if err != nil {
		t.Fatal(err)
	}
	second, err := record.WriteCommand(r.Dir(), record.Command{Kind: "start", Procedure: "b", By: "alice", At: at})
	if err != nil {
		t.Fatal(err)
	}
	if first != "20261106T010203.000000000-start-1.json" || second != "20261106T010203.000000000-start-2.json" {
		t.Fatalf("names = %s, %s", first, second)
	}
	if len(suffixes) != 0 {
		t.Fatalf("suffixes left = %v", suffixes)
	}
	cs, err := r.Commands()
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 || cs[0].File != first || cs[0].Procedure != "a" || cs[1].File != second || cs[1].Procedure != "b" {
		t.Fatalf("Commands = %+v", cs)
	}
	if files := commandFiles(t, r.Dir()); len(files) != 2 {
		t.Fatalf("commands/ = %v", files)
	}
}
