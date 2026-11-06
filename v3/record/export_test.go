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

// SetCommandHooks は WriteCommand の link と名前の末尾を差し替え、戻す関数を返す（テストだけ）。
func SetCommandHooks(link func(string, string) error, suffix func() string) (restore func()) {
	l, s := linkFile, commandSuffix
	if link != nil {
		linkFile = link
	}
	if suffix != nil {
		commandSuffix = suffix
	}
	return func() { linkFile, commandSuffix = l, s }
}
