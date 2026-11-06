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

package record

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const policySetFile = "policy_set.json"

// policySetOf は Record を進める daemon の Policy の組（§3.6・§3.9）。
type policySetOf struct {
	// PolicySet は --policy-set の名前。空は組を選ばない（policies: の全部）。
	PolicySet string `json:"policy_set"`
}

// PolicySet は Record を進める Policy の組を返す。claimed が false なら、まだどの組
// にも使われていない。
func PolicySet(dir string) (name string, claimed bool, err error) {
	data, err := os.ReadFile(filepath.Join(dir, policySetFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var v policySetOf
	if err := json.Unmarshal(data, &v); err != nil {
		return "", false, fmt.Errorf("Record の %s: %w", policySetFile, err)
	}
	return v.PolicySet, true, nil
}

// CheckPolicySet は Record が組 name の daemon のものかを確かめる。別の組のもの
// ならエラー。1 つの Record は 1 つの組の daemon だけが進める（観測だけの組の
// daemon と進める組の daemon が同じ通知の状態・marks を書き合わない、E-M5・N-M7）。
func CheckPolicySet(dir, name string) error {
	got, claimed, err := PolicySet(dir)
	if err != nil {
		return err
	}
	if claimed && got != name {
		return fmt.Errorf("Record %s は %s が使っている。%s には別の Record を使う（組を変えるなら、この Record を使う daemon を止めてから %s を消す）",
			dir, setLabel(got), setLabel(name), policySetFile)
	}
	return nil
}

// ClaimPolicySet は Record を組 name のものにする。ロックを持って呼ぶ。別の組の
// ものならエラー（CheckPolicySet）。
func (r *Record) ClaimPolicySet(name string) error {
	if err := CheckPolicySet(r.dir, name); err != nil {
		return err
	}
	if _, claimed, _ := PolicySet(r.dir); claimed {
		return nil
	}
	data, _ := json.Marshal(policySetOf{PolicySet: name})
	return writeFile(filepath.Join(r.dir, policySetFile), append(data, '\n'))
}

func setLabel(name string) string {
	if name == "" {
		return "--policy-set なしの daemon"
	}
	return fmt.Sprintf("組 %q の daemon", name)
}
