package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// OIDC は、共有メールアプリのアカウントでのログイン（OpenID Connect）のうち、irta側の処理を行う。
// 使うのは Authorization Code Flow と PKCE の組み合わせだけで、署名は RS256 だけを受け付ける。
// 共有メール側の仕様は、共有メールのリポジトリの docs/40_sso.md にある。
type OIDC struct {
	issuer, clientID, secret, redirectURI string

	client *http.Client
	Now    func() time.Time

	mu      sync.Mutex
	server  *oidcServer
	fetched time.Time
}

// oidcServer は共有メールが公開している接続先と公開鍵。
type oidcServer struct {
	Issuer    string `json:"issuer"`
	Authorize string `json:"authorization_endpoint"`
	Token     string `json:"token_endpoint"`
	JWKS      string `json:"jwks_uri"`

	keys map[string]*rsa.PublicKey
}

// Flow は1回のログインの間だけ使う値。始めたブラウザのCookieに控えておく。
type Flow struct{ State, Nonce, Verifier string }

// Identity は共有メールが確かめた本人の情報。
type Identity struct {
	Subject     string
	Name        string
	Email       string
	Departments []string
	SessionID   string // 共有メール側でのこのログインのID。ログアウトの通知で使う
}

const (
	oidcCacheFor     = time.Hour
	oidcRefetchAfter = 10 * time.Second // 知らない鍵のたびに取りに行くと、偽の通知で通信を起こせてしまう
	oidcSkew         = time.Minute
	oidcMaxToken     = 16 << 10
	logoutEvent      = "http://schemas.openid.net/event/backchannel-logout"
)

// ErrIdentity は、受け取った内容が正しくないか、期限が切れていることを表す。
// 共有メールにつながらないときや、設定が違うときのエラーとは区別する。
var ErrIdentity = errors.New("本人確認の情報が正しくないか、期限が切れています")

var oauthError = regexp.MustCompile(`^[a-z_]{1,40}$`)

func NewOIDC(issuer, clientID, secret, redirectURI string) *OIDC {
	return &OIDC{
		issuer: issuer, clientID: clientID, secret: secret, redirectURI: redirectURI, Now: time.Now,
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport:     &http.Transport{MaxIdleConns: 1, IdleConnTimeout: 10 * time.Second, Proxy: nil},
		},
	}
}

// Begin はログインを始める。返したURLへブラウザを送り、Flow は戻ってくるまで控えておく。
func (o *OIDC) Begin(ctx context.Context) (string, Flow, error) {
	s, err := o.load(ctx, "")
	if err != nil {
		return "", Flow{}, err
	}
	f := Flow{NewToken(), NewToken(), NewToken() + NewToken()} // PKCEの値は43文字以上と決まっている
	challenge := sha256.Sum256([]byte(f.Verifier))
	return s.Authorize + "?" + url.Values{
		"response_type": {"code"}, "client_id": {o.clientID}, "redirect_uri": {o.redirectURI},
		"scope": {"openid profile email departments"}, "state": {f.State}, "nonce": {f.Nonce},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}.Encode(), f, nil
}

// Finish は、共有メールから戻ってきたときのクエリを確かめ、本人の情報を受け取る。
func (o *OIDC) Finish(ctx context.Context, q url.Values, f Flow) (*Identity, error) {
	// iss を確かめるのは、別の提供元の応答を混ぜられないようにするため（RFC 9207）。
	if f.State == "" || f.Nonce == "" || !same(q.Get("state"), f.State) || q.Get("iss") != o.issuer {
		return nil, ErrIdentity
	}
	if e := q.Get("error"); e != "" {
		if !oauthError.MatchString(e) {
			e = "不明な理由"
		}
		return nil, fmt.Errorf("共有メールがログインを断りました: %s", e)
	}
	s, err := o.load(ctx, "")
	if err != nil {
		return nil, err
	}
	body := url.Values{"grant_type": {"authorization_code"}, "code": {q.Get("code")}, "redirect_uri": {o.redirectURI}, "code_verifier": {f.Verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.Token, strings.NewReader(body.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(o.clientID), url.QueryEscape(o.secret))
	var answer struct {
		IDToken string `json:"id_token"`
	}
	if err := o.call(req, &answer); err != nil {
		return nil, err
	}
	c, err := o.verify(ctx, answer.IDToken, "JWT")
	if err != nil {
		return nil, err
	}
	if c.Subject == "" || !same(c.Nonce, f.Nonce) {
		return nil, ErrIdentity
	}
	id := &Identity{Subject: c.Subject, Name: c.Name, Email: c.Email, SessionID: c.SessionID}
	for _, d := range c.Departments {
		id.Departments = append(id.Departments, d.Name)
	}
	return id, nil
}

// VerifyLogout は「ログインを終わらせた」という通知を確かめ、誰の、どのログインかを返す。
// sid が空なら、その人のすべてのログインを指す。
func (o *OIDC) VerifyLogout(ctx context.Context, token string) (sub, sid string, err error) {
	c, err := o.verify(ctx, token, "logout+jwt")
	if err != nil {
		return "", "", err
	}
	if _, ok := c.Events[logoutEvent]; !ok || c.Subject == "" || c.Nonce != "" {
		return "", "", ErrIdentity
	}
	return c.Subject, c.SessionID, nil
}

type oidcClaims struct {
	Issuer      string   `json:"iss"`
	Audience    audience `json:"aud"`
	Subject     string   `json:"sub"`
	IssuedAt    int64    `json:"iat"`
	Expires     int64    `json:"exp"`
	Nonce       string   `json:"nonce"`
	SessionID   string   `json:"sid"`
	Name        string   `json:"name"`
	Email       string   `json:"email"`
	Departments []struct {
		Name string `json:"name"`
	} `json:"departments"`
	Events map[string]json.RawMessage `json:"events"`
}

// audience は宛先。規格では文字列でも配列でもよいので、宛先が1つだけの配列も受け付ける。
type audience string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) != nil {
		var many []string
		if err := json.Unmarshal(b, &many); err != nil || len(many) != 1 {
			return ErrIdentity
		}
		one = many[0]
	}
	*a = audience(one)
	return nil
}

