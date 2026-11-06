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

// Package fake はテスト用の偽の provider（設計 §6.2、E-P1・N-P1）。観測の答えを
// テストが自由に決め、呼ばれた回数を数える。
//
// Go から使うときは New で作って Set で観測の答えを置く。CLI から使うときは
// モジュール "fake"（Module）で、settings の state に置いた JSON のファイルが
// 観測の答えになる（Apply・Delete はそのファイルを書き換える）。
//
// Range の引数は prefix か scope：prefix は名前がその接頭辞で始まるもの、
// scope（"k=v,k2=v2"、キーの順）は現実のラベルがちょうどそれのもの（v2 の scope の
// 書き直し、sakutei-migrate）。現実のラベルは SetLabels か state の "labels" で
// 置く。宣言は labels で scope の Range に入る（宣言の labels がちょうど scope）。
//
// 遅さは SetDelay で呼び出しの種類（Op）ごとに注入する（時間切れ・settle のテスト、
// 不変条件 12）。待ちは context の取り消しで打ち切り、そのときは何も変えずに
// ctx.Err() を返す。待ち方は SetSleep で差し替えられる（差し替えた時計を進める）。
package fake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
)

// Calls は呼ばれた回数。
type Calls struct {
	Observe int
	Apply   int
	Delete  int
	List    int
	Invoke  int
}

// Invocation は Invoke の 1 回（呼ばれた順）。
type Invocation struct {
	ID   core.ID
	Op   string
	Args core.Fields
}

// Write は Apply・Delete の 1 回（呼ばれた順）。
type Write struct {
	Op string // "apply" か "delete"
	ID core.ID
}

// Op は遅さを注入する呼び出しの種類。
type Op string

const (
	OpObserve Op = "observe"
	OpApply   Op = "apply"
	OpDelete  Op = "delete"
	OpList    Op = "list"
	OpInvoke  Op = "invoke"
	OpPrepare Op = "prepare"
)

// Provider は偽の provider。
type Provider struct {
	mu           sync.Mutex
	schema       core.Schema
	state        map[core.ID]core.Observation
	labels       map[core.ID]map[string]string // 現実のラベル（Range の scope で選ぶ）
	omit         map[core.ID]bool
	observeErr   error
	listErr      error
	listPartial  bool
	listHide     map[core.ID]bool
	applyErr     map[core.ID]error
	deleteRefuse map[core.ID]string
	ineffective  map[core.ID]bool
	behind       map[core.ID]core.ID
	stateFile    string
	calls        Calls
	writes       []Write
	ops          map[string]map[string]core.OpSpec // type → 操作
	opSet        map[string]map[string]core.Fields // type → 操作 → 送ると置く field
	onInvoke     func(id core.ID, op string, args core.Fields) error
	invokes      []Invocation
	prepareErr   map[core.ID]error
	onPrepare    func(changes []core.Change)
	txns         []*Txn
	secrets      []string // Apply が取り出した secret の値（テストが漏れを確認する）
	delays       map[Op]time.Duration
	sleep        func(ctx context.Context, d time.Duration) error
}

var (
	_ core.Provider   = (*Provider)(nil)
	_ core.Validator  = (*Provider)(nil)
	_ core.Invoker    = (*Provider)(nil)
	_ core.Transactor = (*Provider)(nil)
)

// New は schema の偽の provider を作る。置いていない ID の観測は Absent。
func New(schema core.Schema) *Provider {
	return &Provider{schema: schema, state: map[core.ID]core.Observation{}, omit: map[core.ID]bool{},
		listHide: map[core.ID]bool{}, applyErr: map[core.ID]error{}, deleteRefuse: map[core.ID]string{},
		ineffective: map[core.ID]bool{}, behind: map[core.ID]core.ID{},
		ops: map[string]map[string]core.OpSpec{}, opSet: map[string]map[string]core.Fields{}, prepareErr: map[core.ID]error{},
		delays: map[Op]time.Duration{}}
}

// SetDelay は op の呼び出しを毎回 d だけ遅らせる（0 で戻す）。呼ばれた回数・記録は
// 待つ前に数え、待ち終えてから答える。待ちの途中で context が取り消されたら、
// 何も変えずに ctx.Err() を返す（送れたか分からない Invoke・届かなかった Apply）。
func (p *Provider) SetDelay(op Op, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if d <= 0 {
		delete(p.delays, op)
		return
	}
	p.delays[op] = d
}

// SetSleep は遅さの待ち方を f にする（nil で計算機の時計に戻す）。f は d だけ待つか
// 差し替えた時計を d 進め、context が取り消されたらそのエラーを返す。f はロックの
// 外で呼ばれる。
func (p *Provider) SetSleep(f func(ctx context.Context, d time.Duration) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sleep = f
}

