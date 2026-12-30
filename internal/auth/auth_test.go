package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if Cost != 12 {
		panic("本番のパスワードの計算量が変わっている")
	}
	Cost = 4 // 以降のテストでは計算を軽くする
	os.Exit(m.Run())
}

func TestPassword(t *testing.T) {
	h, err := HashPassword(t.Context(), "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	verify := func(h, pw string) bool { ok, err := VerifyPassword(t.Context(), h, pw); return ok && err == nil }
	if !verify(h, "correct horse battery") || verify(h, "wrong") || verify("", "x") {
		t.Error("password verification is wrong")
	}
	if _, err := HashPassword(t.Context(), "short"); err == nil {
		t.Error("short password accepted")
	}
	if _, err := HashPassword(t.Context(), strings.Repeat("あ", 25)); err == nil {
		t.Error("password over 72 bytes accepted; bcrypt would silently cut it")
	}
}

func TestLimiter(t *testing.T) {
	l := NewLimiter(time.Minute)
	now := time.Now()
	l.Now = func() time.Time { return now }
	take := func(k string) bool { _, ok := l.Take(Limit{k, 5}); return ok }

	// 同時に来ても、上限の回数しか照合に進ませない。
	var passed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Go(func() {
			if take("a") {
				passed.Add(1)
			}
		})
	}
	wg.Wait()
	if passed.Load() != 5 {
		t.Errorf("%d回通した", passed.Load())
	}
	if !take("b") {
		t.Error("ほかの相手まで止めた")
	}
	now = now.Add(time.Minute)
	if !take("a") {
		t.Error("時間が過ぎても止めている")
	}
	for range 20 { // 成功した分は数えない
		if !take("c") {
			t.Fatal("成功を失敗として数えた")
		}
		l.Refund(Limit{"c", 5})
	}

	// 大量の名前で記録をあふれさせても、止めている相手は止まったまま。
	for take("locked") {
	}
	for i := range maxLimiterKeys + 100 {
		take(fmt.Sprint("filler", i))
	}
	if take("locked") {
		t.Error("記録があふれて、制限が外れた")
	}
	if len(l.hits) > maxLimiterKeys {
		t.Errorf("記録が%d件に膨らんだ", len(l.hits))
	}
}

func TestClientKey(t *testing.T) {
	for in, want := range map[string]string{"203.0.113.5": "203.0.113.5", "::ffff:203.0.113.5": "203.0.113.5",
		"2001:db8:1:2:aaaa::1": "2001:db8:1:2::/64", "2001:db8:1:2:bbbb::9": "2001:db8:1:2::/64", "unknown": "unknown"} {
		if got := ClientKey(in); got != want {
			t.Errorf("ClientKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestPasswordQueueHonoursCancel(t *testing.T) {
	for range cap(hashing) {
		hashing <- struct{}{}
	}
	defer func() {
		for range cap(hashing) {
			<-hashing
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := VerifyPassword(ctx, "", "x"); !errors.Is(err, context.Canceled) {
		t.Errorf("切断した相手の計算を待った: %v", err)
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
