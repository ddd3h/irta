package auth

import (
	"sync"
	"time"
)

// Limiter は失敗回数を数え、上限を超えた相手をしばらく待たせる。
type Limiter struct {
	mu     sync.Mutex
	window time.Duration
	hits   map[string]*hit
	Now    func() time.Time
}

type hit struct {
	n     int
	since time.Time
}

const maxLimiterKeys = 5000

func NewLimiter(window time.Duration) *Limiter {
	return &Limiter{window: window, hits: map[string]*hit{}, Now: time.Now}
}

// Blocked は key の失敗が max 回に達しているかと、解除までの時間を返す。
func (l *Limiter) Blocked(key string, max int) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	h := l.hits[key]
	if h == nil {
		return 0, false
	}
	left := h.since.Add(l.window).Sub(l.Now())
	if left <= 0 {
		delete(l.hits, key)
		return 0, false
	}
	return left, h.n >= max
}

func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	h := l.hits[key]
	if h == nil || now.Sub(h.since) >= l.window {
		if len(l.hits) >= maxLimiterKeys {
			l.sweep(now)
		}
		h = &hit{since: now}
		l.hits[key] = h
	}
	h.n++
}

func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

// sweep は期限切れを消す。それでも一杯なら全部消し、メモリを際限なく使わせない。
func (l *Limiter) sweep(now time.Time) {
	for k, h := range l.hits {
		if now.Sub(h.since) >= l.window {
			delete(l.hits, k)
		}
	}
	if len(l.hits) >= maxLimiterKeys {
		clear(l.hits)
	}
}
