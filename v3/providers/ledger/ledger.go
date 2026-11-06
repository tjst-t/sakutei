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

// Package ledger は観測できない資産（紙の台帳・テープ・API も CLI も無い旧機器）を
// 宣言だけで持つ provider（設計 §7.1、E-I4・N-I6・N-C6・N-B19）。資産そのものは
// 観測できないので、人が書く台帳のファイルの「最後に確認した日」だけを読み、
// そこからの経過を返す。List と Apply を持たないので、prune にも Apply にも
// 巻き込まれない（消さない・触らない）。
//
//	providers:                          # 接続設定
//	  tapes:
//	    module: ledger
//	    settings:
//	      file: /srv/ledger/tapes.yaml  # 台帳のファイル（人が書く）
//
//	# /srv/ledger/tapes.yaml（台帳）
//	assets:
//	  tape-0001: {verified_at: 2026-10-01, by: alice}   # YYYY-MM-DD（UTC の 0 時）か RFC 3339
//	  tape-0002:
//	    verified_at: "2026-09-15T10:00:00+09:00"
//
//	resources:                          # intent
//	  - type: tapes/asset
//	    id: tape-0001
//	    labels: {site: a, location: vault-2}
//
//	procedures:                         # 確認が新しいときだけ進める
//	  - name: restore-from-tape
//	    trigger: manual
//	    steps:
//	      - wait: {when: 'observe(tapes/asset/tape-0001).since_verified < "2160h"', timeout: 1h}
//	      - …
//
// type は asset（観測だけ）。ID は台帳の assets のキー。field：
//
//   - verified_at：最後に確認した時刻（String、RFC 3339 の UTC）
//   - since_verified：verified_at からの経過（Duration、秒で切り捨て）
//
// 決まり：
//
//   - 台帳に載っていれば Present。載っていなければ Absent（観測だけの type なので、
//     plan は「宣言にあるが観測では Absent」のずれとして報告する。作らない）。
//   - 台帳のファイルが無い・読めない・形が壊れている・その資産の verified_at が
//     無いか読めない・未来の時刻は Unknown（Absent と読まない、不変条件 3）。
//   - 台帳は Observe のたびに読み直し、cycle をまたいで持たない（P1）。台帳の
//     verified_at・by 以外のキー（note など）は読まない。
//   - List・Apply を持たない。Delete は拒否する（Range・fields・ensure: absent は
//     読み込み時にエラーにする）。資産の属性は labels と reason に書く。
package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/internal/yaml"
)

// Version は Schema のバージョン。読み方・field を変えたら上げる（E-J12）。
const Version = "ledger/1"

// Kind は資産の type の名前。
const Kind = "asset"

// field。
const (
	FieldVerifiedAt    = "verified_at"
	FieldSinceVerified = "since_verified"
)

// MaxFileBytes は台帳のファイルの大きさの上限。超えれば Unknown。
const MaxFileBytes = 16 << 20

// clockSkew は verified_at が今より先でも許す幅（台帳を書いた計算機の時計のずれ）。
const clockSkew = 5 * time.Minute

// Provider は ledger の provider。
type Provider struct {
	file string
}

var (
	_ core.Provider  = (*Provider)(nil)
	_ core.Validator = (*Provider)(nil)
)

// Module は settings から provider を作る（load.Module）。
func Module(settings map[string]any) (core.Provider, error) {
	p := &Provider{}
	for k, v := range settings {
		if k != "file" {
			return nil, fmt.Errorf("settings に不明な field %q（書ける field: file）", k)
		}
		s, ok := v.(string)
		if !ok || !filepath.IsAbs(s) {
			return nil, errors.New("settings.file に台帳のファイルの絶対パスを書く")
		}
		p.file = s
	}
	if p.file == "" {
		return nil, errors.New("settings.file（台帳のファイル）を書く")
	}
	return p, nil
}

// Schema は type asset（観測だけ、E-I4）。
func (p *Provider) Schema() core.Schema {
	return core.Schema{Version: Version, Kinds: map[string]core.KindSchema{
		Kind: {ObserveOnly: true, Fields: map[string]core.FieldSpec{
			FieldVerifiedAt:    {Type: core.String},
			FieldSinceVerified: {Type: core.Duration},
		}},
	}}
}

