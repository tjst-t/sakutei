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

package httpclient

import (
	"errors"
	"fmt"
	"net/http"
)

// Kind は送信のエラーと応答の状態コードの分類。
type Kind int

const (
	// KindUnreachable は届かない（名前を引けない・接続できない・接続が切れた・
	// 応答を読み切れない）。判断できない側（Undecidable）。
	KindUnreachable Kind = iota + 1
	// KindTimeout は 1 回の送信の上限（Config.Timeout）を超えた。判断できない側。
	KindTimeout
	// KindCanceled は要求の context が終わった（取り消し・全体の期限）。判断
	// できない側。
	KindCanceled
	// KindCertificate はサーバの証明書を確かめられない。設定を直さない限り治らない。
	KindCertificate
	// KindCredentials は Authorizer が credential を用意できなかった（送っていない）。
	KindCredentials
	// KindServer は 5xx の応答。相手の側の都合なので判断できない側。
	KindServer
	// KindAuth は 401・403 の応答。
	KindAuth
	// KindRequest は 401・403 以外の 4xx の応答（相手が要求を拒んだ）。
	KindRequest
)

func (k Kind) String() string {
	switch k {
	case KindUnreachable:
		return "届かない"
	case KindTimeout:
		return "時間切れ"
	case KindCanceled:
		return "取り消された"
	case KindCertificate:
		return "証明書を確かめられない"
	case KindCredentials:
		return "credential を用意できない"
	case KindServer:
		return "相手のエラー"
	case KindAuth:
		return "認証の失敗"
	case KindRequest:
		return "要求を拒否された"
	}
	return "不明"
}

// Undecidable は k が「相手の状態を判断できない」分類（届かない・時間切れ・
// 取り消し・5xx）かを返す。provider はこのとき観測を Unknown にする。
func (k Kind) Undecidable() bool {
	switch k {
	case KindUnreachable, KindTimeout, KindCanceled, KindServer:
		return true
	}
	return false
}

// StatusKind は応答の状態コードを分ける。2xx・3xx（と 1xx）は 0。
func StatusKind(code int) Kind {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return KindAuth
	case code >= 500:
		return KindServer
	case code >= 400:
		return KindRequest
	}
	return 0
}

// Error は Do の送信のエラー。credential の値と URL の query は持たない。
type Error struct {
	Kind   Kind
	Method string
	// URL は送った先（query を除く）。
	URL string
	// StatusCode は応答があったときの状態コード（本文を読み切れなかったとき。
	// 無ければ 0）。
	StatusCode int
	// Err は下の原因（net/http・TLS・Authorizer のエラー）。
	Err error
}

func (e *Error) Error() string {
	s := fmt.Sprintf("%s %s: %s", e.Method, e.URL, e.Kind)
	if e.StatusCode != 0 {
		s += fmt.Sprintf("（HTTP %d）", e.StatusCode)
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// KindOf は err の中の *Error の分類を返す（無ければ 0）。
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// Undecidable は err が「相手の状態を判断できない」エラー（KindOf(err).Undecidable()）
// かを返す。
func Undecidable(err error) bool { return KindOf(err).Undecidable() }
