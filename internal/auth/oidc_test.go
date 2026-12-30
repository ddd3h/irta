package auth_test

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/ddd3h/irta/internal/auth"
	"github.com/ddd3h/irta/internal/oidctest"
)

type claims = oidctest.Claims

const callback = "https://irta.example.com/auth/webmail/callback"

func TestOIDCLogin(t *testing.T) {
	p := oidctest.New(t)
	o := auth.NewOIDC(p.URL, oidctest.ClientID, oidctest.Secret, callback)
	login := func(change func(q url.Values, f *auth.Flow)) (*auth.Identity, error) {
		t.Helper()
		to, f, err := o.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		q := p.Approve(to, claims{"sub": "u1", "name": "山田 太郎", "email": "taro@example.com", "sid": "s1", "departments": []claims{{"id": "d1", "name": "研究部"}, {"id": "d2", "name": "開発部"}}})
		change(q, &f)
		return o.Finish(t.Context(), q, f)
	}
	same := func(url.Values, *auth.Flow) {}

	id, err := login(same)
	if err != nil || id.Subject != "u1" || id.Name != "山田 太郎" || id.Email != "taro@example.com" || id.SessionID != "s1" || strings.Join(id.Departments, ",") != "研究部,開発部" {
		t.Fatalf("正しいログイン: %+v %v", id, err)
	}
	if p.Loads != 1 {
		t.Errorf("公開鍵を%d回取りに行った", p.Loads)
	}

	for name, change := range map[string]func(url.Values, *auth.Flow){
		"別のstate":    func(q url.Values, _ *auth.Flow) { q.Set("state", "x") },
		"控えがない":      func(_ url.Values, f *auth.Flow) { *f = auth.Flow{} },
		"空のstate":    func(q url.Values, f *auth.Flow) { q.Del("state"); f.State = "" },
		"別のnonce":    func(_ url.Values, f *auth.Flow) { f.Nonce = "x" },
		"空のnonce":    func(_ url.Values, f *auth.Flow) { f.Nonce = "" },
		"別のverifier": func(_ url.Values, f *auth.Flow) { f.Verifier = strings.Repeat("x", 43) },
		"別の提供元":      func(q url.Values, _ *auth.Flow) { q.Set("iss", "https://evil.example.com") },
		"知らないコード":    func(q url.Values, _ *auth.Flow) { q.Set("code", "x") },
	} {
		if _, err := login(change); !errors.Is(err, auth.ErrIdentity) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := login(func(q url.Values, _ *auth.Flow) { q.Set("error", "access_denied") }); err == nil || errors.Is(err, auth.ErrIdentity) || !strings.Contains(err.Error(), "access_denied") {
		t.Errorf("断られたとき: %v", err)
	}

	now := time.Now().Unix()
	for name, change := range map[string]func(h, c claims){
		"別の宛先":      func(_, c claims) { c["aud"] = "other" },
		"宛先が2つ":     func(_, c claims) { c["aud"] = []string{oidctest.ClientID, "other"} },
		"別の発行元":     func(_, c claims) { c["iss"] = "https://evil.example.com" },
		"期限切れ":      func(_, c claims) { c["exp"] = now - 120 },
		"期限がない":     func(_, c claims) { delete(c, "exp") },
		"未来の発行":     func(_, c claims) { c["iat"] = now + 600 },
		"利用者がない":    func(_, c claims) { delete(c, "sub") },
		"署名なし":      func(h, _ claims) { h["alg"] = "none" },
		"共通鍵の署名":    func(h, _ claims) { h["alg"] = "HS256" },
		"知らない鍵":     func(h, _ claims) { h["kid"] = "x" },
		"別の種類":      func(h, _ claims) { h["typ"] = "logout+jwt" },
		"未対応の必須の拡張": func(h, _ claims) { h["crit"] = []string{"x"} },
	} {
		p.Change = change
		if _, err := login(same); !errors.Is(err, auth.ErrIdentity) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p.Change = func(_, c claims) { c["aud"] = []string{oidctest.ClientID} }
	if _, err := login(same); err != nil {
		t.Errorf("宛先が1つの配列: %v", err)
	}
}

func TestOIDCKeyRotation(t *testing.T) {
	p := oidctest.New(t)
	o := auth.NewOIDC(p.URL, oidctest.ClientID, oidctest.Secret, callback)
	now := time.Now()
	o.Now = func() time.Time { return now }
	check := func(token string) error { _, _, err := o.VerifyLogout(t.Context(), token); return err }
	old := p.Logout(claims{"sub": "u1"})
	if err := check(old); err != nil {
		t.Fatal(err)
	}
	p.Rotate()
	fresh := p.Logout(claims{"sub": "u1"})
	for range 20 { // 知らない鍵を続けて送られても、取りに行く回数は増えない
		if err := check(fresh); !errors.Is(err, auth.ErrIdentity) {
			t.Fatalf("取り直す前: %v", err)
		}
	}
	if p.Loads != 1 {
		t.Errorf("公開鍵を%d回取りに行った", p.Loads)
	}
	now = now.Add(11 * time.Second)
	if err := check(fresh); err != nil {
		t.Errorf("新しい鍵: %v", err)
	}
	if err := check(old); !errors.Is(err, auth.ErrIdentity) {
		t.Errorf("公開をやめた鍵: %v", err)
	}
}

func TestOIDCLogout(t *testing.T) {
	p := oidctest.New(t)
	o := auth.NewOIDC(p.URL, oidctest.ClientID, oidctest.Secret, callback)
	if sub, sid, err := o.VerifyLogout(t.Context(), p.Logout(claims{"sub": "u1", "sid": "s1"})); err != nil || sub != "u1" || sid != "s1" {
		t.Errorf("正しい通知: %q %q %v", sub, sid, err)
	}
	good := p.Logout(claims{"sub": "u1"})
	other := oidctest.New(t)
	other.URL = p.URL
	for name, token := range map[string]string{
		"空": "", "形が違う": "a.b.c", "長すぎる": strings.Repeat("a", 20000) + ".b.c",
		"書き換え":        good[:len(good)-8] + "AAAAAAAA",
		"別の鍵の署名":      other.Logout(claims{"sub": "u1"}),
		"利用者がない":      p.Logout(claims{"sid": "s1"}),
		"nonceがある":    p.Logout(claims{"sub": "u1", "nonce": "x"}),
		"通知の種類がない":    p.Logout(claims{"sub": "u1", "events": claims{}}),
		"別のアプリあて":     p.Logout(claims{"sub": "u1", "aud": "other"}),
		"IDトークンの使い回し": p.Sign(claims{"alg": "RS256", "typ": "JWT"}, claims{"iss": p.URL, "aud": oidctest.ClientID, "sub": "u1", "exp": time.Now().Unix() + 60}),
	} {
		if _, _, err := o.VerifyLogout(t.Context(), token); !errors.Is(err, auth.ErrIdentity) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// 設定の誤りと接続の失敗は、利用者のやり直しでは直らないので ErrIdentity にしない。エラー文に秘密鍵を出さない。
func TestOIDCMisconfigured(t *testing.T) {
	p := oidctest.New(t)
	const wrong = "wrong-secret-value"
	o := auth.NewOIDC(p.URL, oidctest.ClientID, wrong, callback)
	to, f, err := o.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = o.Finish(t.Context(), p.Approve(to, claims{"sub": "u1"}), f); err == nil || errors.Is(err, auth.ErrIdentity) || !strings.Contains(err.Error(), "invalid_client") || strings.Contains(err.Error(), wrong) {
		t.Errorf("違う秘密鍵: %v", err)
	}
	if _, _, err := auth.NewOIDC("http://127.0.0.1:1", oidctest.ClientID, wrong, callback).Begin(t.Context()); err == nil || errors.Is(err, auth.ErrIdentity) || strings.Contains(err.Error(), wrong) {
		t.Errorf("つながらない: %v", err)
	}
	real := p.URL
	p.URL = "https://other.example.com"
	if _, _, err := auth.NewOIDC(real, oidctest.ClientID, wrong, callback).Begin(t.Context()); err == nil || !strings.Contains(err.Error(), "issuer") {
		t.Errorf("別のissuerを名乗る: %v", err)
	}
}
