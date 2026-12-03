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

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tjst-t/sakutei/v3/core"
)

// Stage 5 の置き場（§5.1）。runs/ は cycle（ロックを持つ処理）だけが書く。approvals/・
// temp-policies/・commands/ は CLI と承認ツールが書き（ロックは取らない。1 件 1
// ファイルを一時ファイル＋rename で）、cycle が読んで監査に残し、片づける。
const (
	runsDir     = "runs"
	approvalDir = "approvals"
	tempDir     = "temp-policies"
	commandDir  = "commands"
)

// Procedure の進みの状態。済んだ・取り消した Procedure は runs/ から消す（履歴は監査）。
const (
	RunRunning = "running"
	RunHalted  = "halted"
	// RunCleared は before_delete の Procedure が走り終わり、対象を消すのを待つ
	// （E-C3・N-C3）。消えたら（消すのをやめたら）runs/ から消す。
	RunCleared = "cleared"
)

// Run は Procedure 1 つ・対象 1 つの進み（§5.1 の runs/<procedure>/<target>.json、
// E-K5・N-K5・E-A2・E-F2）。観測の値は置かない（不変条件 1）。
type Run struct {
	Procedure string    `json:"procedure"`
	Target    string    `json:"target"` // 対象の ID（"<provider>/<kind>/<name>"）
	RunID     string    `json:"run_id"`
	StartedAt time.Time `json:"started_at"`
	StartedBy string    `json:"started_by,omitempty"` // sakutei start の --as（申請者）
	Step      int       `json:"step"`                 // 今の step（0 から）。step の数と同じなら step は全部済んだ
	StepName  string    `json:"step_name,omitempty"`
	// StepStartedAt は今の step に入った時刻（wait の for と step の timeout）。
	StepStartedAt time.Time `json:"step_started_at"`
	// Sending は送信中の記録。送る前に書き、送り終えたら消す。再開のときに残って
	// いれば二度送らず halt する（不変条件 16、E-A2・N-A2）。
	Sending *Sending `json:"sending,omitempty"`
	State   string   `json:"state"`
	Reason  string   `json:"reason,omitempty"` // halt した理由
	// Resume は halt した Procedure を続けるための承認の依頼（送れたか分からない・critical
	// の step で止まった、E-A5・E-K5）。
	Resume string `json:"resume,omitempty"`
	// Policies は policy の step で足した、この Procedure の間だけ効く Policy（E-Q3・N-D4）。
	Policies []TempPolicy `json:"policies,omitempty"`
	// Lane は起こすときに枠を使った allow の Policy（trigger: {policy: …}、E-A9）。
	Lane string `json:"lane,omitempty"`
	// Rollback は on_failure の rollback の step を流している（E-F2）。Step・StepName・
	// Sending は rollback の step を指す。Failure は rollback を始めた失敗の理由。
	Rollback bool   `json:"rollback,omitempty"`
	Failure  string `json:"failure,omitempty"`
	// Notified は Event Disruption を出した時刻（E-J8・E-H6）。書く step はこれから
	// notify_before だけ待つ。
	Notified *time.Time `json:"notified,omitempty"`
	// Disrupted は notify_before の待ちのあと、最初の書く step を実際に送り始めた時刻
	// （disruption の見積もりの起点）。cycle ごとにこれと今の時刻を比べ、見積もりを
	// 過ぎても走っていれば level Event DisruptionOverrun を出す。
	Disrupted *time.Time `json:"disrupted,omitempty"`
}

// Sending は送信中の記録。
type Sending struct {
	Step int       `json:"step"`
	Op   string    `json:"op"` // invoke の操作。critical の apply は "apply"
	At   time.Time `json:"at"`
}

func runPath(dir, procedure, target string) string {
	return filepath.Join(dir, runsDir, url.PathEscape(procedure), url.PathEscape(target)+".json")
}

