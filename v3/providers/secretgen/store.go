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

package secretgen

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/providers/secretbackend"
	"github.com/tjst-t/sakutei/v3/secret"
)

// 置き場の module の名前（secret_backends の module と同じ）。
const (
	fileModule  = "file"
	vaultModule = secretbackend.VaultKV2
)

// vault-kv2 の keypair の key。
const (
	VaultPrivateKey = "private_key"
	VaultPublicKey  = "public_key"
)

// PublicSuffix は file の keypair の公開鍵のファイルの接尾辞。
const PublicSuffix = ".pub"

func present(gen string) core.Observation {
	return core.Observation{Availability: core.Present, Fields: core.Fields{FieldGeneration: gen}}
}

func unknown(format string, a ...any) core.Observation {
	return core.Observation{Availability: core.Unknown, Note: fmt.Sprintf(format, a...)}
}

// fileStore は file の置き場：dir の下のファイル 1 つが secret 1 つ（コアの secret
// backend file と同じ。世代も secret.File の Generation）。
type fileStore struct {
	dir string
	gen *secret.File
}

func newFileStore(settings map[string]any) (store, error) {
	var dir string
	for k, v := range settings {
		s, ok := v.(string)
		if k != "dir" || !ok || !filepath.IsAbs(s) {
			return nil, errors.New("file の settings は dir（置き場のディレクトリの絶対パス）だけ")
		}
		dir = filepath.Clean(s)
	}
	if dir == "" {
		return nil, errors.New("file の settings に dir（置き場のディレクトリの絶対パス）を書く")
	}
	return &fileStore{dir: dir, gen: &secret.File{Dir: dir}}, nil
}

func (f *fileStore) check(kind, name string) error {
	clean := filepath.Clean(name)
	if name == "" || filepath.IsAbs(name) || clean != name || clean == "." || strings.HasPrefix(clean, "..") {
		return fmt.Errorf("id %q は dir の下の相対パス（. と .. を含まない正規形）", name)
	}
	if kind == KindKeypair && strings.HasSuffix(name, PublicSuffix) {
		return fmt.Errorf("id %q：keypair のパスは %s で終えない（公開鍵を <パス>%s に置く）", name, PublicSuffix, PublicSuffix)
	}
	return nil
}

func (f *fileStore) observe(ctx context.Context, kind, name string) core.Observation {
	// dir が無い（マウントされていないなど）を「secret が無い」と読まない。
	if st, err := os.Stat(f.dir); err != nil || !st.IsDir() {
		return unknown("置き場の dir %s を見られない", f.dir)
	}
	gen, err := f.gen.Generation(ctx, name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return core.Observation{Availability: core.Absent}
	case err != nil:
		return unknown("%s: %v", name, err)
	}
	if kind == KindKeypair {
		if _, err := os.Stat(filepath.Join(f.dir, name+PublicSuffix)); err != nil {
			return unknown("%s: 秘密鍵はあるが公開鍵 %s%s を見られない（rotate で作り直す）", name, name, PublicSuffix)
		}
	}
	return present(gen)
}

// create は一時ファイルに書いてからリンクで置く（あれば失敗するので上書きしない。
// 途中の中身を見せない）。keypair は秘密鍵を置いてから公開鍵を置く。
func (f *fileStore) create(_ context.Context, kind, name string, v secretValue) error {
	path := filepath.Join(f.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("%s のディレクトリを作れない: %v", name, pathErr(err))
	}
	tmp, err := writeTemp(path, v.secret, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return errExists
		}
		return fmt.Errorf("%s を置けない: %v", name, pathErr(err))
	}
	if kind == KindKeypair {
		return f.put(path+PublicSuffix, v.public, 0o644)
	}
	return nil
}

func (f *fileStore) replace(_ context.Context, kind, name string, v secretValue) error {
	path := filepath.Join(f.dir, name)
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("%s が置き場に無い（作るのは Apply）: %w", name, core.ErrNotSent)
	}
	if err := f.put(path, v.secret, 0o600); err != nil {
		return err
	}
	if kind == KindKeypair {
		return f.put(path+PublicSuffix, v.public, 0o644)
	}
	return nil
}