// enter はロックを取って record（呼ばれた回数・記録）を呼び、op の遅さを待つ。
// 待ちを打ち切られたらそのエラーを返す。戻ったときロックは取っていない。
func (p *Provider) enter(ctx context.Context, op Op, record func()) error {
	p.mu.Lock()
	record()
	d, sleep := p.delays[op], p.sleep
	p.mu.Unlock()
	if d <= 0 {
		return nil
	}
	if sleep != nil {
		return sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// SetOp は type kind に一回きりの操作 op を置く（E-A2）。set は送ったときに対象に
// 置く field（観測に残る効果。nil なら何も変えない）。
func (p *Provider) SetOp(kind, op string, spec core.OpSpec, set core.Fields) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ops[kind] == nil {
		p.ops[kind], p.opSet[kind] = map[string]core.OpSpec{}, map[string]core.Fields{}
	}
	p.ops[kind][op] = spec
	p.opSet[kind][op] = set
}

// OnInvoke は Invoke のたびに（ロックの外で）f を呼ぶ。f がエラーを返せば、field を
// 置かずにそのエラーを返す（core.ErrNotSent・送れたか分からないエラー・panic で
// 送信の途中で止まったプロセスを注入する、不変条件 16）。
func (p *Provider) OnInvoke(f func(id core.ID, op string, args core.Fields) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onInvoke = f
}

// Invocations は Invoke が呼ばれた順の記録（失敗を含む）。
func (p *Provider) Invocations() []Invocation {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Invocation(nil), p.invokes...)
}

// Ops は type kind の操作。
func (p *Provider) Ops(kind string) map[string]core.OpSpec {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]core.OpSpec, len(p.ops[kind]))
	for k, v := range p.ops[kind] {
		out[k] = v
	}
	return out
}

// Invoke は呼ばれたことを記録し、OnInvoke のエラーが無ければ操作の field を対象に置く。
func (p *Provider) Invoke(ctx context.Context, _ core.WriteContext, id core.ID, op string, args core.Fields) error {
	var hook func(core.ID, string, core.Fields) error
	var known bool
	if err := p.enter(ctx, OpInvoke, func() {
		p.calls.Invoke++
		p.invokes = append(p.invokes, Invocation{ID: id, Op: op, Args: args})
		hook = p.onInvoke
		_, known = p.ops[id.Kind()][op]
	}); err != nil {
		return err
	}
	if !known {
		return fmt.Errorf("type %q に操作 %q が無い: %w", id.Kind(), op, core.ErrNotSent)
	}
	if hook != nil {
		if err := hook(id, op, args); err != nil {
			return err
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	set := p.opSet[id.Kind()][op]
	if len(set) == 0 {
		return nil
	}
	if err := p.readState(); err != nil {
		return err
	}
	obs := p.state[id]
	fields := core.Fields{}
	if obs.Availability == core.Present {
		for k, v := range obs.Fields {
			fields[k] = v
		}
	}
	for k, v := range set {
		fields[k] = v
	}
	p.state[id] = core.Observation{Availability: core.Present, Fields: fields}
	return p.writeState()
}

// SetListError は List を err で失敗させる（nil で戻す）。
func (p *Provider) SetListError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listErr = err
}

// SetListIncomplete は List の答えを Complete: false にする（ページの打ち切り・
// 権限不足、E-K2・E-F3）。
func (p *Provider) SetListIncomplete(partial bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listPartial = partial
}

// HideFromList は id を List の答えから外す（List の欠けの注入。Observe には出る）。
func (p *Provider) HideFromList(id core.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.listHide[id] = true
}

// FailApply は id の Apply を err で失敗させる（nil で戻す）。
func (p *Provider) FailApply(id core.ID, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err == nil {
		delete(p.applyErr, id)
		return
	}
	p.applyErr[id] = err
}

// RefuseDelete は id の Delete を理由 reason で拒否する（*core.RefuseError、E-F1）。
func (p *Provider) RefuseDelete(id core.ID, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deleteRefuse[id] = reason
}

// SetIneffective は id の Apply を「成功を返すが現実を変えない」にする（ineffective
// Apply の注入、E-J6・不変条件 14）。false で戻す。
func (p *Provider) SetIneffective(id core.ID, on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if on {
		p.ineffective[id] = true
	} else {
		delete(p.ineffective, id)
	}
}

// Behind は gate が Present になるまで id を観測できなくする（FW の奥のホスト、
// E-J7）。id の観測は Unknown で、gate はこの provider の中の ID。
func (p *Provider) Behind(id, gate core.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.behind[id] = gate
}

// Writes は Apply・Delete が呼ばれた順の記録（失敗・拒否も含む）。
func (p *Provider) Writes() []Write {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]Write(nil), p.writes...)
}

