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

package load

import (
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/expand"
	"github.com/tjst-t/sakutei/v3/intent"
	"github.com/tjst-t/sakutei/v3/record"
)

// hashes は Expand の入力（intent のファイルの内容・外部入力）と出力のハッシュ（§3.8、
// E-J13・E-J9）。出力のハッシュが intent の revision（--expect-revision・audit の
// intent_revision）。出力は採番の値と secret の世代を差し込んだあとの宣言・Range・
// Policy（--policy-set で選んだ組）・Procedure・cycle の設定と、Unknown にした宣言・
// 宣言が欠けているかもしれない provider。plan と reconcile で同じものを Apply するかを比べるので、書いた場所（Origin）は
// 入れない（コメントや並べ替えで revision を変えない）。
func hashes(docs []intent.Document, inputs map[string]expand.ExternalInput, l *Loaded) record.Hashes {
	type doc struct {
		Path  string
		Value any
	}
	ds := make([]doc, 0, len(docs))
	for _, d := range docs {
		var v any
		if d.Root != nil {
			v = d.Root.Value()
		}
		ds = append(ds, doc{d.Path, v})
	}
	unknown := make([]string, 0, len(l.Unknown))
	for id := range l.Unknown {
		unknown = append(unknown, id.String())
	}
	sort.Strings(unknown)
	incomplete := sortedKeys(l.Incomplete)
	return record.Hashes{
		Intent: digest(ds),
		Inputs: digest(inputs),
		Output: digest(struct {
			Resources  []core.Resource
			Ranges     []core.Range
			Policies   []core.Policy
			Procedures []core.Procedure
			Cycle      core.CycleSettings
			Unknown    []string
			Incomplete []string
		}{l.Resources, l.Ranges, l.Policies, l.Procedures, l.Cycle, unknown, incomplete}),
	}
}

// digest は v を正規の形（map のキーは並べる・Origin を除く・Condition は書いたままの
// 式）にした JSON の sha256。
func digest(v any) string {
	data, err := json.Marshal(canonical(reflect.ValueOf(v)))
	if err != nil {
		data = []byte(fmt.Sprintf("%#v", err)) // canonical の値は必ず JSON にできる
	}
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

var (
	textMarshaler = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
	stringer      = reflect.TypeOf((*fmt.Stringer)(nil)).Elem()
)

// canonical は v を JSON にできる値（map・slice・数・文字列）にする。interface の値は
// String を持てばそれ（Condition は書いたままの式）、関数と channel は落とす。
func canonical(v reflect.Value) any {
	if !v.IsValid() {
		return nil
	}
	if v.Type().Implements(textMarshaler) && (v.Kind() != reflect.Pointer || !v.IsNil()) {
		if b, err := v.Interface().(encoding.TextMarshaler).MarshalText(); err == nil {
			return string(b)
		}
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}
		if e := v.Elem(); e.Type().Implements(stringer) && e.Kind() != reflect.String {
			return map[string]any{"type": e.Type().String(), "string": e.Interface().(fmt.Stringer).String()}
		}
		return canonical(v.Elem())
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return canonical(v.Elem())
	case reflect.Struct:
		out := map[string]any{}
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() || f.Name == "Origin" {
				continue
			}
			out[f.Name] = canonical(v.Field(i))
		}
		return out
	case reflect.Map:
		if v.IsNil() {
			return nil
		}
		out := make(map[string]any, v.Len())
		it := v.MapRange()
		for it.Next() {
			out[fmt.Sprint(it.Key().Interface())] = canonical(it.Value())
		}
		return out
	case reflect.Slice, reflect.Array:
		if v.Kind() == reflect.Slice && v.IsNil() {
			return nil
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = canonical(v.Index(i))
		}
		return out
	case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return nil
	case reflect.Float32, reflect.Float64:
		return fmt.Sprint(v.Float()) // NaN・Inf も JSON にできる形で
	}
	return v.Interface()
}
