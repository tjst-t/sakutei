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

// Package secretgen は secret を生成して secret backend の置き場に置く provider
// （module 名 secret/generate、設計 §7.1、N-G9・N-G8・N-C10）。Apply が乱数の
// パスワードや鍵対を作って置き場に書く。宣言には参照だけを書き、値は intent・
// コア・plan・Record・Event・audit・ログを通らない（不変条件 27）。使う側の宣言は
// ふつうの secret の参照（{secret: "<backend>:<path>"}）で読み、世代は secret
// backend が返す（§3.8）。
//
//	providers:                          # 接続設定
//	  gen:
//	    module: secret/generate
//	    settings:
//	      store:                        # 書く先。secret_backends の 1 つと同じ置き場を指す
//	        module: vault-kv2           # vault-kv2 か file
//	        settings: {address: "https://vault.example.com:8200", token_file: /etc/sakutei/vault-gen-token}
//	secret_backends:
//	  vault: {module: vault-kv2, settings: {address: "https://vault.example.com:8200", token_file: /etc/sakutei/vault-token}}
//
//	resources:                          # intent
//	  - type: gen/password
//	    id: db/app#password             # 置き場の中のパス（vault-kv2 は <secret のパス>[#<key>]）
//	    fields: {length: 32, charset: alnum}
//	  - type: pg/role
//	    id: app
//	    fields: {password: {secret: "vault:/db/app#password"}}
//	    depends_on: [{id: gen/password/db/app#password}]
//
// type：
//
//   - password：ID は置き場の中のパス。field length（Int、8〜4096、既定 32）・
//     charset（alnum（既定）・hex・printable（! から ~ までの ASCII））。
//   - keypair：ID は置き場の中のパス。field algorithm（ed25519（既定）・rsa）・
//     bits（rsa だけ。2048・3072（既定）・4096）。秘密鍵は PKCS #8 の PEM、
//     公開鍵は OpenSSH の authorized_keys の 1 行。vault-kv2 は key private_key と
//     public_key に（ID に #<key> は書かない）、file はファイル <パス> と <パス>.pub に
//     書く。
//
// どちらも観測は置き場に secret があるか（Present・Absent）と世代（field
// generation、secret backend の Generation と同じ値）だけで、値は読まない。
// length などの生成の決まりは作るときだけ使う（観測できないので比べない。
// 変えても作り直さない）。
//
// 決まり：
//
//   - Apply は無いときだけ作る。置き場にもうあれば書かない（vault-kv2 は
//     check-and-set の cas: 0、file はリンクで作るので、競ってもほかの者が書いた値を
//     上書きしない）。vault-kv2 のパスは生成した secret だけに使う（観測は
//     パスのメタデータだけを読むので、パスに別の key があれば Present と答える）。
//   - 作り直し（回転）は Invoker の rotate（破壊的。Procedure の invoke から呼ぶ。
//     生成の決まりは宣言のもの）。世代が変わるので、使う側の宣言は次の cycle に
//     新しい値で Apply される（N-C10）。
//   - 置き場に届かない・読めないは Unknown（Absent と読まない、不変条件 3）。
//     file の dir が無いのも Unknown（作り直さない）。
//   - 消さない：List を持たず（Range は書けない）、Delete は拒否する（ensure:
//     absent は読み込み時にエラーにする）。使う側が残っているかを確かめられない
//     ので、消すのは人の手で。
//   - 使う側の宣言は、作った cycle のうちは世代を読めないので Unknown になり、
//     次の cycle に Apply される（depends_on を書けば待ちとして見える）。
package secretgen

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"

	"github.com/tjst-t/sakutei/v3/core"
)

// Name はモジュールの名前（接続設定の providers.<名前>.module）。
const Name = "secret/generate"

// Version は Schema のバージョン。生成の決まり・field を変えたら上げる（E-J12）。
const Version = "secret-generate/1"

// type の名前。
const (
	KindPassword = "password"
	KindKeypair  = "keypair"
)

// field。
const (
	FieldLength     = "length"
	FieldCharset    = "charset"
	FieldAlgorithm  = "algorithm"
	FieldBits       = "bits"
	FieldGeneration = "generation"
)

// OpRotate は作り直しの操作（破壊的）。
const OpRotate = "rotate"

// 生成の既定と範囲。
const (
	DefaultLength = 32
	MinLength     = 8
	MaxLength     = 4096
	DefaultBits   = 3072
)

// charsets は charset の名前 → 使う文字。
var charsets = map[string]string{
	"alnum":     "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789",
	"hex":       "0123456789abcdef",
	"printable": printable(),
}

func printable() string {
	var b strings.Builder
	for c := byte('!'); c <= '~'; c++ {
		b.WriteByte(c)
	}
	return b.String()
}

