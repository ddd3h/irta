package auth

import (
	"net/netip"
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

// Limit は、key ごとに window の間に許す失敗の回数。
type Limit struct {
	Key string
	Max int
}

// Take は、照合の前に全部の key で1回分を数える。どれかが上限に達していれば、数えずに解除までの時間を返す。
// 照合の後で数えると、同時に送られた多数の試行が上限をすり抜けてしまう。
func (l *Limiter) Take(limits ...Limit) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	for _, m := range limits {
		if h := l.hits[m.Key]; h != nil && h.n >= m.Max {
			wait = max(wait, h.since.Add(l.window).Sub(now))
		}
	}
	if wait > 0 {
		return wait, false
	}
	for _, m := range limits {
		h := l.hits[m.Key]
		if h == nil || now.Sub(h.since) >= l.window {
			if h == nil && len(l.hits) >= maxLimiterKeys {
				l.makeRoom(now)
			}
			h = &hit{since: now}
			l.hits[m.Key] = h
		}
		h.n++
	}
	return 0, true
}

// Refund は、失敗ではなかった1回分を戻す。
func (l *Limiter) Refund(limits ...Limit) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, m := range limits {
		if h := l.hits[m.Key]; h != nil {
			if h.n--; h.n <= 0 {
				delete(l.hits, m.Key)
			}
		}
	}
}

func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}

// makeRoom は期限切れを消す。それでも一杯なら、失敗の少ない古いものから1つ消す。
// 大量の名前で試されても、止めている最中の相手の記録は残る。
func (l *Limiter) makeRoom(now time.Time) {
	var victim string
	var v *hit
	for k, h := range l.hits {
		if now.Sub(h.since) >= l.window {
			delete(l.hits, k)
		} else if v == nil || h.n < v.n || (h.n == v.n && h.since.Before(v.since)) {
			victim, v = k, h
		}
	}
	if len(l.hits) >= maxLimiterKeys {
		delete(l.hits, victim)
	}
}

// ClientKey は接続元を数える単位にする。IPv6では1つの回線に /64 が割り当てられるため、その範囲を1つとみなす。
func ClientKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	if a = a.Unmap(); a.Is4() {
		return a.String()
	}
	p, err := a.WithZone("").Prefix(64)
	if err != nil {
		return ip
	}
	return p.String()
}
