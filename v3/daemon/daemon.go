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

// Package daemon は daemon として回す部分（設計 §2.2）。1 cycle の処理（cycle.Run）を繰り返す薄い外側で、
// cycle をまたいで覚えるものは持たない（全部 Record）。だから one-shot 実行の列と同じ
// Record から同じ結果を出す（不変条件 30、E-O3・N-O4）。
//
// 足すのは、間隔を待つことと、待ちを切り上げる wake（sakutei wake・SIGHUP・intent の
// ディレクトリの変更、E-N5）だけ。read-only HTTP API は package readapi。
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"sync"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
	"github.com/tjst-t/sakutei/v3/cycle"
	"github.com/tjst-t/sakutei/v3/load"
	"github.com/tjst-t/sakutei/v3/plan"
	"github.com/tjst-t/sakutei/v3/record"
)

// PollInterval は wake のファイルと intent のディレクトリの変化を見る間隔。
var PollInterval = time.Second

// beforeEnd は cycle を回したあと、cycle の終わりの確かめの前に呼ぶ（テストで cycle の途中の
// 書き込みを作る）。
var beforeEnd func()

// Options は daemon の入力。
type Options struct {
	// Load は cycle ごとに intent と接続設定を読み直す（cycle ごとに desired を出し直す、P1）。
	// now は cycle を始めた時刻（Cycle.At）で、時刻を読む Expand に渡す（§3.8 の Now）。
	Load   func(ctx context.Context, now time.Time) (*load.Loaded, error)
	Record *record.Record
	Clock  core.Clock // nil なら計算機の時計
	// IntentDir は変更を見て起きる intent のディレクトリ（空なら見ない、E-N5）。
	IntentDir string
	// Wake は外からの wake（SIGHUP など、E-N5）。
	Wake <-chan struct{}
	// OnCycle は cycle ごとに結果を受け取る（read-only HTTP API・ログ）。
	OnCycle func(Cycle)
	// Wait は次の cycle まで待つ。false を返せば daemon を終える。nil なら間隔か wake か
	// ctx の終わりまで待つ（テストで差し替える）。
	Wait func(ctx context.Context, interval time.Duration, wake <-chan struct{}) bool
}

// Cycle は daemon の 1 cycle の結果。
type Cycle struct {
	N        int           // この daemon で何 cycle 目か
	At       time.Time     // cycle を始めた時刻
	Interval time.Duration // 次の cycle までの間隔
	Result   *plan.Result  // 読み込み時にエラーにした（reject）・回せなかった cycle は nil
	Err      error         // 読み込みの誤り・ロックを試せなかった誤り
	Rejected bool          // Err が読み込み時のエラー（reject）
}

// Run は ctx が終わるか Wait が false を返すまで cycle を回す。
func Run(ctx context.Context, opt Options) error {
	clock := opt.Clock
	if clock == nil {
		clock = core.SystemClock{}
	}
	wait := opt.Wait
	if wait == nil {
		wait = Sleep
	}
	wake := make(chan struct{}, 1)
	// 今の wake のファイル・intent・依頼の置き場を、最初の cycle の前に覚える（それより
	// あとの書き込みだけで起きる）。
	w := newWatcher(opt, wake)
	wctx, stop := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		w.run(wctx)
	}()
	// 見張りは daemon と一緒に終える。
	defer func() {
		stop()
		<-watched
	}()

	interval := core.DefaultInterval
	for n := 1; ; n++ {
		c := Cycle{N: n, At: clock.Now()}
		w.begin()
		loaded, err := opt.Load(ctx, c.At)
		if err != nil {
			// 読めない cycle は何もしない。health にだけ残す（E-K11）。前の cycle の間隔を使う。
			c.Err, c.Rejected = err, load.IsReject(err)
			if rerr := cycle.RecordLoadError(opt.Record, clock, err); rerr != nil {
				c.Err = fmt.Errorf("%w（health も書けない: %v）", err, rerr)
			}
		} else {
			interval = loaded.Cycle.Interval
			in := cycle.FromLoaded(loaded, opt.Record, clock)
			in.Daemon = true
			r, err := cycle.Run(ctx, in)
			if err != nil {
				c.Err = err
			} else {
				c.Result = &r
			}
		}
		if beforeEnd != nil {
			beforeEnd()
		}
		w.end()
		c.Interval = interval
		if opt.OnCycle != nil {
			opt.OnCycle(c)
		}
		if ctx.Err() != nil || !wait(ctx, interval, wake) {
			return nil
		}
	}
}

