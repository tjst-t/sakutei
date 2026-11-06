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

// Package intent は intent のディレクトリを読み、resources: と ranges: を
// Resource・Range にする（設計 §3.1・§3.2）。知らない field は読み込み時に
// エラーにする（不変条件 25、E-M3・N-M3）。
package intent

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tjst-t/sakutei/v3/condition"
	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/internal/yaml"
)

// Document は intent のファイル 1 つ。
type Document struct {
	Path string // intent のディレクトリからの相対のパス（診断に出す）
	Root *yaml.Node
}

// ReadFile はファイル 1 つを拡張子で YAML か JSON として読む。
func ReadFile(path string) (*yaml.Node, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var n *yaml.Node
	if strings.EqualFold(filepath.Ext(path), ".json") {
		n, err = yaml.ParseJSON(data)
	} else {
		n, err = yaml.Parse(data)
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return n, nil
}

// LoadDir は dir の下の *.yaml・*.yml・*.json を名前順に読む。"." で始まる
// ディレクトリ（.git など）は見ない。
func LoadDir(dir string) ([]Document, error) {
	st, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s はディレクトリでない", dir)
	}
	var paths []string
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != dir && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		switch strings.ToLower(filepath.Ext(p)) {
		case ".yaml", ".yml", ".json":
			paths = append(paths, p)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	docs := make([]Document, 0, len(paths))
	for _, p := range paths {
		n, err := ReadFile(p)
		if err != nil {
			return nil, err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			rel = p
		}
		docs = append(docs, Document{Path: filepath.ToSlash(rel), Root: n})
	}
	return docs, nil
}

// Decoded は intent から読んだ Resource・Range・Policy・Procedure。
type Decoded struct {
	Resources []core.Resource
	Ranges    []core.Range
	Policies  []core.Policy
	// PolicySets は daemon ごとに使う Policy の組（policy_sets:、§3.6）。
	PolicySets []core.PolicySet
	Procedures []core.Procedure
	Cycle      *core.CycleSettings // 書かなければ nil
	// Pools は採番のプール、Allocations は採番の結果のファイル（§3.8、N-B13）。
	Pools       []core.Pool
	Allocations []core.Allocation
	// Expand は使う Expand の並び（E-A11・N-A14）、Inputs は使う外部入力と欠けの
	// 目安（E-K3）。
	Expand []ExpandStep
	Inputs []InputSpec
}

// TopKeys は intent の最上位に書ける field（Expand のモジュールが読む field を除く）。
var TopKeys = []string{"resources", "ranges", "policies", "policy_sets", "procedures", "cycle", "pools", "allocations", "expand", "inputs"}

// Decode は 1 つの Document の最上位の field を読む。形の誤り・知らない field は
// 診断（Reject）にして返す。claimed は Expand のモジュールが読む最上位の field
// （network_policy: など）で、ここでは読まず、reject もしない。
func Decode(doc Document, claimed ...string) (Decoded, []core.Diagnostic) {
	d := &decoder{file: doc.Path}
	var out Decoded
	allowed := append(append([]string(nil), TopKeys...), claimed...)
	top := d.object(doc.Root, "", allowed...)
	if top == nil {
		return out, d.diags
	}
	d.extra(top, &out)
	if n := top["resources"]; n != nil {
		for i, item := range d.list(n, "resources") {
			if r, ok := d.resource(item, fmt.Sprintf("resources[%d]", i)); ok {
				out.Resources = append(out.Resources, r)
			}
		}
	}
	if n := top["ranges"]; n != nil {
		for i, item := range d.list(n, "ranges") {
			if r, ok := d.rangeOf(item, fmt.Sprintf("ranges[%d]", i)); ok {
				out.Ranges = append(out.Ranges, r)
			}
		}
	}
	if n := top["policies"]; n != nil {
		for i, item := range d.list(n, "policies") {
			if p, ok := d.policy(item, fmt.Sprintf("policies[%d]", i)); ok {
				out.Policies = append(out.Policies, p)
			}
		}
	}
	if n := top["policy_sets"]; n != nil {
		out.PolicySets = d.policySets(n, "policy_sets")
	}
	if n := top["procedures"]; n != nil {
		for i, item := range d.list(n, "procedures") {
			if p, ok := d.procedure(item, fmt.Sprintf("procedures[%d]", i)); ok {
				out.Procedures = append(out.Procedures, p)
			}
		}
	}
	if n := top["cycle"]; n != nil {
		out.Cycle = d.cycle(n, "cycle")
	}
	return out, d.diags
}

// cycle は daemon の cycle の設定を読む（E-J11・E-H1）。
func (d *decoder) cycle(n *yaml.Node, path string) *core.CycleSettings {
	obj := d.object(n, path, "interval", "stuck_after")
	if obj == nil {
		return nil
	}
	c := &core.CycleSettings{Interval: core.DefaultInterval, Origin: core.Origin{File: d.file, Line: n.Line}}
	if v := obj["interval"]; v != nil {
		if s, ok := d.str(v, path+".interval"); ok {
			iv, err := time.ParseDuration(s)
			if err != nil || iv < time.Second {
				d.reject(v, path+".interval", "1s 以上の長さを書く（例 60s）")
			} else {
				c.Interval = iv
			}
		}
	}
	if v := obj["stuck_after"]; v != nil {
		i, ok := v.Scalar.(int)
		if v.Kind != yaml.Scalar || !ok || i < 1 {
			d.reject(v, path+".stuck_after", "1 以上の整数を書く")
		} else {
			c.StuckAfter = i
		}
	}
	return c
}

type decoder struct {
	file  string
	diags []core.Diagnostic
}

func (d *decoder) reject(n *yaml.Node, target, format string, a ...any) {
	line := 0
	if n != nil {
		line = n.Line
	}
	d.diags = append(d.diags, core.Diagnostic{
		Severity: core.Reject,
		Origin:   core.Origin{File: d.file, Line: line},
		Target:   target,
		Message:  fmt.Sprintf(format, a...),
	})
}

// object はマップを読み、allowed に無いキーを reject する（不変条件 25 の「未知の
// field」、E-M3）。マップでなければ nil。
func (d *decoder) object(n *yaml.Node, path string, allowed ...string) map[string]*yaml.Node {
	if n.Kind != yaml.Map {
		d.reject(n, path, "マップを書く（%s が書かれている）", n.KindName())
		return nil
	}
	ok := make(map[string]bool, len(allowed))
	for _, a := range allowed {
		ok[a] = true
	}
	out := make(map[string]*yaml.Node, len(n.Keys))
	for _, k := range n.Keys {
		v := n.Map[k]
		if !ok[k] {
			d.reject(&yaml.Node{Line: n.LineOf(k)}, path, "知らない field %q（書ける field: %s）", k, strings.Join(allowed, ", "))
			continue
		}
		out[k] = v
	}
	return out
}

func (d *decoder) list(n *yaml.Node, path string) []*yaml.Node {
	if n.Kind != yaml.Seq {
		d.reject(n, path, "リストを書く（%s が書かれている）", n.KindName())
		return nil
	}
	return n.Seq
}

func (d *decoder) str(n *yaml.Node, path string) (string, bool) {
	if n == nil {
		return "", false
	}
	s, ok := n.Scalar.(string)
	if n.Kind != yaml.Scalar || !ok {
		d.reject(n, path, "文字列を書く")
		return "", false
	}
	return s, true
}

func (d *decoder) boolean(n *yaml.Node, path string) (bool, bool) {
	b, ok := n.Scalar.(bool)
	if n.Kind != yaml.Scalar || !ok {
		d.reject(n, path, "true か false を書く")
		return false, false
	}
	return b, true
}

// stringMap はラベル・List の引数のマップを読む。値は文字列・整数・真偽を
// 文字列にする。
func (d *decoder) stringMap(n *yaml.Node, path string) (map[string]string, bool) {
	if n.Kind != yaml.Map {
		d.reject(n, path, "マップを書く（%s が書かれている）", n.KindName())
		return nil, false
	}
	out := make(map[string]string, len(n.Keys))
	good := true
	for _, k := range n.Keys {
		v := n.Map[k]
		switch s := v.Scalar.(type) {
		case string:
			out[k] = s
		case int, bool:
			out[k] = fmt.Sprint(s)
		default:
			d.reject(v, path+"."+k, "文字列を書く（%s が書かれている）", v.KindName())
			good = false
		}
	}
	return out, good
}

func (d *decoder) resource(n *yaml.Node, path string) (core.Resource, bool) {
	obj := d.object(n, path, "type", "id", "ensure", "labels", "fields", "depends_on", "apply", "reason")
	if obj == nil {
		return core.Resource{}, false
	}
	before := len(d.diags)
	r := core.Resource{Origin: core.Origin{File: d.file, Line: n.Line}}
	typ, ok := d.str(obj["type"], path+".type")
	if obj["type"] == nil {
		d.reject(n, path, "type を書く")
	} else if ok {
		if err := core.ParseType(typ); err != nil {
			d.reject(obj["type"], path+".type", "%v", err)
		}
	}
	name, _ := d.str(obj["id"], path+".id")
	if obj["id"] == nil {
		d.reject(n, path, "id を書く")
	}
	r.ID = core.ID{Type: typ, Name: name}
	target := path
	if typ != "" && name != "" {
		target = r.ID.String()
	}
	if v := obj["ensure"]; v != nil {
		s, ok := d.str(v, target+".ensure")
		switch {
		case !ok:
		case s == "present":
		case s == "absent":
			r.Ensure = core.EnsureAbsent
		default:
			d.reject(v, target, "ensure は present か absent（%q が書かれている）", s)
		}
	}
	if v := obj["labels"]; v != nil {
		r.Labels, _ = d.stringMap(v, target+".labels")
	}
	if v := obj["fields"]; v != nil {
		if v.Kind != yaml.Map {
			d.reject(v, target+".fields", "マップを書く（%s が書かれている）", v.KindName())
		} else {
			r.Fields = core.Fields(v.Value().(map[string]any))
		}
	}
	if v := obj["depends_on"]; v != nil {
		for i, dn := range d.list(v, target+".depends_on") {
			if dep, ok := d.dependency(dn, fmt.Sprintf("%s.depends_on[%d]", target, i)); ok {
				r.DependsOn = append(r.DependsOn, dep)
			}
		}
	}
	if v := obj["apply"]; v != nil {
		r.Apply = d.applyOptions(v, target+".apply")
	}
	if v := obj["reason"]; v != nil {
		r.Reason, _ = d.str(v, target+".reason")
	}
	return r, len(d.diags) == before
}

// applyOptions は apply を読む（§3.1）。今あるのは transaction だけ
// （E-B3・E-B8・E-B9・N-B2・N-B9）。
func (d *decoder) applyOptions(n *yaml.Node, path string) *core.ApplyOptions {
	obj := d.object(n, path, "transaction")
	if obj == nil {
		return nil
	}
	tn := obj["transaction"]
	if tn == nil {
		d.reject(n, path, "transaction を書く")
		return nil
	}
	tp := path + ".transaction"
	tobj := d.object(tn, tp, "group", "timeout", "confirm")
	if tobj == nil {
		return nil
	}
	t := &core.TxnSpec{Timeout: core.DefaultTxnTimeout}
	if x := tobj["group"]; x != nil {
		if s, ok := d.str(x, tp+".group"); ok {
			if !validName(s) {
				d.reject(x, tp+".group", "group の名前は英数字・-・_ で書く（%q が書かれている）", s)
			}
			t.Group = s
		}
	}
	if x := tobj["timeout"]; x != nil {
		// check は timeout の半分まで。相手の時間切れは秒で仕掛けるので 2 秒以上（E-B3）。
		if v := d.positiveDuration(x, tp+".timeout"); v > 0 {
			if v < 2*time.Second {
				d.reject(x, tp+".timeout", "2s 以上を書く（check は半分まで）")
			}
			t.Timeout = v
		}
	}
	if x := tobj["confirm"]; x != nil {
		for i, cn := range d.list(x, tp+".confirm") {
			cp := fmt.Sprintf("%s.confirm[%d]", tp, i)
			cobj := d.object(cn, cp, "phase", "when")
			if cobj == nil {
				continue
			}
			var c core.Confirm
			if y := cobj["phase"]; y != nil {
				switch s, _ := d.str(y, cp+".phase"); s {
				case "before":
					c.Phase = core.ConfirmBefore
				case "after":
					c.Phase = core.ConfirmAfter
				default:
					d.reject(y, cp+".phase", "phase は before か after（%q が書かれている）", s)
				}
			} else {
				d.reject(cn, cp, "phase を書く（before か after）")
			}
			if s := d.expr(cobj["when"], cp+".when"); s != "" {
				cond, err := condition.Parse(s)
				if err != nil {
					d.reject(cobj["when"], cp+".when", "%v", err)
				}
				c.When = cond
			} else if cobj["when"] == nil {
				d.reject(cn, cp, "when を書く")
			}
			if c.When != nil {
				t.Confirm = append(t.Confirm, c)
			}
		}
	}
	return &core.ApplyOptions{Transaction: t}
}

// dependency は depends_on の 1 件を読む（§3.5）。id（名指しの上流、E-J7）と
// when（観測で待つ条件、E-C4・N-C8・N-J5）の少なくとも一方を書く。on_unknown は
// when と一緒に書く（N-H6）。
func (d *decoder) dependency(n *yaml.Node, path string) (core.Dependency, bool) {
	var dep core.Dependency
	obj := d.object(n, path, "id", "when", "on_unknown")
	if obj == nil {
		return dep, false
	}
	before := len(d.diags)
	if x := obj["id"]; x != nil {
		if s, ok := d.str(x, path+".id"); ok {
			ref, err := core.ParseRef(s)
			if err != nil {
				d.reject(x, path, "%v", err)
			}
			dep.On = ref
		}
	}
	if x := obj["when"]; x != nil {
		if s, ok := d.str(x, path+".when"); ok {
			c, err := condition.Parse(s)
			if err != nil {
				d.reject(x, path+".when", "%v", err)
			} else {
				dep.When = c
			}
		}
	}
	if x := obj["on_unknown"]; x != nil {
		if s, ok := d.str(x, path+".on_unknown"); ok {
			disp, err := core.ParseDisposition(s)
			if err != nil {
				d.reject(x, path+".on_unknown", "%v", err)
			}
			dep.OnUnknown = disp
		}
		if obj["when"] == nil {
			d.reject(x, path+".on_unknown", "on_unknown は when と一緒に書く")
		}
	}
	if obj["id"] == nil && obj["when"] == nil {
		d.reject(n, path, "id か when を書く")
	}
	return dep, len(d.diags) == before
}

func (d *decoder) rangeOf(n *yaml.Node, path string) (core.Range, bool) {
	obj := d.object(n, path, "provider", "args", "labels", "prune", "max_drop", "external_owners")
	if obj == nil {
		return core.Range{}, false
	}
	before := len(d.diags)
	r := core.Range{MaxDrop: core.DefaultMaxDrop, Origin: core.Origin{File: d.file, Line: n.Line}}
	if obj["provider"] == nil {
		d.reject(n, path, "provider を書く")
	} else {
		r.Provider, _ = d.str(obj["provider"], path+".provider")
	}
	if v := obj["args"]; v != nil {
		r.Args, _ = d.stringMap(v, path+".args")
	}
	if v := obj["labels"]; v != nil {
		r.Labels, _ = d.stringMap(v, path+".labels")
	}
	if v := obj["prune"]; v != nil {
		r.Prune, _ = d.boolean(v, path+".prune")
	}
	if v := obj["max_drop"]; v != nil {
		if p, ok := percent(v); ok {
			r.MaxDrop = p
		} else {
			d.reject(v, path+".max_drop", "0%% から 100%% の百分率を書く（例 50%%）")
		}
	}
	if v := obj["external_owners"]; v != nil {
		for i, en := range d.list(v, path+".external_owners") {
			ep := fmt.Sprintf("%s.external_owners[%d]", path, i)
			eobj := d.object(en, ep, "owner", "id", "id_prefix", "reason")
			if eobj == nil {
				continue
			}
			var e core.Exclusion
			if x := eobj["owner"]; x != nil {
				e.Owner, _ = d.str(x, ep+".owner")
			}
			if x := eobj["id"]; x != nil {
				e.ID, _ = d.str(x, ep+".id")
			}
			if x := eobj["id_prefix"]; x != nil {
				e.IDPrefix, _ = d.str(x, ep+".id_prefix")
			}
			if x := eobj["reason"]; x != nil {
				e.Reason, _ = d.str(x, ep+".reason")
			}
			// 誰のものか・なぜ触らないかを残す（E-D2・E-T2）。
			if e.Owner == "" {
				d.reject(en, ep, "owner を書く")
			}
			if e.Reason == "" {
				d.reject(en, ep, "reason を書く")
			}
			// 全部を外す除外は reject する（不変条件 25、E-D2）。
			switch {
			case e.ID == "" && e.IDPrefix == "":
				d.reject(en, ep, "id か id_prefix を書く（空の除外は Range の全部を外す）")
			case e.ID != "" && e.IDPrefix != "":
				d.reject(en, ep, "id と id_prefix はどちらか 1 つ")
			}
			r.ExternalOwners = append(r.ExternalOwners, e)
		}
	}
	return r, len(d.diags) == before
}

// policy は Policy を読む（§3.6）。select・mode・budget・approval・applicant。
func (d *decoder) policy(n *yaml.Node, path string) (core.Policy, bool) {
	obj := d.object(n, path, "name", "select", "mode", "budget", "approval", "applicant", "windows", "allow", "reason", "observe_every")
	if obj == nil {
		return core.Policy{}, false
	}
	before := len(d.diags)
	p := core.Policy{Origin: core.Origin{File: d.file, Line: n.Line}}
	if obj["name"] == nil {
		d.reject(n, path, "name を書く")
	} else if s, ok := d.str(obj["name"], path+".name"); ok {
		if s == "" {
			d.reject(obj["name"], path+".name", "空でない名前を書く")
		}
		p.Name = s
		path = "policy " + s
	}
	if v := obj["select"]; v == nil {
		d.reject(n, path, "select を書く（全部を対象にするなら {all: true}）")
	} else {
		p.Select = d.selector(v, path+".select")
	}
	if v := obj["mode"]; v != nil {
		switch s, _ := d.str(v, path+".mode"); s {
		case "apply":
		case "report":
			p.Mode = core.ModeReport
		default:
			d.reject(v, path+".mode", "mode は apply か report（%q が書かれている）", s)
		}
	}
	if v := obj["budget"]; v != nil {
		p.Budget = d.budget(v, path+".budget")
	}
	if v := obj["approval"]; v != nil {
		p.Approval = d.approval(v, path+".approval")
	}
	if v := obj["applicant"]; v != nil {
		p.Applicant, _ = d.str(v, path+".applicant")
		if obj["approval"] == nil {
			d.reject(v, path+".applicant", "applicant は approval と一緒に書く")
		}
	}
	if v := obj["windows"]; v != nil {
		for i, x := range d.list(v, path+".windows") {
			s, ok := d.str(x, fmt.Sprintf("%s.windows[%d]", path, i))
			if !ok {
				continue
			}
			w, err := core.ParseWindow(s)
			if err != nil {
				d.reject(x, path+".windows", "%v", err)
				continue
			}
			p.Windows = append(p.Windows, w)
		}
	}
	if v := obj["reason"]; v != nil {
		p.Reason, _ = d.str(v, path+".reason")
	}
	// 観測の間引き（E-N2）。1 は毎 cycle。
	if v := obj["observe_every"]; v != nil {
		if i, ok := v.Scalar.(int); v.Kind != yaml.Scalar || !ok || i < 1 {
			d.reject(v, path+".observe_every", "1 以上の整数（cycle の数）を書く")
		} else {
			p.ObserveEvery = i
		}
	}
	if v := obj["allow"]; v != nil {
		p.Allow = d.allow(v, path+".allow")
		// allow は budget の外の別の枠。方針（mode・budget）を持たない（E-J2）。
		for _, k := range []string{"mode", "budget", "observe_every"} {
			if obj[k] != nil {
				d.reject(obj[k], path+"."+k, "allow の Policy に %s は書けない（対象の変更の方針はほかの Policy に書く）", k)
			}
		}
		// 全部に allow を開かない（宣言の外の暴発を止める、E-J2）。
		if p.Select.All {
			d.reject(obj["select"], path+".select", "allow の Policy の select に all は書けない（type かラベルで絞る）")
		}
	}
	if a := p.Approval; a != nil && p.Allow == nil {
		if a.CoolingOff > 0 {
			d.reject(obj["approval"], path+".approval.cooling_off", "cooling_off は allow の Policy にだけ書ける")
		} else if a.N == 0 {
			d.reject(obj["approval"], path+".approval", "quorum（{n: 承認者の数, of: [承認者]}）を書く")
		}
	}
	// 申請者が分からない依頼は申請者≠承認者を確かめられない（E-L2・N-L2）。
	if p.Approval != nil && p.Approval.Separation && p.Applicant == "" {
		d.reject(obj["approval"], path+".approval", "separation: true には applicant（申請者）を書く")
	}
	return p, len(d.diags) == before
}

// policySets は Policy の組を読む（§3.6、E-M5・N-M7・E-S5・E-J11）。組の名前 →
// その組で使う Policy の並び。並びには policies: の Policy の名前か、その組だけで
// 使う Policy をその場で書く。
//
//	policy_sets:
//	  observer: [default, {name: all-report, select: {all: true}, mode: report}]
func (d *decoder) policySets(n *yaml.Node, path string) []core.PolicySet {
	if n.Kind != yaml.Map {
		d.reject(n, path, "マップを書く（組の名前 → Policy の並び。%s が書かれている）", n.KindName())
		return nil
	}
	var out []core.PolicySet
	for _, name := range n.Keys {
		v := n.Map[name]
		at := path + "." + name
		if !validName(name) {
			d.reject(&yaml.Node{Line: n.LineOf(name)}, at, "組の名前 %q は英数字で始め、英数字と ._@- だけを使う", name)
			continue
		}
		set := core.PolicySet{Name: name, Origin: core.Origin{File: d.file, Line: n.LineOf(name)}}
		items := d.list(v, at)
		if v.Kind == yaml.Seq && len(items) == 0 {
			d.reject(v, at, "組に Policy を 1 つ以上書く")
		}
		ok := true
		for i, item := range items {
			ipath := fmt.Sprintf("%s[%d]", at, i)
			m := core.PolicySetMember{Origin: core.Origin{File: d.file, Line: item.Line}}
			if item.Kind == yaml.Map {
				p, good := d.policy(item, ipath)
				if !good {
					ok = false
					continue
				}
				m.Policy = &p
			} else {
				s, good := d.str(item, ipath)
				if !good {
					ok = false
					continue
				}
				if s == "" {
					d.reject(item, ipath, "policies: の Policy の名前か、Policy のマップを書く")
					ok = false
					continue
				}
				m.Ref = s
			}
			set.Members = append(set.Members, m)
		}
		if ok && len(set.Members) > 0 {
			out = append(out, set)
		}
	}
	return out
}

// allow は Policy の allow を読む（§3.6、E-J2・E-A9・N-J2）。
//
//	allow: {kind: reimage, max_count: 48}
func (d *decoder) allow(n *yaml.Node, path string) *core.Allow {
	obj := d.object(n, path, "kind", "max_count")
	if obj == nil {
		return nil
	}
	a := &core.Allow{}
	if v := obj["kind"]; v == nil {
		d.reject(n, path, "kind（delete・update・create・reimage・destructive）を書く")
	} else if s, ok := d.str(v, path+".kind"); ok {
		for _, k := range core.AllowKinds {
			if string(k) == s {
				a.Kind = k
			}
		}
		if a.Kind == "" {
			d.reject(v, path+".kind", "kind は delete・update・create・reimage・destructive（%q が書かれている）", s)
		}
	}
	if v := obj["max_count"]; v == nil {
		d.reject(n, path, "max_count（window の全体で通す数）を書く")
	} else if i, ok := v.Scalar.(int); v.Kind != yaml.Scalar || !ok || i < 1 {
		d.reject(v, path+".max_count", "1 以上の整数を書く")
	} else {
		a.MaxCount = i
	}
	return a
}

// approval は承認の要件を読む（§3.6、E-L2・N-L2）。
//
//	approval: {quorum: {n: 2, of: [alice, bob, carol]}, separation: true, timeout: 24h}
func (d *decoder) approval(n *yaml.Node, path string) *core.Approval {
	obj := d.object(n, path, "quorum", "separation", "timeout", "cooling_off")
	if obj == nil {
		return nil
	}
	a := &core.Approval{}
	if v := obj["cooling_off"]; v != nil {
		a.CoolingOff = d.positiveDuration(v, path+".cooling_off")
	}
	if q := obj["quorum"]; q == nil {
		// cooling_off だけの承認（承認者を置かない allow、E-J2）。allow でない Policy と
		// Procedure の gate では呼び出し元が reject する。
		if obj["cooling_off"] == nil {
			d.reject(n, path, "quorum（{n: 承認者の数, of: [承認者]}）を書く")
		}
	} else if qo := d.object(q, path+".quorum", "n", "of"); qo != nil {
		if v := qo["of"]; v == nil {
			d.reject(q, path+".quorum", "of（承認者の一覧）を書く")
		} else {
			for i, x := range d.list(v, path+".quorum.of") {
				name, ok := d.str(x, fmt.Sprintf("%s.quorum.of[%d]", path, i))
				if !ok {
					continue
				}
				switch {
				case !validName(name):
					d.reject(x, path+".quorum.of", "承認者の名前 %q に使えない文字がある（英数字と . _ @ -）", name)
				case contains(a.Of, name):
					d.reject(x, path+".quorum.of", "承認者 %q が 2 回書かれている", name)
				default:
					a.Of = append(a.Of, name)
				}
			}
		}
		if v := qo["n"]; v == nil {
			d.reject(q, path+".quorum", "n（数える承認者の数）を書く")
		} else if i, ok := v.Scalar.(int); v.Kind != yaml.Scalar || !ok || i < 1 {
			d.reject(v, path+".quorum.n", "1 以上の整数を書く")
		} else if len(a.Of) > 0 && i > len(a.Of) {
			d.reject(v, path+".quorum.n", "n %d が of の %d 人より多い（満たせない）", i, len(a.Of))
		} else {
			a.N = i
		}
	}
	if v := obj["separation"]; v != nil {
		a.Separation, _ = d.boolean(v, path+".separation")
	}
	if v := obj["timeout"]; v != nil {
		a.Timeout = d.positiveDuration(v, path+".timeout")
	}
	return a
}

func (d *decoder) positiveDuration(n *yaml.Node, path string) time.Duration {
	s, ok := d.str(n, path)
	if !ok {
		return 0
	}
	v, err := time.ParseDuration(s)
	if err != nil || v <= 0 {
		d.reject(n, path, "正の長さを書く（例 24h）")
		return 0
	}
	return v
}

// procedure は Procedure を読む（§3.7）。
func (d *decoder) procedure(n *yaml.Node, path string) (core.Procedure, bool) {
	obj := d.object(n, path, "name", "target", "trigger", "drift_fields", "precondition", "done_when", "invariant",
		"steps", "concurrency", "on_failure", "disruption", "timeout")
	if obj == nil {
		return core.Procedure{}, false
	}
	before := len(d.diags)
	p := core.Procedure{Concurrency: 1, Origin: core.Origin{File: d.file, Line: n.Line}}
	if obj["name"] == nil {
		d.reject(n, path, "name を書く")
	} else if s, ok := d.str(obj["name"], path+".name"); ok {
		if !validName(s) {
			d.reject(obj["name"], path+".name", "名前 %q に使えない文字がある（英数字と . _ @ -）", s)
		}
		p.Name = s
		path = "procedure " + s
	}
	if v := obj["target"]; v == nil {
		d.reject(n, path, "target を書く（{type: <provider>/<type>, id: 名前} か {type: …, select: {labels: …}}）")
	} else if to := d.object(v, path+".target", "type", "id", "select"); to != nil {
		if x := to["type"]; x == nil {
			d.reject(v, path+".target", "type を書く")
		} else if t, ok := d.str(x, path+".target.type"); ok {
			if err := core.ParseType(t); err != nil {
				d.reject(x, path+".target.type", "%v", err)
			}
			p.Target.Type = t
		}
		if x := to["id"]; x != nil {
			p.Target.ID, _ = d.str(x, path+".target.id")
		}
		if x := to["select"]; x != nil {
			if so := d.object(x, path+".target.select", "labels"); so != nil && so["labels"] != nil {
				p.Target.Labels, _ = d.stringMap(so["labels"], path+".target.select.labels")
			}
			if len(p.Target.Labels) == 0 {
				d.reject(x, path+".target.select", "labels を書く")
			}
		}
		if (to["id"] == nil) == (to["select"] == nil) {
			d.reject(v, path+".target", "id か select のどちらか 1 つを書く")
		}
	}
	switch v := obj["trigger"]; {
	case v == nil:
		d.reject(n, path, "trigger を書く（on_drift・manual・before_delete・{policy: 名前}）")
	case v.Kind == yaml.Map:
		// Policy の allow が開いたときだけ起こす（E-A9・N-A12）。
		if to := d.object(v, path+".trigger", "policy"); to != nil {
			if to["policy"] == nil {
				d.reject(v, path+".trigger", "policy（allow の Policy の名前）を書く")
			} else if s, ok := d.str(to["policy"], path+".trigger.policy"); ok {
				p.Trigger.Kind, p.Trigger.Policy = core.TriggerPolicy, s
			}
		}
	default:
		switch s, _ := d.str(v, path+".trigger"); s {
		case "on_drift":
			p.Trigger.Kind = core.TriggerOnDrift
		case "manual":
			p.Trigger.Kind = core.TriggerManual
		case "before_delete":
			p.Trigger.Kind = core.TriggerBeforeDelete
		default:
			d.reject(v, path+".trigger", "trigger は on_drift・manual・before_delete・{policy: 名前} のどれか（%q が書かれている）", s)
		}
	}
	if v := obj["drift_fields"]; v != nil {
		for i, x := range d.list(v, path+".drift_fields") {
			if f, ok := d.str(x, fmt.Sprintf("%s.drift_fields[%d]", path, i)); ok {
				p.Trigger.Fields = append(p.Trigger.Fields, f)
			}
		}
	}
	if p.Trigger.Kind == core.TriggerOnDrift && obj["trigger"] != nil && len(p.Trigger.Fields) == 0 {
		d.reject(n, path, "trigger: on_drift には drift_fields を書く")
	}
	if p.Trigger.Kind != core.TriggerOnDrift && obj["drift_fields"] != nil {
		d.reject(obj["drift_fields"], path+".drift_fields", "drift_fields は trigger: on_drift と一緒に書く")
	}
	p.Precondition = d.expr(obj["precondition"], path+".precondition")
	p.DoneWhen = d.expr(obj["done_when"], path+".done_when")
	p.Invariant = d.expr(obj["invariant"], path+".invariant")
	if v := obj["concurrency"]; v != nil {
		i, ok := v.Scalar.(int)
		if v.Kind != yaml.Scalar || !ok || i < 1 {
			d.reject(v, path+".concurrency", "1 以上の整数を書く")
		} else {
			p.Concurrency = i
		}
	}
	var rollback *yaml.Node
	if v := obj["on_failure"]; v != nil {
		// halt（既定）か、rollback の step を流してから halt する（E-F2）。
		if v.Kind == yaml.Map {
			if o := d.object(v, path+".on_failure", "rollback"); o != nil {
				if rollback = o["rollback"]; rollback == nil {
					d.reject(v, path+".on_failure", "rollback（失敗したときに流す step）を書く")
				}
			}
		} else if s, _ := d.str(v, path+".on_failure"); s != "halt" {
			d.reject(v, path+".on_failure", "on_failure は halt か {rollback: [step…]}（%q が書かれている）", s)
		}
	}
	if v := obj["disruption"]; v != nil {
		p.Disruption = d.disruption(v, path+".disruption")
	}
	if v := obj["timeout"]; v != nil {
		p.Timeout = d.positiveDuration(v, path+".timeout")
	}
	// step の名前は rollback の step と合わせて 1 つ（gate の承認の依頼の ID に使う）。
	names := map[string]bool{}
	steps := func(v *yaml.Node, at, prefix string) []core.Step {
		var out []core.Step
		for i, sn := range d.list(v, at) {
			st, ok := d.step(sn, fmt.Sprintf("%s[%d]", at, i), i)
			if !ok {
				continue
			}
			if sn.Kind == yaml.Map && sn.Map["name"] == nil {
				st.Name = prefix + st.Name
			}
			if names[st.Name] {
				d.reject(sn, at, "step の名前 %q が 2 回ある（rollback の step を含めて 1 つ）", st.Name)
			}
			names[st.Name] = true
			out = append(out, st)
		}
		if len(out) == 0 && v.Kind == yaml.Seq {
			d.reject(v, at, "step を 1 つ以上書く")
		}
		return out
	}
	if v := obj["steps"]; v == nil {
		d.reject(n, path, "steps を書く")
	} else {
		p.Steps = steps(v, path+".steps", "")
	}
	if rollback != nil {
		p.Rollback = steps(rollback, path+".on_failure.rollback", "rollback-")
	}
	// 人の作業は観測で閉じる。人の「やった」は閉じる根拠にしない（E-A6・E-Q3）。
	for _, st := range append(append([]core.Step(nil), p.Steps...), p.Rollback...) {
		if st.Kind == core.StepManual && p.DoneWhen == "" {
			d.reject(n, path, "manual の step には done_when を書く（人の作業は観測で閉じる）")
			break
		}
	}
	// allow の枠を使って起こす Procedure は、済んだかを観測で決める。Record を失っても
	// 二度起こさない（不変条件 18、E-A9）。
	if p.Trigger.Kind == core.TriggerPolicy && p.DoneWhen == "" {
		d.reject(n, path, "trigger: {policy: …} には done_when を書く（済んだ対象に枠を使って起こし直さない）")
	}
	return p, len(d.diags) == before
}

// disruption は Procedure の disruption を読む（E-J8・E-H6・N-J8）。
func (d *decoder) disruption(n *yaml.Node, path string) *core.Disruption {
	o := d.object(n, path, "estimate", "affects", "notify_before")
	if o == nil {
		return nil
	}
	out := &core.Disruption{}
	if x := o["estimate"]; x == nil {
		d.reject(n, path, "estimate（止まる時間の見積もり）を書く")
	} else {
		out.Estimate = d.positiveDuration(x, path+".estimate")
	}
	if x := o["affects"]; x == nil {
		d.reject(n, path, "affects（下流への影響）を書く")
	} else if s, ok := d.str(x, path+".affects"); ok {
		if strings.TrimSpace(s) == "" {
			d.reject(x, path+".affects", "影響を書く")
		}
		out.Affects = s
	}
	if x := o["notify_before"]; x != nil {
		out.NotifyBefore = d.positiveDuration(x, path+".notify_before")
	}
	return out
}

func (d *decoder) expr(n *yaml.Node, path string) string {
	if n == nil {
		return ""
	}
	s, ok := d.str(n, path)
	if !ok {
		return ""
	}
	if strings.TrimSpace(s) == "" {
		d.reject(n, path, "式を書く")
	}
	return s
}

var stepKinds = []string{"apply", "invoke", "exec", "wait", "manual", "gate", "policy"}

// step は Procedure の step を読む。apply・invoke・exec・wait・manual・gate・policy のどれか 1 つ。
func (d *decoder) step(n *yaml.Node, path string, i int) (core.Step, bool) {
	obj := d.object(n, path, append([]string{"name", "skip_if", "critical"}, stepKinds...)...)
	if obj == nil {
		return core.Step{}, false
	}
	before := len(d.diags)
	st := core.Step{Name: fmt.Sprint(i + 1)}
	if v := obj["name"]; v != nil {
		if s, ok := d.str(v, path+".name"); ok {
			if !validName(s) {
				d.reject(v, path+".name", "名前 %q に使えない文字がある（英数字と . _ @ -）", s)
			}
			st.Name = s
		}
	}
	st.SkipIf = d.expr(obj["skip_if"], path+".skip_if")
	if v := obj["critical"]; v != nil {
		st.Critical, _ = d.boolean(v, path+".critical")
	}
	var kinds []string
	for _, k := range stepKinds {
		if obj[k] != nil {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) != 1 {
		d.reject(n, path, "step は %s のどれか 1 つを書く", strings.Join(stepKinds, "・"))
		return st, false
	}
	v := obj[kinds[0]]
	p := path + "." + kinds[0]
	switch kinds[0] {
	case "apply":
		st.Kind = core.StepApply
		if r, ok := d.resource(v, p); ok {
			if len(r.DependsOn) > 0 {
				d.reject(v, p, "Procedure の apply に depends_on は書けない（順序は step の並び）")
			}
			st.Apply = &r
		}
	case "invoke":
		st.Kind = core.StepInvoke
		if o := d.object(v, p, "op", "args"); o != nil {
			if o["op"] == nil {
				d.reject(v, p, "op を書く")
			} else {
				st.Op, _ = d.str(o["op"], p+".op")
			}
			if a := o["args"]; a != nil {
				if a.Kind != yaml.Map {
					d.reject(a, p+".args", "マップを書く")
				} else {
					st.Args = core.Fields(a.Value().(map[string]any))
				}
			}
		}
	case "exec":
		// 外のコマンドの在りかは接続設定の commands。intent は名前と引数だけ（N-T3・E-T1）。
		st.Kind = core.StepExec
		st.Timeout = core.DefaultExecTimeout
		if o := d.object(v, p, "command", "args", "timeout"); o != nil {
			if o["command"] == nil {
				d.reject(v, p, "command（接続設定の commands の名前）を書く")
			} else if s, ok := d.str(o["command"], p+".command"); ok {
				st.Command = s
			}
			if a := o["args"]; a != nil {
				for i, x := range d.list(a, p+".args") {
					if s, ok := d.str(x, fmt.Sprintf("%s.args[%d]", p, i)); ok {
						st.CommandArgs = append(st.CommandArgs, s)
					}
				}
			}
			if x := o["timeout"]; x != nil {
				st.Timeout = d.positiveDuration(x, p+".timeout")
			}
		}
	case "wait":
		st.Kind = core.StepWait
		if o := d.object(v, p, "when", "for", "timeout"); o != nil {
			st.When = d.expr(o["when"], p+".when")
			if x := o["for"]; x != nil {
				st.For = d.positiveDuration(x, p+".for")
			}
			if x := o["timeout"]; x != nil {
				st.Timeout = d.positiveDuration(x, p+".timeout")
			}
			if (o["when"] == nil) == (o["for"] == nil) {
				d.reject(v, p, "when か for のどちらか 1 つを書く")
			}
		}
	case "manual":
		st.Kind = core.StepManual
		if o := d.object(v, p, "instruction", "url", "timeout"); o != nil {
			if o["instruction"] == nil {
				d.reject(v, p, "instruction（人への頼み）を書く")
			} else {
				st.Instruction, _ = d.str(o["instruction"], p+".instruction")
			}
			if x := o["url"]; x != nil {
				st.URL, _ = d.str(x, p+".url")
			}
			if x := o["timeout"]; x != nil {
				st.Timeout = d.positiveDuration(x, p+".timeout")
			}
		}
	case "gate":
		st.Kind = core.StepGate
		if o := d.object(v, p, "approval", "timeout"); o != nil {
			if o["approval"] == nil {
				d.reject(v, p, "approval を書く")
			} else {
				st.Gate = d.approval(o["approval"], p+".approval")
				if st.Gate != nil && (st.Gate.CoolingOff > 0 || st.Gate.N == 0) {
					d.reject(o["approval"], p+".approval", "Procedure の gate には quorum を書く（cooling_off は allow の Policy だけ）")
				}
			}
			if x := o["timeout"]; x != nil {
				t := d.positiveDuration(x, p+".timeout")
				if st.Gate != nil {
					if st.Gate.Timeout != 0 {
						d.reject(x, p+".timeout", "timeout は gate か approval のどちらか一方に書く")
					}
					st.Gate.Timeout = t
				}
			}
		}
	case "policy":
		st.Kind = core.StepPolicy
		if o := d.object(v, p, "select", "mode", "reason"); o != nil {
			pol := core.Policy{Name: "step " + st.Name, Mode: core.ModeReport, Origin: core.Origin{File: d.file, Line: v.Line}}
			if o["select"] == nil {
				d.reject(v, p, "select を書く")
			} else {
				pol.Select = d.selector(o["select"], p+".select")
			}
			// Procedure の間だけ締める。緩める向きには効かない（不変条件 19）。
			if x := o["mode"]; x == nil {
				d.reject(v, p, "mode: report を書く")
			} else if s, _ := d.str(x, p+".mode"); s != "report" {
				d.reject(x, p+".mode", "Procedure の step の policy は mode: report だけ（%q が書かれている）", s)
			}
			if x := o["reason"]; x != nil {
				pol.Reason, _ = d.str(x, p+".reason")
			}
			st.Policy = &pol
		}
	}
	if st.Critical && !st.Kind.Writes() {
		d.reject(obj["critical"], path+".critical", "critical は apply・invoke・exec の step にだけ書ける")
	}
	return st, len(d.diags) == before
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]*$`)

// validName は Record のファイル名にする名前（Procedure・step・承認者）に使える文字か。
func validName(s string) bool { return nameRe.MatchString(s) && len(s) <= 100 }

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// selector は select を読む。何も対象にしない select は reject する（E-M2）。
func (d *decoder) selector(n *yaml.Node, path string) core.Selector {
	var s core.Selector
	obj := d.object(n, path, "all", "type", "types", "labels")
	if obj == nil {
		return s
	}
	if v := obj["all"]; v != nil {
		if b, ok := d.boolean(v, path+".all"); ok {
			if !b {
				d.reject(v, path+".all", "all は true だけを書く（絞るなら type・labels）")
			}
			s.All = b
		}
	}
	addType := func(v *yaml.Node, p string) {
		t, ok := d.str(v, p)
		if !ok {
			return
		}
		if err := core.ParseType(t); err != nil {
			d.reject(v, p, "%v", err)
			return
		}
		s.Types = append(s.Types, t)
	}
	if v := obj["type"]; v != nil {
		addType(v, path+".type")
	}
	if v := obj["types"]; v != nil {
		for i, t := range d.list(v, path+".types") {
			addType(t, fmt.Sprintf("%s.types[%d]", path, i))
		}
	}
	if v := obj["labels"]; v != nil {
		s.Labels, _ = d.stringMap(v, path+".labels")
	}
	switch {
	case s.All && (len(s.Types) > 0 || len(s.Labels) > 0):
		d.reject(n, path, "all: true と type・labels は一緒に書けない")
	case !s.All && len(s.Types) == 0 && len(s.Labels) == 0 && obj["all"] == nil:
		d.reject(n, path, "対象を書く（all・type・types・labels）")
	}
	return s
}

// budget は budget を読む（E-J1）。書かない上限は core.Unlimited。
func (d *decoder) budget(n *yaml.Node, path string) *core.Budget {
	obj := d.object(n, path, "per_cycle", "destructive_per_cycle", "destructive_per_window", "window", "max_ineffective_applies")
	if obj == nil {
		return nil
	}
	b := &core.Budget{PerCycle: core.Unlimited, DestructivePerCycle: core.Unlimited, DestructivePerWindow: core.Unlimited,
		MaxIneffectiveApplies: core.Unlimited}
	count := func(key string, dst *int) {
		v := obj[key]
		if v == nil {
			return
		}
		i, ok := v.Scalar.(int)
		if v.Kind != yaml.Scalar || !ok || i < 0 {
			d.reject(v, path+"."+key, "0 以上の整数を書く")
			return
		}
		*dst = i
	}
	count("per_cycle", &b.PerCycle)
	count("destructive_per_cycle", &b.DestructivePerCycle)
	count("destructive_per_window", &b.DestructivePerWindow)
	// ineffective Apply の上限（E-J6）。0 は 1 回目で止まるので書けない。
	if v := obj["max_ineffective_applies"]; v != nil {
		i, ok := v.Scalar.(int)
		if v.Kind != yaml.Scalar || !ok || i < 1 {
			d.reject(v, path+".max_ineffective_applies", "1 以上の整数を書く")
		} else {
			b.MaxIneffectiveApplies = i
		}
	}
	if v := obj["window"]; v != nil {
		if s, ok := d.str(v, path+".window"); ok {
			w, err := time.ParseDuration(s)
			if err != nil || w <= 0 {
				d.reject(v, path+".window", "正の長さを書く（例 24h）")
			}
			b.Window = w
		}
	}
	// window と累積の上限は対で書く（片方だけでは数えられない）。
	switch {
	case obj["destructive_per_window"] != nil && obj["window"] == nil:
		d.reject(n, path, "destructive_per_window には window を書く")
	case obj["window"] != nil && obj["destructive_per_window"] == nil:
		d.reject(n, path, "window は destructive_per_window と一緒に書く")
	case len(obj) == 0:
		d.reject(n, path, "上限を 1 つ以上書く")
	}
	return b
}

// percent は "50%" か 50 を 0〜100 の整数にする。
func percent(n *yaml.Node) (int, bool) {
	var v int
	switch s := n.Scalar.(type) {
	case int:
		v = s
	case string:
		if _, err := fmt.Sscanf(s, "%d%%", &v); err != nil || fmt.Sprintf("%d%%", v) != s {
			return 0, false
		}
	default:
		return 0, false
	}
	return v, v >= 0 && v <= 100
}
