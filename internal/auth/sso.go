package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// Assertion は共有メールアプリが「この人は今ログインしている」と伝える署名付きの内容。
//
//	token = base64url(JSON) + "." + base64url(HMAC-SHA256(鍵, "irta-sso-v1." + base64url(JSON)))
//
// 鍵は両方のサーバーだけが知る。共有メール側の実装は integrations/shared-webmail-app にある。
type Assertion struct {
	Issuer   string `json:"iss"`
	Audience string `json:"aud"`
	Nonce    string `json:"nonce"`
	Subject  string `json:"sub"`
	Name     string `json:"name"`
	Email    string `json:"email"`
	IssuedAt int64  `json:"iat"`
	Expires  int64  `json:"exp"`
}

const (
	ssoIssuer   = "shared-webmail-app"
	ssoPrefix   = "irta-sso-v1."
	ssoMaxLife  = 2 * time.Minute
	ssoMaxSkew  = 30 * time.Second
	ssoMaxToken = 4096
)

var ErrAssertion = errors.New("本人確認の情報が正しくないか、期限が切れています")

// SSO は共有メールからの本人確認を検証する。同じ確認は2回使えない。
type SSO struct {
	key      []byte
	audience string
	Now      func() time.Time

	mu   sync.Mutex
	used map[string]time.Time
}

func NewSSO(secret, audience string) *SSO {
	return &SSO{key: []byte(secret), audience: audience, Now: time.Now, used: map[string]time.Time{}}
}

func (s *SSO) sign(payload string) []byte {
	m := hmac.New(sha256.New, s.key)
	m.Write([]byte(ssoPrefix + payload))
	return m.Sum(nil)
}

// Sign は検証と対になる署名を作る（開発用の模擬サーバーとテストで使う）。
func (s *SSO) Sign(a Assertion) string {
	b, _ := json.Marshal(a)
	p := base64.RawURLEncoding.EncodeToString(b)
	return p + "." + base64.RawURLEncoding.EncodeToString(s.sign(p))
}

// Verify は token を検証する。nonce はこのブラウザのCookieに控えておいた値。
func (s *SSO) Verify(token, nonce string) (*Assertion, error) {
	payload, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > ssoMaxToken || nonce == "" {
		return nil, ErrAssertion
	}
	mac, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(mac, s.sign(payload)) {
		return nil, ErrAssertion
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, ErrAssertion
	}
	var a Assertion
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, ErrAssertion
	}
	now, iat, exp := s.Now(), time.Unix(a.IssuedAt, 0), time.Unix(a.Expires, 0)
	switch {
	case a.Issuer != ssoIssuer, a.Audience != s.audience, a.Subject == "":
		return nil, ErrAssertion
	case !now.Before(exp), iat.After(now.Add(ssoMaxSkew)), exp.Sub(iat) > ssoMaxLife:
		return nil, ErrAssertion
	case subtle.ConstantTimeCompare([]byte(a.Nonce), []byte(nonce)) != 1:
		return nil, ErrAssertion
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	for n, t := range s.used {
		if now.After(t) {
			delete(s.used, n)
		}
	}
	if _, dup := s.used[a.Nonce]; dup {
		return nil, ErrAssertion
	}
	s.used[a.Nonce] = exp
	return &a, nil
}