// Sleep は間隔か wake か ctx の終わりまで待つ。ctx が終わったら false。
func Sleep(ctx context.Context, interval time.Duration, wake <-chan struct{}) bool {
	t := time.NewTimer(interval)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-t.C:
		return true
	}
}

// watcher は外からの wake・wake のファイル・intent のディレクトリ・依頼の置き場の変化を
// wake にまとめる。wake は 1 つに畳む（何度起こしても次の cycle は 1 回）。
//
// 依頼の置き場（承認・一時的な Policy・request、§2.2 の承認の待ち受け、E-L2・E-J4）は
// cycle も書く（依頼を出す・監査に残した印・期限切れや終えたものを消す・片づけた request を
// 消す）。cycle の間はそこを見ず、cycle の終わりに前に覚えたものと比べる。変わったファイルが
// 全部 cycle 自身の書いた・消したとおりなら起きない。ほかに 1 つでも変わったもの（cycle の
// 途中に人が書いたもの）があれば起きる。見分けられないときは起きる側に倒す。
type watcher struct {
	opt  Options
	wake chan<- struct{}
	mark string // wake のファイル（見張りだけが触る）
	sum  string // intent のディレクトリ（見張りだけが触る）

	mu   sync.Mutex
	busy bool                        // cycle の途中
	reqs map[string]record.FileStamp // 依頼の置き場の、最後に覚えたファイル
}

func newWatcher(opt Options, wake chan<- struct{}) *watcher {
	dir := opt.Record.Dir()
	return &watcher{opt: opt, wake: wake, mark: record.WakeMark(dir), sum: fingerprint(opt.IntentDir),
		reqs: record.RequestFiles(dir)}
}

func (w *watcher) poke() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// begin は cycle の始まり。前の cycle の書き込みの記録を捨てる。
func (w *watcher) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.busy = true
	w.opt.Record.TakeOwnWrites()
}

// end は cycle の終わり。cycle 自身の書き込みのほかに依頼の置き場が変わっていれば起きる。
func (w *watcher) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.busy = false
	cur := record.RequestFiles(w.opt.Record.Dir())
	if !ownChanges(w.reqs, cur, w.opt.Record.TakeOwnWrites()) {
		w.poke()
	}
	w.reqs = cur
}

// ownChanges は before から after への変化が全部 own（cycle が書いた・消したファイル）の
// とおりか。
func ownChanges(before, after map[string]record.FileStamp, own map[string]*record.FileStamp) bool {
	same := func(p string) bool {
		a, aok := after[p]
		if b, bok := before[p]; aok == bok && a == b {
			return true
		}
		o, ok := own[p]
		if !ok {
			return false
		}
		if o == nil {
			return !aok
		}
		return aok && a == *o
	}
	for p := range before {
		if !same(p) {
			return false
		}
	}
	for p := range after {
		if !same(p) {
			return false
		}
	}
	return true
}

// checkRequests は cycle の外で依頼の置き場を見て、変わっていれば起きる。
func (w *watcher) checkRequests() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.busy {
		return
	}
	if cur := record.RequestFiles(w.opt.Record.Dir()); !maps.Equal(cur, w.reqs) {
		w.reqs = cur
		w.poke()
	}
}

func (w *watcher) run(ctx context.Context) {
	t := time.NewTicker(PollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.opt.Wake:
			w.poke()
		case <-t.C:
			if m := record.WakeMark(w.opt.Record.Dir()); m != w.mark {
				w.mark = m
				w.poke()
			}
			if s := fingerprint(w.opt.IntentDir); s != w.sum {
				w.sum = s
				w.poke()
			}
			w.checkRequests()
		}
	}
}

// fingerprint は dir の下のファイルの名前・大きさ・更新時刻のハッシュ。
func fingerprint(dir string) string {
	if dir == "" {
		return ""
	}
	h := sha256.New()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			fmt.Fprintf(h, "%s err\n", p)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		fmt.Fprintf(h, "%s %d %d %v\n", p, info.Size(), info.ModTime().UnixNano(), d.IsDir())
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))
}
