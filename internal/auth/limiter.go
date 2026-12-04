package auth

import (
	"sync"
	"time"

	"tnchi.com/local-chat/internal/clientip"
)

const (
	// defaultMaxKeys bounds the limiter's memory.
	defaultMaxKeys = 10_000
	// defaultMaxKeysPerGroup bounds how many individual addresses one IPv6 /64
	// gets its own bucket for. Further addresses in that /64 share one
	// overflow bucket, so minting addresses inside a /64 buys at most this
	// many extra buckets, while other devices that already have a bucket in
	// the same /64 keep their own.
	defaultMaxKeysPerGroup = 64
	overflowPrefix         = "\x00overflow:"
)

// Limiter is a per-client token bucket (standard library only), keyed by
// individual address with a per-/64 cap on distinct keys (see clientip).
type Limiter struct {
	mu              sync.Mutex
	burst           float64
	every           time.Duration // one token refilled per `every`
	buckets         map[string]*bucket
	keysPerGroup    map[string]int
	maxKeys         int
	maxKeysPerGroup int
	lastSweep       time.Time
}

type bucket struct {
	tokens  float64
	last    time.Time
	group   string
	counted bool // counts toward keysPerGroup (false for overflow buckets)
}

// NewLimiter allows burst events immediately, then one per `every`, per client.
func NewLimiter(burst int, every time.Duration) *Limiter {
	return &Limiter{
		burst:           float64(burst),
		every:           every,
		buckets:         make(map[string]*bucket),
		keysPerGroup:    make(map[string]int),
		maxKeys:         defaultMaxKeys,
		maxKeysPerGroup: defaultMaxKeysPerGroup,
	}
}

// Allow reports whether client c may proceed at time now, consuming a token if so.
func (l *Limiter) Allow(c clientip.Client, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.bucketLocked(c, now)
	b.tokens = min(l.burst, b.tokens+now.Sub(b.last).Seconds()/l.every.Seconds())
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// bucketLocked finds or creates c's bucket. When the group or the whole table
// is full (after an at-most-once-per-interval sweep), c shares an overflow
// bucket instead of being refused outright, so limits degrade gracefully.
func (l *Limiter) bucketLocked(c clientip.Client, now time.Time) *bucket {
	if b, ok := l.buckets[c.Key]; ok {
		return b
	}
	full := func() bool {
		return len(l.buckets) >= l.maxKeys || l.keysPerGroup[c.Group] >= l.maxKeysPerGroup
	}
	if full() && now.Sub(l.lastSweep) >= l.every {
		l.sweepLocked(now)
	}
	switch {
	case len(l.buckets) >= l.maxKeys:
		return l.overflowLocked(overflowPrefix+"*", now)
	case l.keysPerGroup[c.Group] >= l.maxKeysPerGroup:
		return l.overflowLocked(overflowPrefix+c.Group, now)
	}
	b := &bucket{tokens: l.burst, last: now, group: c.Group, counted: true}
	l.buckets[c.Key] = b
	l.keysPerGroup[c.Group]++
	return b
}

func (l *Limiter) overflowLocked(key string, now time.Time) *bucket {
	b, ok := l.buckets[key]
	if !ok {
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	return b
}

// sweepLocked drops buckets that have fully refilled (equivalent to new).
func (l *Limiter) sweepLocked(now time.Time) {
	l.lastSweep = now
	for k, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()/l.every.Seconds() < l.burst {
			continue
		}
		delete(l.buckets, k)
		if b.counted {
			if l.keysPerGroup[b.group]--; l.keysPerGroup[b.group] <= 0 {
				delete(l.keysPerGroup, b.group)
			}
		}
	}
}