// Validate は宣言を確かめる（E-M3）。Range・fields・ensure: absent は書けない。
func (p *Provider) Validate(res []core.Resource, ranges []core.Range) []core.Diagnostic {
	var diags []core.Diagnostic
	rej := func(o core.Origin, target, format string, a ...any) {
		diags = append(diags, core.Diagnostic{Severity: core.Reject, Origin: o, Target: target, Message: fmt.Sprintf(format, a...)})
	}
	for _, rg := range ranges {
		rej(rg.Origin, "ranges", "ledger は Range を持たない（List と prune が無い。台帳の資産は消さない）")
	}
	for _, r := range res {
		target := r.ID.String()
		if r.ID.Kind() != Kind {
			rej(r.Origin, target, "知らない type %q（ledger の type は %s だけ）", r.ID.Kind(), Kind)
			continue
		}
		if len(r.Fields) > 0 {
			rej(r.Origin, target, "ledger の宣言に fields は書けない（資産の属性は labels に、確認の古さは Condition に書く：observe(%s).since_verified < \"2160h\" など）", target)
		}
		if r.Ensure == core.EnsureAbsent {
			rej(r.Origin, target, "ledger は資産を消さない（ensure: absent は書けない。台帳から外すのは人が台帳のファイルを直す）")
		}
	}
	return diags
}

// Observe は台帳のファイルを 1 回読み、ID ごとに最後に確認した時刻と経過を返す。
func (p *Provider) Observe(_ context.Context, ids []core.ID) (map[core.ID]core.Observation, error) {
	out := make(map[core.ID]core.Observation, len(ids))
	assets, err := p.read()
	now := time.Now()
	for _, id := range ids {
		switch {
		case err != nil:
			out[id] = unknown("台帳 %s: %v", p.file, err)
		case id.Kind() != Kind:
			out[id] = unknown("知らない type %q", id.Kind())
		default:
			out[id] = observe(id.Name, assets, now)
		}
	}
	return out, nil
}

func observe(name string, assets map[string]any, now time.Time) core.Observation {
	raw, ok := assets[name]
	if !ok {
		return core.Observation{Availability: core.Absent}
	}
	entry, ok := raw.(map[string]any)
	if !ok {
		return unknown("台帳の assets.%s がマップでない", name)
	}
	s, ok := entry[FieldVerifiedAt].(string)
	if !ok || s == "" {
		return unknown("台帳の assets.%s に verified_at（YYYY-MM-DD か RFC 3339）が無い", name)
	}
	at, err := parseTime(s)
	if err != nil {
		return unknown("台帳の assets.%s の verified_at %q は YYYY-MM-DD か RFC 3339 でない", name, s)
	}
	if at.After(now.Add(clockSkew)) {
		return unknown("台帳の assets.%s の verified_at %s が未来", name, s)
	}
	since := now.Sub(at).Truncate(time.Second)
	if since < 0 {
		since = 0
	}
	return core.Observation{Availability: core.Present, Fields: core.Fields{
		FieldVerifiedAt:    at.UTC().Format(time.RFC3339),
		FieldSinceVerified: since.String(),
	}}
}

func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// read は台帳のファイルを読む。トップレベルは assets（資産の名前 → マップ）だけ。
func (p *Provider) read() (map[string]any, error) {
	st, err := os.Stat(p.file)
	if err != nil {
		return nil, fmt.Errorf("読めない: %w", err)
	}
	if st.Size() > MaxFileBytes {
		return nil, fmt.Errorf("%d バイトより大きい", MaxFileBytes)
	}
	data, err := os.ReadFile(p.file)
	if err != nil {
		return nil, fmt.Errorf("読めない: %w", err)
	}
	n, err := yaml.Parse(data)
	if err != nil {
		return nil, fmt.Errorf("YAML として読めない: %v", err)
	}
	for _, k := range n.Keys {
		if k != "assets" {
			return nil, fmt.Errorf("不明なキー %q（書けるキー: assets）", k)
		}
	}
	a, ok := n.Map["assets"]
	if !ok {
		return map[string]any{}, nil
	}
	if a.Kind != yaml.Map {
		if a.Kind == yaml.Scalar && a.Scalar == nil {
			return map[string]any{}, nil
		}
		return nil, errors.New("assets は資産の名前 → マップで書く")
	}
	return a.Value().(map[string]any), nil
}

func unknown(format string, a ...any) core.Observation {
	return core.Observation{Availability: core.Unknown, Note: fmt.Sprintf(format, a...)}
}

// List は持たない（台帳の資産は List の集合演算に入れない。prune しない）。
func (p *Provider) List(context.Context, core.Range) (core.Listing, error) {
	return core.Listing{}, errors.New("ledger は List を持たない")
}

// Apply は持たない（観測だけ。コアは ObserveOnly の type には呼ばない）。
func (p *Provider) Apply(context.Context, core.WriteContext, core.ID, core.Fields, core.Observation) error {
	return errors.New("ledger は資産に触らない（Apply を持たない）")
}

// Delete は拒否する（台帳の資産は消さない）。
func (p *Provider) Delete(context.Context, core.WriteContext, core.ID, core.Observation) error {
	return &core.RefuseError{Reason: "ledger は資産を消さない"}
}