// put は一時ファイルに書いてから rename で置き換える。世代（secret.File の Generation）は
// 更新時刻と大きさで決まるので、置き換えた中身の更新時刻を今のものより必ず後にする
// （ファイルシステムの時刻の粒度は粗く、同じ長さの値をすぐ書き直すと世代が同じになる）。
func (f *fileStore) put(path, value string, mode os.FileMode) error {
	tmp, err := writeTemp(path, value, mode)
	if err != nil {
		return err
	}
	if old, err := os.Stat(path); err == nil {
		if st, err := os.Stat(tmp); err == nil && !st.ModTime().After(old.ModTime()) {
			t := old.ModTime().Add(time.Microsecond)
			if err := os.Chtimes(tmp, t, t); err != nil {
				os.Remove(tmp)
				return fmt.Errorf("%s の更新時刻を進められない: %v", filepath.Base(path), pathErr(err))
			}
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("%s を置けない: %v", filepath.Base(path), pathErr(err))
	}
	return nil
}

// writeTemp は path と同じディレクトリに一時ファイルを書く。
func writeTemp(path, value string, mode os.FileMode) (string, error) {
	t, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return "", fmt.Errorf("一時ファイルを作れない: %v", pathErr(err))
	}
	name := t.Name()
	fail := func(what string, err error) (string, error) {
		t.Close()
		os.Remove(name)
		return "", fmt.Errorf("一時ファイルを%s: %v", what, pathErr(err))
	}
	if err := t.Chmod(mode); err != nil {
		return fail("用意できない", err)
	}
	if _, err := t.WriteString(value + "\n"); err != nil {
		return fail("書けない", err)
	}
	if err := t.Sync(); err != nil {
		return fail("書けない", err)
	}
	if err := t.Close(); err != nil {
		os.Remove(name)
		return "", fmt.Errorf("一時ファイルを書けない: %v", pathErr(err))
	}
	return name, nil
}

// pathErr は os のエラーから理由だけを取り出す。
func pathErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	return err
}

// vaultStore は vault-kv2 の置き場。パスは生成した secret だけに使う。
type vaultStore struct {
	v *secretbackend.Vault
}

func newVaultStore(settings map[string]any) (store, error) {
	v, err := secretbackend.NewVault(settings)
	if err != nil {
		return nil, err
	}
	return &vaultStore{v: v}, nil
}

// split は ID を secret のパスと key にする。keypair は #<key> を書かない。
func (s *vaultStore) split(kind, name string) (string, string, error) {
	if kind == KindKeypair && strings.Contains(name, "#") {
		return "", "", fmt.Errorf("id %q：keypair に #<key> は書かない（key %s と %s に書く）", name, VaultPrivateKey, VaultPublicKey)
	}
	return secretbackend.SplitKey(name)
}

func (s *vaultStore) check(kind, name string) error {
	_, _, err := s.split(kind, name)
	return err
}

// observe はメタデータ（今のバージョン）だけを読む。値は読まない。
func (s *vaultStore) observe(ctx context.Context, kind, name string) core.Observation {
	path, _, err := s.split(kind, name)
	if err != nil {
		return unknown("%v", err)
	}
	gen, err := s.v.Generation(ctx, path)
	switch {
	case secretbackend.NotFound(err):
		return core.Observation{Availability: core.Absent}
	case err != nil:
		return unknown("%v", err)
	}
	return present(gen)
}

func (s *vaultStore) data(kind, key string, v secretValue) map[string]string {
	if kind == KindKeypair {
		return map[string]string{VaultPrivateKey: v.secret, VaultPublicKey: v.public}
	}
	return map[string]string{key: v.secret}
}

// create は cas: 0（無いときだけ書く）。
func (s *vaultStore) create(ctx context.Context, kind, name string, v secretValue) error {
	path, key, err := s.split(kind, name)
	if err != nil {
		return err
	}
	// 書く前に見る（cas の失敗は 400 で、ほかの 400 と見分けにくい）。
	switch _, err := s.v.Generation(ctx, path); {
	case err == nil:
		return errExists
	case !secretbackend.NotFound(err):
		return err
	}
	_, err = s.v.Write(ctx, path, s.data(kind, key, v), 0)
	return err
}

// replace は今のバージョンを cas にして書く（読んだあとにほかの者が書いていれば書かない）。
func (s *vaultStore) replace(ctx context.Context, kind, name string, v secretValue) error {
	path, key, err := s.split(kind, name)
	if err != nil {
		return fmt.Errorf("%v: %w", err, core.ErrNotSent)
	}
	gen, err := s.v.Generation(ctx, path)
	if err != nil {
		return fmt.Errorf("今のバージョンを読めない: %v: %w", err, core.ErrNotSent)
	}
	cas, err := strconv.ParseInt(gen, 10, 64)
	if err != nil {
		return fmt.Errorf("今のバージョン %q が数でない: %w", gen, core.ErrNotSent)
	}
	_, err = s.v.Write(ctx, path, s.data(kind, key, v), cas)
	return err
}