// Set は id の観測の答えを置く。
func (p *Provider) Set(id core.ID, obs core.Observation) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state[id] = obs
	delete(p.omit, id)
}

// Omit は id を Observe の答えに含めない（コアは Unknown として扱う）。
func (p *Provider) Omit(id core.ID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.omit[id] = true
}

// SetObserveError は Observe を err で失敗させる（nil で戻す）。
func (p *Provider) SetObserveError(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.observeErr = err
}

// Calls は呼ばれた回数を返す。
func (p *Provider) Calls() Calls {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// Schema は作るときに渡した Schema（SetVersion で変えたバージョン）。
func (p *Provider) Schema() core.Schema {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.schema
}

// SetVersion は Schema のバージョンを変える（provider の版が変わった cycle を作る、
// 不変条件 23）。
func (p *Provider) SetVersion(v string) {
	p.mu.Lock()
	p.schema.Version = v
	p.mu.Unlock()
}

// Observe は置いた答えを返す。
func (p *Provider) Observe(ctx context.Context, ids []core.ID) (map[core.ID]core.Observation, error) {
	if err := p.enter(ctx, OpObserve, func() { p.calls.Observe++ }); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.observeErr != nil {
		return nil, p.observeErr
	}
	if err := p.readState(); err != nil {
		return nil, err
	}
	out := make(map[core.ID]core.Observation, len(ids))
	for _, id := range ids {
		if p.omit[id] {
			continue
		}
		if gate, ok := p.behind[id]; ok && p.state[gate].Availability != core.Present {
			out[id] = core.Observation{Availability: core.Unknown, Note: fmt.Sprintf("%s の奥で届かない", gate)}
			continue
		}
		obs, ok := p.state[id]
		if !ok {
			obs = core.Observation{Availability: core.Absent}
		}
		out[id] = copyObs(obs)
	}
	return out, nil
}

// Apply は宣言した field を置く。
func (p *Provider) Apply(ctx context.Context, w core.WriteContext, id core.ID, desired core.Fields, _ core.Observation) error {
	if err := p.enter(ctx, OpApply, func() {
		p.calls.Apply++
		p.writes = append(p.writes, Write{Op: "apply", ID: id})
	}); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.applyErr[id]; err != nil {
		return err
	}
	// Secret の field は書き込みの文脈で値を取り出す（E-G2）。観測には Apply した
	// 世代の参照だけを残す（値は持たない）。
	for k, spec := range p.schema.Kinds[id.Kind()].Fields {
		if v, ok := desired[k]; ok && spec.Type == core.Secret {
			val, err := w.Secret(ctx, v)
			if err != nil {
				return err
			}
			p.secrets = append(p.secrets, val)
		}
	}
	if p.ineffective[id] {
		return nil
	}
	if err := p.readState(); err != nil {
		return err
	}
	obs := p.state[id]
	fields := core.Fields{}
	if obs.Availability == core.Present {
		for k, v := range obs.Fields {
			fields[k] = v
		}
	}
	for k, v := range desired {
		fields[k] = v
	}
	p.state[id] = core.Observation{Availability: core.Present, Fields: fields}
	return p.writeState()
}

// Secrets は Apply が取り出した secret の値（テスト用）。
func (p *Provider) Secrets() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.secrets...)
}

// Delete は Absent にする。
func (p *Provider) Delete(ctx context.Context, _ core.WriteContext, id core.ID, _ core.Observation) error {
	if err := p.enter(ctx, OpDelete, func() {
		p.calls.Delete++
		p.writes = append(p.writes, Write{Op: "delete", ID: id})
	}); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if reason, ok := p.deleteRefuse[id]; ok {
		return &core.RefuseError{Reason: reason}
	}
	if err := p.readState(); err != nil {
		return err
	}
	p.state[id] = core.Observation{Availability: core.Absent}
	return p.writeState()
}

// SetLabels は現実のラベルを置く（Range の scope で選ぶ）。
func (p *Provider) SetLabels(id core.ID, labels map[string]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.labels == nil {
		p.labels = map[core.ID]map[string]string{}
	}
	p.labels[id] = labels
}