// verify は署名、種類、発行元、宛先、期限を確かめる。typ を見るので、IDトークンを通知として使うことはできない。
func (o *OIDC) verify(ctx context.Context, token, typ string) (*oidcClaims, error) {
	part := strings.Split(token, ".")
	if len(token) > oidcMaxToken || len(part) != 3 {
		return nil, ErrIdentity
	}
	var head struct {
		Alg  string          `json:"alg"`
		Kid  string          `json:"kid"`
		Typ  string          `json:"typ"`
		Crit json.RawMessage `json:"crit"`
	}
	if !decodePart(part[0], &head) || head.Alg != "RS256" || head.Kid == "" || !strings.EqualFold(head.Typ, typ) || head.Crit != nil {
		return nil, ErrIdentity
	}
	s, err := o.load(ctx, head.Kid)
	if err != nil {
		return nil, err
	}
	key := s.keys[head.Kid]
	sig, err := base64.RawURLEncoding.DecodeString(part[2])
	if key == nil || err != nil {
		return nil, ErrIdentity
	}
	sum := sha256.Sum256([]byte(part[0] + "." + part[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) != nil {
		return nil, ErrIdentity
	}
	var c oidcClaims
	now := o.Now()
	if !decodePart(part[1], &c) || c.Issuer != o.issuer || string(c.Audience) != o.clientID ||
		!now.Before(time.Unix(c.Expires, 0).Add(oidcSkew)) || time.Unix(c.IssuedAt, 0).After(now.Add(oidcSkew)) {
		return nil, ErrIdentity
	}
	return &c, nil
}

// load は接続先と公開鍵を返す。起動時ではなく最初に使うときに取るので、共有メールが止まっていてもirtaは起動する。
// 覚えていない鍵 kid を求められたら、鍵が入れ替わったとみなして取り直す。
func (o *OIDC) load(ctx context.Context, kid string) (*oidcServer, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if s, age := o.server, o.Now().Sub(o.fetched); s != nil && age < oidcCacheFor {
		if kid == "" || s.keys[kid] != nil || age < oidcRefetchAfter {
			return s, nil
		}
	}
	var s oidcServer
	if err := o.get(ctx, o.issuer+"/.well-known/openid-configuration", &s); err != nil {
		return nil, err
	}
	// 秘密鍵を送る相手なので、発行元と同じホストの中だけを使う。
	for _, u := range []string{s.Authorize, s.Token, s.JWKS} {
		if s.Issuer != o.issuer || !strings.HasPrefix(u, o.issuer+"/") {
			return nil, errors.New("共有メールの接続情報が IRTA_WEBMAIL_URL と合いません（共有メールの管理画面に出る issuer と同じ値にしてください）")
		}
	}
	var set struct {
		Keys []struct {
			Kty, Kid, Use, N, E string
		}
	}
	if err := o.get(ctx, s.JWKS, &set); err != nil {
		return nil, err
	}
	s.keys = map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		n, errN := base64.RawURLEncoding.DecodeString(k.N)
		e, errE := base64.RawURLEncoding.DecodeString(k.E)
		if k.Kty != "RSA" || k.Kid == "" || (k.Use != "" && k.Use != "sig") || errN != nil || errE != nil || len(n) < 256 || len(e) > 4 {
			continue
		}
		s.keys[k.Kid] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
	}
	o.server, o.fetched = &s, o.Now()
	return &s, nil
}

func (o *OIDC) get(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	return o.call(req, out)
}

// call のエラー文には、相手の応答のうちエラーの種類だけを入れる。送った値は入れない。
func (o *OIDC) call(req *http.Request, out any) error {
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "irta")
	res, err := o.client.Do(req)
	if err != nil {
		return fmt.Errorf("共有メールに接続できません: %w", err)
	}
	defer res.Body.Close()
	body := json.NewDecoder(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if body.Decode(&e) != nil || !oauthError.MatchString(e.Error) {
			e.Error = "理由は不明"
		}
		if e.Error == "invalid_grant" {
			return ErrIdentity // 期限切れか、2回目の使用。もう一度ログインすれば直る
		}
		return fmt.Errorf("共有メールが %s に %d を返しました: %s", req.URL.Path, res.StatusCode, e.Error)
	}
	if err := body.Decode(out); err != nil {
		return fmt.Errorf("共有メールの %s の応答を読めません", req.URL.Path)
	}
	return nil
}

func decodePart(s string, out any) bool {
	b, err := base64.RawURLEncoding.DecodeString(s)
	return err == nil && json.Unmarshal(b, out) == nil
}

func same(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
