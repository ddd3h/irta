// Package auth はパスワード、セッションの鍵、ログイン試行の制限、共有メールからの本人確認を扱う。
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"regexp"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

// bcryptは1回の計算に使うメモリが約4KBで済む。Argon2idは推奨設定で19MB以上を使い、
// 64MBの上限で動かすこのサービスには合わない。
const DefaultCost = 12

// Cost はパスワード1回の計算量。テストだけが下げる。
var Cost = DefaultCost

// 同時に計算するパスワード照合の数。CPUを使い切らないための上限。
var hashing = make(chan struct{}, 2)

// 利用者がいないときも同じ時間だけ計算し、ユーザー名の有無を時間差から読めなくする。
var dummyHash = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte(rand.Text()), Cost)
	return h
})

func CheckPasswordRules(pw string) error {
	if utf8.RuneCountInString(pw) < 12 {
		return errors.New("パスワードは12文字以上にしてください")
	}
	if len(pw) > 72 {
		return errors.New("パスワードは72バイト以内にしてください")
	}
	return nil
}

func HashPassword(pw string) (string, error) {
	if err := CheckPasswordRules(pw); err != nil {
		return "", err
	}
	hashing <- struct{}{}
	defer func() { <-hashing }()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), Cost)
	return string(h), err
}

// VerifyPassword は hash が空（パスワードのない利用者や、存在しない利用者）でも同じだけ計算する。
func VerifyPassword(hash, pw string) bool {
	hashing <- struct{}{}
	defer func() { <-hashing }()
	h := []byte(hash)
	if hash == "" {
		h = dummyHash()
	}
	return bcrypt.CompareHashAndPassword(h, []byte(pw)) == nil && hash != ""
}

// NewToken は推測できない乱数の文字列を作る（約130ビット）。
func NewToken() string { return rand.Text() }

// HashToken はセッションの鍵をDBに保存する形にする。
func HashToken(t string) string {
	sum := sha256.Sum256([]byte(t))
	return hex.EncodeToString(sum[:])
}

var usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

func ValidUsername(s string) bool { return usernamePattern.MatchString(s) }
