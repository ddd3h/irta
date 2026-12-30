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