// secretValue は置き場に書く値。public は keypair の公開鍵（秘密でない）。
type secretValue struct {
	secret string
	public string
}

// store は生成した値の置き場（file・vault-kv2）。
type store interface {
	// check は ID が置き場のパスとして書けるかを確かめる（読み込み時）。
	check(kind, name string) error
	// observe は secret があるかと世代を返す。値は読まない。
	observe(ctx context.Context, kind, name string) core.Observation
	// create は無いときだけ書く。あれば errExists。
	create(ctx context.Context, kind, name string, v secretValue) error
	// replace は今ある secret を新しい値で置き換える（rotate）。無ければ core.ErrNotSent。
	replace(ctx context.Context, kind, name string, v secretValue) error
}

var errExists = errors.New("置き場にもうある（上書きしない）")

// Provider は secret/generate の provider。
type Provider struct {
	store store

	mu       sync.Mutex
	declared map[core.ID]core.Fields // Validate が覚えた宣言（rotate の生成の決まり）
}

var (
	_ core.Provider  = (*Provider)(nil)
	_ core.Validator = (*Provider)(nil)
	_ core.Invoker   = (*Provider)(nil)
)

// Module は settings から provider を作る（load.Module）。settings は store だけ。
func Module(settings map[string]any) (core.Provider, error) {
	var st store
	for k, v := range settings {
		if k != "store" {
			return nil, fmt.Errorf("settings に不明な field %q（書ける field: store）", k)
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errors.New("settings.store は {module: <vault-kv2|file>, settings: {…}} で書く")
		}
		var err error
		if st, err = newStore(m); err != nil {
			return nil, fmt.Errorf("settings.store: %w", err)
		}
	}
	if st == nil {
		return nil, errors.New("settings.store（生成した secret を書く置き場）を書く")
	}
	return &Provider{store: st, declared: map[core.ID]core.Fields{}}, nil
}

func newStore(m map[string]any) (store, error) {
	var module string
	var settings map[string]any
	for k, v := range m {
		switch k {
		case "module":
			module, _ = v.(string)
		case "settings":
			s, ok := v.(map[string]any)
			if !ok {
				return nil, errors.New("settings はマップで書く")
			}
			settings = s
		default:
			return nil, fmt.Errorf("不明な field %q（書ける field: module, settings）", k)
		}
	}
	switch module {
	case vaultModule:
		return newVaultStore(settings)
	case fileModule:
		return newFileStore(settings)
	}
	return nil, fmt.Errorf("module %q には書けない（書ける置き場: %s, %s）", module, fileModule, vaultModule)
}

// Schema は type password・keypair。生成の決まりは作るときだけ使う（E-D1 の template と
// 同じ。観測できないので比べない）。
func (p *Provider) Schema() core.Schema {
	createOnly := func(t core.FieldType) core.FieldSpec {
		return core.FieldSpec{Type: t, Match: func(any, any) bool { return true }}
	}
	gen := core.FieldSpec{Type: core.String}
	return core.Schema{Version: Version, Kinds: map[string]core.KindSchema{
		KindPassword: {Fields: map[string]core.FieldSpec{
			FieldLength: createOnly(core.Int), FieldCharset: createOnly(core.String), FieldGeneration: gen,
		}},
		KindKeypair: {Fields: map[string]core.FieldSpec{
			FieldAlgorithm: createOnly(core.String), FieldBits: createOnly(core.Int), FieldGeneration: gen,
		}},
	}}
}

// Ops は rotate（作り直し。前の値を使えなくするので破壊的）。
func (p *Provider) Ops(kind string) map[string]core.OpSpec {
	if kind != KindPassword && kind != KindKeypair {
		return nil
	}
	return map[string]core.OpSpec{OpRotate: {Destructive: true}}
}

// Validate は宣言を確かめ、rotate のために生成の決まりを覚える。
func (p *Provider) Validate(res []core.Resource, ranges []core.Range) []core.Diagnostic {
	var diags []core.Diagnostic
	rej := func(o core.Origin, target, format string, a ...any) {
		diags = append(diags, core.Diagnostic{Severity: core.Reject, Origin: o, Target: target, Message: fmt.Sprintf(format, a...)})
	}
	for _, rg := range ranges {
		rej(rg.Origin, "ranges", "secret/generate は Range を持たない（List と prune が無い。生成した secret は消さない）")
	}
	declared := map[core.ID]core.Fields{}
	for _, r := range res {
		target := r.ID.String()
		kind := r.ID.Kind()
		if kind != KindPassword && kind != KindKeypair {
			rej(r.Origin, target, "知らない type %q（%s・%s）", kind, KindPassword, KindKeypair)
			continue
		}
		if err := p.store.check(kind, r.ID.Name); err != nil {
			rej(r.Origin, target, "%v", err)
			continue
		}
		if r.Ensure == core.EnsureAbsent {
			rej(r.Origin, target, "secret/generate は生成した secret を消さない（ensure: absent は書けない。使う側が残っているかを確かめられないので、消すのは人の手で）")
			continue
		}
		if _, ok := r.Fields[FieldGeneration]; ok {
			rej(r.Origin, target, "generation は観測だけの field（宣言に書けない）")
			continue
		}
		if _, err := rule(kind, r.Fields); err != nil {
			rej(r.Origin, target, "%v", err)
			continue
		}
		declared[r.ID] = r.Fields
	}
	p.mu.Lock()
	p.declared = declared
	p.mu.Unlock()
	return diags
}

