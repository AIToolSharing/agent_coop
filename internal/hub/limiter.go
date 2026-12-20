package hub

import (
	"sync"
	"time"
)

// limiter is a token bucket per key. Each key starts full with burst tokens and gets perSecond
// tokens back per second, up to burst. take spends one token or gives false.
type limiter struct {
	burst, perSecond float64
	now              func() time.Time

	mu      sync.Mutex
	buckets map[string]bucket
}

type bucket struct {
	tokens float64
	at     time.Time
}

func newLimiter(l Limit, now func() time.Time) *limiter {
	return &limiter{burst: float64(l.Burst), perSecond: l.PerSecond, now: now, buckets: map[string]bucket{}}
}

// maxBuckets is how many buckets stay before take removes the full ones. A full bucket is the
// same as none, and the addresses of the internet must not fill the memory.
const maxBuckets = 4096

// tokens gives what the bucket of key holds at t. The caller holds the mutex.
func (l *limiter) tokens(key string, t time.Time) float64 {
	b, ok := l.buckets[key]
	if !ok {
		return l.burst
	}
	return min(l.burst, b.tokens+t.Sub(b.at).Seconds()*l.perSecond)
}

// left reports whether take would give true. It spends nothing.
func (l *limiter) left(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tokens(key, l.now()) >= 1
}

func (l *limiter) take(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.now()
	if len(l.buckets) >= maxBuckets {
		for k := range l.buckets {
			if l.tokens(k, t) >= l.burst {
				delete(l.buckets, k)
			}
		}
	}
	tokens := l.tokens(key, t)
	allowed := tokens >= 1
	if allowed {
		tokens--
	}
	l.buckets[key] = bucket{tokens: tokens, at: t}
	return allowed
}
