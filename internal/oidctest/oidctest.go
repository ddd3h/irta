// Package oidctest は、共有メールアプリのOpenID Connectの受け答えをまねる、テスト用のサーバー。
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"
)

const (
	ClientID = "app_test"
	Secret   = "swa_secret_+/=test-only-value-0123456789"
)

type Claims map[string]any

type Server struct {
	t   testing.TB
	URL string

	mu     sync.Mutex
	key    *rsa.PrivateKey
	kid    string
	codes  map[string]grant
	Loads  int               // 公開鍵を取りに来た回数
	Change func(h, c Claims) // IDトークンに署名する直前に、中身を変える
}

type grant struct {
	query  url.Values
	claims Claims
}

func New(t testing.TB) *Server {
	s := &Server{t: t, codes: map[string]grant{}, Change: func(h, c Claims) {}}
	s.Rotate()
	mux := http.NewServeMux()
	answer := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, 200, Claims{"issuer": s.URL, "authorization_endpoint": s.URL + "/sso/authorize", "token_endpoint": s.URL + "/api/sso/token", "jwks_uri": s.URL + "/api/sso/jwks"})
	})
	mux.HandleFunc("GET /api/sso/jwks", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Loads++
		b64 := base64.RawURLEncoding.EncodeToString
		answer(w, 200, Claims{"keys": []Claims{{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": s.kid,
			"n": b64(s.key.N.Bytes()), "e": b64(big.NewInt(int64(s.key.E)).Bytes())}}})
	})
	mux.HandleFunc("POST /api/sso/token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		id, _ = url.QueryUnescape(id)
		secret, _ = url.QueryUnescape(secret)
		if id != ClientID || secret != Secret {
			answer(w, 401, Claims{"error": "invalid_client"})
			return
		}
		s.mu.Lock()
		g, ok := s.codes[r.FormValue("code")]
		delete(s.codes, r.FormValue("code"))
		s.mu.Unlock()
		sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
		if !ok || r.FormValue("grant_type") != "authorization_code" || r.FormValue("redirect_uri") != g.query.Get("redirect_uri") ||
			base64.RawURLEncoding.EncodeToString(sum[:]) != g.query.Get("code_challenge") {
			answer(w, 400, Claims{"error": "invalid_grant"})
			return
		}
		head := Claims{"alg": "RS256", "typ": "JWT"}
		s.Change(head, g.claims)
		answer(w, 200, Claims{"token_type": "Bearer", "access_token": "unused", "id_token": s.Sign(head, g.claims)})
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	s.URL = ts.URL
	return s
}

// Rotate は署名鍵を入れ替える。前の鍵は公開をやめる。
func (s *Server) Rotate() {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key, s.kid = key, fmt.Sprintf("key-%d", time.Now().UnixNano())
}

// Approve は、irtaが送ったURLで本人確認が済んだことにして、ブラウザが戻るときのクエリを返す。
func (s *Server) Approve(authorizeURL string, person Claims) url.Values {
	s.t.Helper()
	u, err := url.Parse(authorizeURL)
	q := u.Query()
	if err != nil || u.Path != "/sso/authorize" || q.Get("client_id") != ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" {
		s.t.Fatalf("認証を始めるURLが正しくない: %s", authorizeURL)
	}
	now := time.Now().Unix()
	c := Claims{"iss": s.URL, "aud": ClientID, "iat": now, "exp": now + 300, "nonce": q.Get("nonce")}
	for k, v := range person {
		c[k] = v
	}
	code := rand.Text()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes[code] = grant{q, c}
	return url.Values{"code": {code}, "state": {q.Get("state")}, "iss": {s.URL}}
}

// Logout は、ログアウトの通知に入れるトークンを作る。
func (s *Server) Logout(more Claims) string {
	now := time.Now().Unix()
	c := Claims{"iss": s.URL, "aud": ClientID, "iat": now, "exp": now + 120, "jti": rand.Text(),
		"events": Claims{"http://schemas.openid.net/event/backchannel-logout": Claims{}}}
	for k, v := range more {
		c[k] = v
	}
	return s.Sign(Claims{"alg": "RS256", "typ": "logout+jwt"}, c)
}

// Sign は今の鍵で署名する。head に kid がなければ、今の鍵の名前を入れる。
func (s *Server) Sign(head, claims Claims) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if head["kid"] == nil {
		head["kid"] = s.kid
	}
	part := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	text := part(head) + "." + part(claims)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(nil, s.key, crypto.SHA256, sum[:])
	if err != nil {
		s.t.Fatal(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}