// genRule は生成の決まり。
type genRule struct {
	kind      string
	length    int
	charset   string
	algorithm string
	bits      int
}

// rule は宣言の field から生成の決まりを作る（省いた field は既定）。
func rule(kind string, f core.Fields) (genRule, error) {
	r := genRule{kind: kind, length: DefaultLength, charset: "alnum", algorithm: "ed25519"}
	str := func(k string, dst *string) error {
		v, ok := f[k]
		if !ok {
			return nil
		}
		s, isStr := v.(string)
		if !isStr {
			return fmt.Errorf("%s は文字列で書く", k)
		}
		*dst = s
		return nil
	}
	num := func(k string, dst *int) (bool, error) {
		v, ok := f[k]
		if !ok {
			return false, nil
		}
		n, err := core.Normalize(core.Int, v)
		if err != nil {
			return true, fmt.Errorf("%s は整数で書く", k)
		}
		*dst = int(n.(int64))
		return true, nil
	}
	switch kind {
	case KindPassword:
		if _, err := num(FieldLength, &r.length); err != nil {
			return r, err
		}
		if err := str(FieldCharset, &r.charset); err != nil {
			return r, err
		}
		if r.length < MinLength || r.length > MaxLength {
			return r, fmt.Errorf("length %d は %d〜%d", r.length, MinLength, MaxLength)
		}
		if _, ok := charsets[r.charset]; !ok {
			return r, fmt.Errorf("charset %q は %s のどれか", r.charset, strings.Join(sortedKeys(charsets), "・"))
		}
	case KindKeypair:
		if err := str(FieldAlgorithm, &r.algorithm); err != nil {
			return r, err
		}
		hasBits, err := num(FieldBits, &r.bits)
		if err != nil {
			return r, err
		}
		switch r.algorithm {
		case "ed25519":
			if hasBits {
				return r, errors.New("bits は algorithm: rsa のときだけ書ける")
			}
		case "rsa":
			if !hasBits {
				r.bits = DefaultBits
			}
			if r.bits != 2048 && r.bits != 3072 && r.bits != 4096 {
				return r, fmt.Errorf("bits %d は 2048・3072・4096 のどれか", r.bits)
			}
		default:
			return r, fmt.Errorf("algorithm %q は ed25519 か rsa", r.algorithm)
		}
	}
	for k := range f {
		switch k {
		case FieldLength, FieldCharset:
			if kind != KindPassword {
				return r, fmt.Errorf("%s は type %s に書けない", k, kind)
			}
		case FieldAlgorithm, FieldBits:
			if kind != KindKeypair {
				return r, fmt.Errorf("%s は type %s に書けない", k, kind)
			}
		default:
			return r, fmt.Errorf("不明な field %q", k)
		}
	}
	return r, nil
}

// Observe は置き場に secret があるかと世代だけを返す（値は読まない）。
func (p *Provider) Observe(ctx context.Context, ids []core.ID) (map[core.ID]core.Observation, error) {
	out := make(map[core.ID]core.Observation, len(ids))
	for _, id := range ids {
		kind := id.Kind()
		if kind != KindPassword && kind != KindKeypair {
			out[id] = core.Observation{Availability: core.Unknown, Note: fmt.Sprintf("知らない type %q", kind)}
			continue
		}
		if err := p.store.check(kind, id.Name); err != nil {
			out[id] = core.Observation{Availability: core.Unknown, Note: err.Error()}
			continue
		}
		out[id] = p.store.observe(ctx, kind, id.Name)
	}
	return out, nil
}

// Apply は無いときだけ生成して置く。あれば何もしない（上書きしない）。
func (p *Provider) Apply(ctx context.Context, _ core.WriteContext, id core.ID, desired core.Fields, current core.Observation) error {
	if current.Availability == core.Present {
		return nil
	}
	r, err := rule(id.Kind(), desired)
	if err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	v, err := generate(r)
	if err != nil {
		return fmt.Errorf("%s: 生成できない: %w", id, err)
	}
	if err := p.store.create(ctx, id.Kind(), id.Name, v); err != nil {
		if errors.Is(err, errExists) {
			return nil // 競って先に置かれた。次の観測で Present になる
		}
		return fmt.Errorf("%s: %w", id, err)
	}
	return nil
}

