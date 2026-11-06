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

package daemon

// SetBeforeEnd は cycle の終わりの確かめの前に f を呼ばせる。戻り値で元に戻す。
func SetBeforeEnd(f func()) (restore func()) {
	old := beforeEnd
	beforeEnd = f
	return func() { beforeEnd = old }
}