// ReadRuns は runs/ の全部を読む。Record を作らず、ロックも取らない（plan）。
// ディレクトリが無ければ空。
func ReadRuns(dir string) ([]Run, error) {
	root := filepath.Join(dir, runsDir)
	procs, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Run
	for _, p := range procs {
		if !p.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(root, p.Name()))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") || strings.HasPrefix(f.Name(), ".") {
				continue
			}
			path := filepath.Join(root, p.Name(), f.Name())
			var r Run
			if err := readJSON(path, &r); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Procedure != out[j].Procedure {
			return out[i].Procedure < out[j].Procedure
		}
		return out[i].Target < out[j].Target
	})
	return out, nil
}

// Runs は Procedure の進みを読む。
func (r *Record) Runs() ([]Run, error) { return ReadRuns(r.dir) }

// WriteRun は Procedure の進みを書く。ロックを持つ処理だけが呼ぶ。
func (r *Record) WriteRun(run Run) error {
	path := runPath(r.dir, run.Procedure, run.Target)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeJSON(path, run)
}

// RemoveRun は済んだ・取り消した Procedure の進みを消す。
func (r *Record) RemoveRun(procedure, target string) error {
	err := os.Remove(runPath(r.dir, procedure, target))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// 承認の依頼の状態。
const (
	RequestPending  = "pending"
	RequestUsed     = "used"     // 承認を使った（実行の前に書く、不変条件 21）
	RequestRejected = "rejected" // 拒否された
	RequestExpired  = "expired"  // 期限が切れた
)

// ApprovalRequest は承認の依頼（approvals/<id>/request.json、E-L2・E-L6・N-L3）。
// cycle が書き、CLI と承認ツールは読むだけ。
type ApprovalRequest struct {
	ID        string     `json:"id"`
	Kind      string     `json:"kind"`    // change・gate・resume
	Subject   string     `json:"subject"` // 変える Resource、または Procedure の run と step
	Applicant string     `json:"applicant,omitempty"`
	Rules     []Rule     `json:"rules"`
	CreatedAt time.Time  `json:"created_at"`
	Expires   *time.Time `json:"expires,omitempty"` // 期限（無ければ無期限）
	State     string     `json:"state"`
	// Audited は監査に残した判断（承認者の名前 → 判断）。
	Audited map[string]string `json:"audited,omitempty"`
}

// Rule は依頼に要る承認 1 つ（該当する Policy・gate ごと）。
type Rule struct {
	From       string   `json:"from"` // policy の名前・gate の step
	N          int      `json:"n"`
	Of         []string `json:"of,omitempty"` // 空なら申請者でない誰でも
	Separation bool     `json:"separation,omitempty"`
}

// 判断。
const (
	Approve = "approve"
	Reject  = "reject"
)

// Decision は承認者 1 人の判断（approvals/<id>/by-<名前>.json）。CLI と承認ツール
// が書く。認証はしない（承認ツールが、手前で済ませた認証の結果から By を書く、§5.4）。
type Decision struct {
	By       string    `json:"by"`
	Decision string    `json:"decision"`
	Comment  string    `json:"comment,omitempty"`
	At       time.Time `json:"at"`
}

// Approval は依頼と判断の組。
type Approval struct {
	Request   ApprovalRequest
	Decisions []Decision // 名前順
}

var safeName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@-]*$`)

// ValidName は依頼の ID・承認者の名前・一時的な Policy の名前に使える文字か
// （ファイル名にする）。
func ValidName(s string) bool { return safeName.MatchString(s) && len(s) <= 200 }

// ReadApprovals は approvals/ の全部を読む（ID → 依頼と判断）。依頼の無い
// ディレクトリ（書きかけ）は飛ばす。Record を作らず、ロックも取らない。
func ReadApprovals(dir string) (map[string]Approval, error) {
	root := filepath.Join(dir, approvalDir)
	ents, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]Approval{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]Approval{}
	for _, e := range ents {
		if !e.IsDir() || !ValidName(e.Name()) {
			continue
		}
		a, ok, err := readApproval(root, e.Name())
		if err != nil {
			return nil, err
		}
		if ok {
			out[e.Name()] = a
		}
	}
	return out, nil
}

// ReadApproval は依頼 1 つを読む。無ければ false。
func ReadApproval(dir, id string) (Approval, bool, error) {
	if !ValidName(id) {
		return Approval{}, false, fmt.Errorf("依頼の ID %q に使えない文字がある", id)
	}
	return readApproval(filepath.Join(dir, approvalDir), id)
}

func readApproval(root, id string) (Approval, bool, error) {
	var a Approval
	err := readJSON(filepath.Join(root, id, "request.json"), &a.Request)
	if errors.Is(err, os.ErrNotExist) {
		return a, false, nil
	}
	if err != nil {
		return a, false, err
	}
	files, err := os.ReadDir(filepath.Join(root, id))
	if err != nil {
		return a, false, err
	}
	for _, f := range files {
		n := f.Name()
		if !strings.HasPrefix(n, "by-") || !strings.HasSuffix(n, ".json") {
			continue
		}
		var d Decision
		if err := readJSON(filepath.Join(root, id, n), &d); err != nil {
			return a, false, err
		}
		// ファイル名と中身の名前が違えば数えない（書き間違い・すり替え）。
		if "by-"+d.By+".json" != n {
			continue
		}
		a.Decisions = append(a.Decisions, d)
	}
	sort.Slice(a.Decisions, func(i, j int) bool { return a.Decisions[i].By < a.Decisions[j].By })
	return a, true, nil
}

// WriteRequest は依頼を書く。fresh なら前の判断を消してから書く（期限切れ・
// 使った依頼を新しく頼み直す）。ロックを持つ処理だけが呼ぶ。
func (r *Record) WriteRequest(req ApprovalRequest, fresh bool) error {
	if !ValidName(req.ID) {
		return fmt.Errorf("依頼の ID %q に使えない文字がある", req.ID)
	}
	d := filepath.Join(r.dir, approvalDir, req.ID)
	if fresh {
		files, err := os.ReadDir(d)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, f := range files {
			if strings.HasPrefix(f.Name(), "by-") {
				p := filepath.Join(d, f.Name())
				err := os.Remove(p)
				r.noteOwn(p, nil)
				if err != nil {
					return err
				}
			}
		}
	}
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	return r.writeOwnJSON(filepath.Join(d, "request.json"), req)
}

// WriteDecision は承認者 1 人の判断を書く（CLI・承認ツール）。
func WriteDecision(dir, id string, d Decision) error {
	if !ValidName(id) {
		return fmt.Errorf("依頼の ID %q に使えない文字がある", id)
	}
	if !ValidName(d.By) {
		return fmt.Errorf("承認者の名前 %q に使えない文字がある", d.By)
	}
	return writeJSON(filepath.Join(dir, approvalDir, id, "by-"+d.By+".json"), d)
}

// TempPolicy は一時的な Policy（temp-policies/<name>.json、§3.6、E-J4・N-Q1・
// N-Q2）。理由と期限が必須。CLI が書き、cycle が監査に残して期限で消す。
type TempPolicy struct {
	Name   string        `json:"name"`
	Select core.Selector `json:"select"`
	Mode   string        `json:"mode"` // report だけ（締める向きにしか効かない、不変条件 19）
	Reason string        `json:"reason"`
	By     string        `json:"by"`
	At     time.Time     `json:"at"`
	Until  time.Time     `json:"until"`
	// Ended は unfreeze で終えた（<name>.json.end から読む。cycle が監査に残してから消す）。
	Ended *Ended `json:"-"`
	// Audited は cycle が始まりを監査に残した。
	Audited bool `json:"audited,omitempty"`
}

// Ended は一時的な Policy を終えた人と理由。
type Ended struct {
	By     string    `json:"by"`
	Reason string    `json:"reason"`
	At     time.Time `json:"at"`
}

// Policy は一時的な Policy を core.Policy にする（report の Policy）。
func (t TempPolicy) Policy() core.Policy {
	return core.Policy{Name: t.Name, Select: t.Select, Mode: core.ModeReport, Until: t.Until, Reason: t.Reason, By: t.By}
}

// Validate は理由・期限・名前・mode を検証する（不変条件 22）。
func (t TempPolicy) Validate() error {
	switch {
	case !ValidName(t.Name):
		return fmt.Errorf("名前 %q に使えない文字がある", t.Name)
	case strings.TrimSpace(t.Reason) == "":
		return errors.New("理由（reason）を書く")
	case t.Until.IsZero():
		return errors.New("期限（until）を書く")
	case t.By == "":
		return errors.New("誰が（by）を書く")
	case t.Mode != "report":
		return fmt.Errorf("mode は report だけ（%q）", t.Mode)
	}
	return nil
}

func tempPath(dir, name string) string { return filepath.Join(dir, tempDir, name+".json") }

// ReadTempPolicies は temp-policies/ の全部を名前順で読む。読めないファイルが
// あればエラー（cycle は全体を止める側に寄せる、不変条件 22）。
func ReadTempPolicies(dir string) ([]TempPolicy, error) {
	root := filepath.Join(dir, tempDir)
	ents, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []TempPolicy
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || strings.HasPrefix(n, ".") || !strings.HasSuffix(n, ".json") {
			continue
		}
		t, _, err := ReadTempPolicy(dir, strings.TrimSuffix(n, ".json"))
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// ReadTempPolicy は 1 つ読む。無ければ false。
func ReadTempPolicy(dir, name string) (TempPolicy, bool, error) {
	if !ValidName(name) {
		return TempPolicy{}, false, fmt.Errorf("名前 %q に使えない文字がある", name)
	}
	var t TempPolicy
	path := tempPath(dir, name)
	err := readJSON(path, &t)
	if errors.Is(err, os.ErrNotExist) {
		return t, false, nil
	}
	if err != nil {
		return t, false, err
	}
	if t.Name != name {
		return t, false, fmt.Errorf("%s: 名前 %q がファイル名と違う", path, t.Name)
	}
	if err := t.Validate(); err != nil {
		return t, false, fmt.Errorf("%s: %w", path, err)
	}
	// 終えた記録は別のファイル（CLI と cycle が同じファイルを書き合わない）。
	var e Ended
	switch err := readJSON(path+".end", &e); {
	case err == nil:
		t.Ended = &e
	case !errors.Is(err, os.ErrNotExist):
		return t, false, err
	}
	return t, true, nil
}

// EndTempPolicy は一時的な Policy を終えた記録を書く（sakutei unfreeze）。cycle が監査に
// 残してから消す。
func EndTempPolicy(dir, name string, e Ended) error {
	if !ValidName(name) {
		return fmt.Errorf("名前 %q に使えない文字がある", name)
	}
	if strings.TrimSpace(e.Reason) == "" {
		return errors.New("理由（reason）を書く")
	}
	return writeJSON(tempPath(dir, name)+".end", e)
}

// WriteTempPolicy は一時的な Policy を書く（CLI。監査に残した印は cycle が付ける）。
func WriteTempPolicy(dir string, t TempPolicy) error {
	if err := t.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, tempDir), 0o755); err != nil {
		return err
	}
	return writeJSON(tempPath(dir, t.Name), t)
}

// RemoveTempPolicy は期限が切れた・終えた一時的な Policy を消す（cycle だけ）。
func (r *Record) RemoveTempPolicy(name string) error {
	for _, p := range []string{tempPath(r.dir, name), tempPath(r.dir, name) + ".end"} {
		err := os.Remove(p)
		r.noteOwn(p, nil)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// MarkTempPolicyAudited は始まりを監査に残した印を付ける（cycle だけ）。
func (r *Record) MarkTempPolicyAudited(t TempPolicy) error {
	t.Audited, t.Ended = true, nil
	return r.writeOwnJSON(tempPath(r.dir, t.Name), t)
}

// Command は CLI から cycle への頼み（commands/<名前>.json）：Procedure を起こす（start）・
// 取り消す（cancel）・provider のバージョンを受け入れる（accept-version）。cycle が監査に
// 残してから消す。
type Command struct {
	Kind      string    `json:"kind"` // start・cancel・accept-version
	Procedure string    `json:"procedure,omitempty"`
	Target    string    `json:"target,omitempty"`   // start の --target（名前）
	RunID     string    `json:"run_id,omitempty"`   // cancel
	Provider  string    `json:"provider,omitempty"` // accept-version
	Version   string    `json:"version,omitempty"`  // accept-version で受け入れるバージョン
	By        string    `json:"by"`
	Reason    string    `json:"reason,omitempty"`
	At        time.Time `json:"at"`
	File      string    `json:"-"` // 読んだファイルの名前
}

// WriteCommand は頼みを書く。名前は時刻と中身から作る。名前が「.」で始まる一時ファイルに
// 書き終えてから最終の名前へ link で付け、一時ファイルを消す（daemon と cycle は「.」で
// 始まるファイルを見ないので、書きかけの頼みを読まない）。最終の名前が既にあれば上書き
// せず、別の名前を選ぶ。
func WriteCommand(dir string, c Command) (string, error) {
	root := filepath.Join(dir, commandDir)
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return "", err
	}
	prefix := c.At.UTC().Format("20060102T150405.000000000") + "-" + c.Kind + "-"
	tmp, err := writeTemp(root, "."+prefix+"*.json", append(data, '\n'))
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp)
	for i := 0; i < 10000; i++ {
		name := prefix + commandSuffix() + ".json"
		err := linkFile(tmp, filepath.Join(root, name))
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("%s: 空いている頼みの名前が見つからない", root)
}

// linkFile と commandSuffix は WriteCommand が使う（テストで差し替える）。
var (
	linkFile      = os.Link
	commandSuffix = func() string { return strconv.FormatUint(uint64(rand.Uint32()), 10) }
)

// Commands は頼みを名前順（書いた順）に読む。
func (r *Record) Commands() ([]Command, error) { return ReadCommands(r.dir) }

// ReadCommands はロックを取らずに頼みを読む（plan）。
func ReadCommands(dir string) ([]Command, error) {
	root := filepath.Join(dir, commandDir)
	ents, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Command
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || strings.HasPrefix(n, ".") || !strings.HasSuffix(n, ".json") {
			continue
		}
		var c Command
		if err := readJSON(filepath.Join(root, n), &c); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		c.File = n
		out = append(out, c)
	}
	return out, nil
}

// RemoveCommand は片づけた頼みを消す。
func (r *Record) RemoveCommand(file string) error {
	p := filepath.Join(r.dir, commandDir, filepath.Base(file))
	err := os.Remove(p)
	r.noteOwn(p, nil)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Requests は CLI・承認ツールが書く置き場（daemon は書き込みがあれば wake する、§2.2）。
func Requests(dir string) []string {
	return []string{filepath.Join(dir, approvalDir), filepath.Join(dir, tempDir), filepath.Join(dir, commandDir)}
}

// FileStamp はファイルの大きさと更新時刻。
type FileStamp struct {
	Size    int64
	ModTime int64 // UnixNano
}

func stampOf(info fs.FileInfo) FileStamp {
	return FileStamp{Size: info.Size(), ModTime: info.ModTime().UnixNano()}
}

// RequestFiles は依頼の置き場（Requests）のファイル（パス → 大きさと更新時刻）。
// 書きかけの一時ファイル（名前が「.」で始まる）とディレクトリは数えない（読む側も見ない）。
func RequestFiles(dir string) map[string]FileStamp {
	out := map[string]FileStamp{}
	for _, root := range Requests(dir) {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
				return nil
			}
			if info, err := d.Info(); err == nil {
				out[p] = stampOf(info)
			}
			return nil
		})
	}
	return out
}

// TakeOwnWrites は、前に呼んでからこの Record（cycle）が依頼の置き場に書いた・消した
// ファイルを返して忘れる（パス → 書いたときの大きさと更新時刻。nil は消した）。daemon が
// cycle 自身の書き込みで起きないために使う（§2.2）。
func (r *Record) TakeOwnWrites() map[string]*FileStamp {
	r.mu.Lock()
	defer r.mu.Unlock()
	own := r.own
	r.own = nil
	return own
}

func (r *Record) noteOwn(path string, st *FileStamp) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.own == nil {
		r.own = map[string]*FileStamp{}
	}
	r.own[path] = st
}

// writeOwnJSON は writeJSON と同じく書き、cycle 自身の書き込みとして覚える。
func (r *Record) writeOwnJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	st, err := writeFileStamp(path, append(data, '\n'))
	if err == nil {
		r.noteOwn(path, &st)
	}
	return err
}

func readJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(data, '\n'))
}