// Invoke は rotate：宣言の生成の決まりで作り直し、置き場の値を置き換える。args は
// 書けない（決まりを変えるなら宣言を直す）。
func (p *Provider) Invoke(ctx context.Context, _ core.WriteContext, id core.ID, op string, args core.Fields) error {
	if op != OpRotate || p.Ops(id.Kind()) == nil {
		return fmt.Errorf("%s: 知らない操作 %q: %w", id, op, core.ErrNotSent)
	}
	if len(args) > 0 {
		return fmt.Errorf("%s: rotate に args は書けない（生成の決まりは宣言に書く）: %w", id, core.ErrNotSent)
	}
	p.mu.Lock()
	desired, ok := p.declared[id]
	p.mu.Unlock()
	if !ok {
		return fmt.Errorf("%s: 宣言が無い（rotate は宣言した secret だけ）: %w", id, core.ErrNotSent)
	}
	r, err := rule(id.Kind(), desired)
	if err != nil {
		return fmt.Errorf("%s: %v: %w", id, err, core.ErrNotSent)
	}
	v, err := generate(r)
	if err != nil {
		return fmt.Errorf("%s: 生成できない: %v: %w", id, err, core.ErrNotSent)
	}
	if err := p.store.replace(ctx, id.Kind(), id.Name, v); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	return nil
}

// List は持たない（生成した secret は prune しない）。
func (p *Provider) List(context.Context, core.Range) (core.Listing, error) {
	return core.Listing{}, errors.New("secret/generate は List を持たない")
}

// Delete は拒否する（消さない）。
func (p *Provider) Delete(context.Context, core.WriteContext, core.ID, core.Observation) error {
	return &core.RefuseError{Reason: "secret/generate は生成した secret を消さない（使う側が残っているかを確かめられない）"}
}

// generate は決まりどおりに値を作る（crypto/rand）。
func generate(r genRule) (secretValue, error) {
	switch r.kind {
	case KindPassword:
		s, err := password(r.length, charsets[r.charset])
		return secretValue{secret: s}, err
	case KindKeypair:
		return keypair(r.algorithm, r.bits)
	}
	return secretValue{}, fmt.Errorf("知らない type %q", r.kind)
}

// password は chars から一様に length 文字を選ぶ（偏りを避けて棄却する）。
func password(length int, chars string) (string, error) {
	limit := 256 - 256%len(chars)
	out := make([]byte, 0, length)
	buf := make([]byte, 64)
	for len(out) < length {
		if _, err := rand.Read(buf); err != nil {
			return "", errors.New("乱数を読めない")
		}
		for _, b := range buf {
			if int(b) < limit && len(out) < length {
				out = append(out, chars[int(b)%len(chars)])
			}
		}
	}
	return string(out), nil
}

// keypair は鍵対を作る。秘密鍵は PKCS #8 の PEM、公開鍵は OpenSSH の 1 行。
func keypair(algorithm string, bits int) (secretValue, error) {
	var priv any
	var keyType string
	var wire []byte
	switch algorithm {
	case "ed25519":
		pub, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return secretValue{}, errors.New("鍵を作れない")
		}
		priv, keyType = k, "ssh-ed25519"
		wire = sshWire(keyType, pub)
	case "rsa":
		k, err := rsa.GenerateKey(rand.Reader, bits)
		if err != nil {
			return secretValue{}, errors.New("鍵を作れない")
		}
		priv, keyType = k, "ssh-rsa"
		wire = sshWire(keyType, mpint(big.NewInt(int64(k.E))), mpint(k.N))
	default:
		return secretValue{}, fmt.Errorf("algorithm %q は ed25519 か rsa", algorithm)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return secretValue{}, errors.New("秘密鍵を PKCS #8 にできない")
	}
	return secretValue{
		secret: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		public: keyType + " " + base64.StdEncoding.EncodeToString(wire),
	}, nil
}

// sshWire は SSH の公開鍵の形（RFC 4253 §6.6）：名前と各部分を長さ付きの文字列で並べる。
func sshWire(name string, parts ...[]byte) []byte {
	var b []byte
	put := func(p []byte) {
		b = binary.BigEndian.AppendUint32(b, uint32(len(p)))
		b = append(b, p...)
	}
	put([]byte(name))
	for _, p := range parts {
		put(p)
	}
	return b
}

// mpint は正の整数の SSH の mpint（RFC 4251 §5。最上位のビットが立てば 0 を前に足す）。
func mpint(n *big.Int) []byte {
	b := n.Bytes()
	if len(b) > 0 && b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	return b
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
