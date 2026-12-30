package auth

import (
	"strings"
	"testing"
	"time"
)

func TestPassword(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$2a$12$") {
		t.Errorf("計算量が変わっている: %.7s", h)
	}
	if !VerifyPassword(h, "correct horse battery") || VerifyPassword(h, "wrong") || VerifyPassword("", "x") {
		t.Error("password verification is wrong")
	}
	if _, err := HashPassword("short"); err == nil {
		t.Error("short password accepted")
	}
	if _, err := HashPassword(strings.Repeat("あ", 25)); err == nil {
		t.Error("password over 72 bytes accepted; bcrypt would silently cut it")
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(time.Minute)
	now := time.Now()
	l.Now = func() time.Time { return now }
	for range 5 {
		l.Fail("a")
	}
	if _, b := l.Blocked("a", 5); !b {
		t.Error("should block after 5 failures")
	}
	if _, b := l.Blocked("b", 5); b {
		t.Error("other keys must not be affected")
	}
	now = now.Add(time.Minute)
	if _, b := l.Blocked("a", 5); b {
		t.Error("should unblock after the window")
	}
}

func TestSSO(t *testing.T) {
	const aud = "https://irta.example.com"
	now := time.Unix(1_800_000_000, 0)
	s := NewSSO(strings.Repeat("k", 32), aud)
	s.Now = func() time.Time { return now }
	base := Assertion{Issuer: ssoIssuer, Audience: aud, Nonce: "n1", Subject: "u1", Name: "山田 太郎", Email: "taro@example.com",
		IssuedAt: now.Unix(), Expires: now.Add(time.Minute).Unix()}

	tok := s.Sign(base)
	if a, err := s.Verify(tok, "n1"); err != nil || a.Subject != "u1" {
		t.Fatalf("valid token rejected: %v", err)
	}
	if _, err := s.Verify(tok, "n1"); err == nil {
		t.Error("token accepted twice")
	}

	bad := map[string]func(*Assertion){
		"other audience": func(a *Assertion) { a.Audience = "https://other.example.com" },
		"other issuer":   func(a *Assertion) { a.Issuer = "x" },
		"expired":        func(a *Assertion) { a.IssuedAt -= 90; a.Expires = now.Unix() },
		"long lived":     func(a *Assertion) { a.Expires = now.Add(time.Hour).Unix() },
		"from future":    func(a *Assertion) { a.IssuedAt = now.Add(time.Minute).Unix(); a.Expires = a.IssuedAt + 60 },
		"other nonce":    func(a *Assertion) { a.Nonce = "n3" },
		"no subject":     func(a *Assertion) { a.Subject = "" },
	}
	for name, mutate := range bad {
		a := base
		a.Nonce = "n2"
		mutate(&a)
		if _, err := s.Verify(s.Sign(a), "n2"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	base.Nonce = "n4"
	forged := NewSSO(strings.Repeat("x", 32), aud).Sign(base)
	for _, tok := range []string{forged, "", ".", "a.b", strings.Repeat("a", 5000) + ".b"} {
		if _, err := s.Verify(tok, "n4"); err == nil {
			t.Errorf("forged token accepted: %.20q", tok)
		}
	}
	empty := base
	empty.Nonce = ""
	if _, err := s.Verify(s.Sign(empty), ""); err == nil {
		t.Error("empty nonce accepted")
	}
}

// 共有メール側の実装（TypeScript）が同じ形式を作ることを、両方で同じ値を使って確かめる。
// 対になるテスト: integrations/shared-webmail-app/irta-sso.test.mjs
func TestSSOVector(t *testing.T) {
	s := NewSSO("test-secret-test-secret-test-secret", "https://irta.example.com")
	s.Now = func() time.Time { return time.Unix(1_800_000_010, 0) }
	a, err := s.Verify(ssoVector, "NONCE234")
	if err != nil {
		t.Fatal(err)
	}
	if a.Subject != "user_1" || a.Name != "山田 太郎" || a.Email != "taro@example.com" {
		t.Errorf("unexpected assertion: %+v", a)
	}
}
