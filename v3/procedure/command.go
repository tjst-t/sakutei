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

package procedure

// command.go — step exec（§3.7、N-T3・E-T1）。
//
//   - どこで：Sakutei（cycle を回すプロセス）と同じホストで、同じ利用者の権限で動かす。
//     sudo・ssh はしない（要るならコマンドの中で）。在りかは接続設定の commands に
//     絶対パスで書き、intent は名前と引数だけを書く。シェルを通さない。
//   - 環境：PATH・HOME・LANG・TZ と、SAKUTEI_PROCEDURE・SAKUTEI_RUN_ID・SAKUTEI_STEP・
//     SAKUTEI_TARGET だけを渡す（Sakutei の環境の credential を渡さない）。stdin は空。
//   - 時間切れ：step の timeout（既定 core.DefaultExecTimeout）を過ぎたら止めて失敗にする。
//   - 出力：stdout・stderr は読まずに捨てる。Record・audit・Event・結果には終了コード
//     だけを残す（コマンドの出力に秘密が混じっても外に出さない）。残したい記録は
//     コマンドが自分で書く。
//   - 動かせなかった（無い・実行できない）なら core.ErrNotSent（次の cycle に動かし直す）。
//     動かしたあとの失敗・時間切れは「やったか分からない」で、二度動かさない（不変条件 16）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
)

// passEnv は Sakutei の環境からコマンドに渡す変数。
var passEnv = []string{"PATH", "HOME", "LANG", "TZ"}

// RunCommand は path を args で 1 回動かし、終わるか timeout まで待つ。env はコマンドに
// 足す環境変数（"名前=値"）。
func RunCommand(ctx context.Context, path string, args, env []string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = core.DefaultExecTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	for _, k := range passEnv {
		if v, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	// 止めたあと、子のプロセスが残っても待ち続けない。
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: コマンドを動かせない: %v", core.ErrNotSent, err)
	}
	err := cmd.Wait()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("timeout %s を過ぎたので止めた", timeout)
	}
	if err == nil {
		return nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ee.ExitCode() >= 0 {
			return fmt.Errorf("終了コード %d", ee.ExitCode())
		}
		return fmt.Errorf("止まった（%s）", ee.ProcessState)
	}
	return fmt.Errorf("コマンドを待てない: %v", err)
}