// ScopeString はラベルを Range の scope の形（"k=v,…"、キーの順）にする。
func ScopeString(labels map[string]string) string {
	parts := make([]string, 0, len(labels))
	for k, v := range labels {
		parts = append(parts, k+"="+v)
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// inRange は名前・ラベルが Range に入るかを返す。
func inRange(r core.Range, name string, labels map[string]string) bool {
	if scope, ok := r.Args["scope"]; ok {
		return ScopeString(labels) == scope
	}
	return strings.HasPrefix(name, r.Args["prefix"])
}

// List は Range の中の Present の ID を返す。
func (p *Provider) List(ctx context.Context, r core.Range) (core.Listing, error) {
	if err := p.enter(ctx, OpList, func() { p.calls.List++ }); err != nil {
		return core.Listing{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.listErr != nil {
		return core.Listing{}, p.listErr
	}
	if err := p.readState(); err != nil {
		return core.Listing{}, err
	}
	var ids []core.ID
	for id, obs := range p.state {
		if obs.Availability == core.Present && !p.listHide[id] && inRange(r, id.Name, p.labels[id]) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i].String() < ids[j].String() })
	return core.Listing{IDs: ids, Complete: !p.listPartial}, nil
}

// Validate は Range の引数・Range の重なり・Range の外の宣言を reject する
// （E-I6・E-K8・N-K7）。
func (p *Provider) Validate(res []core.Resource, ranges []core.Range) []core.Diagnostic {
	var diags []core.Diagnostic
	rej := func(o core.Origin, target, format string, a ...any) {
		diags = append(diags, core.Diagnostic{Severity: core.Reject, Origin: o, Target: target, Message: fmt.Sprintf(format, a...)})
	}
	for i, r := range ranges {
		for k := range r.Args {
			if k != "prefix" && k != "scope" {
				rej(r.Origin, "ranges", "fake の Range の引数は prefix か scope（%q が書かれている）", k)
			}
		}
		_, scoped := r.Args["scope"]
		if _, both := r.Args["prefix"]; both && scoped {
			rej(r.Origin, "ranges", "fake の Range に prefix と scope は一緒に書けない")
		}
		for _, q := range ranges[:i] {
			_, qScoped := q.Args["scope"]
			if scoped || qScoped {
				// scope はちょうど同じラベルだけを選ぶので、同じ scope どうしだけが重なる。
				// prefix の Range とは名前とラベルで選び方が違うので一緒に書かない。
				if scoped != qScoped {
					rej(r.Origin, "ranges", "fake の Range に prefix と scope を混ぜて書けない（%s）", q.Origin)
				} else if r.Args["scope"] == q.Args["scope"] {
					rej(r.Origin, "ranges", "scope %q の Range が %s と重なる", r.Args["scope"], q.Origin)
				}
				continue
			}
			a, b := r.Args["prefix"], q.Args["prefix"]
			if a != b && (strings.HasPrefix(a, b) || strings.HasPrefix(b, a)) {
				rej(r.Origin, "ranges", "prefix %q の Range が %s の prefix %q の Range と重なる", a, q.Origin, b)
			}
		}
	}
	if len(ranges) == 0 {
		return diags
	}
	for _, r := range res {
		in := false
		for _, rg := range ranges {
			if inRange(rg, r.ID.Name, r.Labels) {
				in = true
				break
			}
		}
		if !in {
			rej(r.Origin, r.ID.String(), "どの Range にも入らない")
		}
	}
	return diags
}

func copyObs(o core.Observation) core.Observation {
	if o.Fields != nil {
		f := make(core.Fields, len(o.Fields))
		for k, v := range o.Fields {
			f[k] = v
		}
		o.Fields = f
	}
	return o
}

// readState は state のファイルを読み直す（ファイルを使わないときは何もしない）。
// 観測を cycle をまたいで持たないよう、毎回読む。
func (p *Provider) readState() error {
	if p.stateFile == "" {
		return nil
	}
	data, err := os.ReadFile(p.stateFile)
	if errors.Is(err, os.ErrNotExist) {
		p.state = map[core.ID]core.Observation{}
		return nil
	}
	if err != nil {
		return err
	}
	var raw map[string]stateEntry
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("%s: %w", p.stateFile, err)
	}
	state := make(map[core.ID]core.Observation, len(raw))
	labels := map[core.ID]map[string]string{}
	for ref, e := range raw {
		id, err := core.ParseRef(ref)
		if err != nil {
			return fmt.Errorf("%s: %w", p.stateFile, err)
		}
		state[id] = e.Observation
		if len(e.Labels) > 0 {
			labels[id] = e.Labels
		}
	}
	p.state, p.labels = state, labels
	return nil
}

// stateEntry は state のファイルの 1 件（観測の答えと現実のラベル）。
type stateEntry struct {
	core.Observation
	Labels map[string]string `json:"labels,omitempty"`
}

func (p *Provider) writeState() error {
	if p.stateFile == "" {
		return nil
	}
	raw := make(map[string]stateEntry, len(p.state))
	for id, obs := range p.state {
		raw[id.String()] = stateEntry{Observation: obs, Labels: p.labels[id]}
	}
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	tmp := p.stateFile + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p.stateFile)
}
