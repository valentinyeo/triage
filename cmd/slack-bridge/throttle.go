package main

import (
	"sync"
	"time"
)

const (
	defaultRate  = 1.0
	defaultBurst = 5.0
)

type limiter struct {
	rate  float64
	burst float64

	mu sync.Mutex
	m  map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func newLimiter(rate float64) *limiter {
	return &limiter{rate: rate, burst: defaultBurst, m: map[string]*tokenBucket{}}
}

func (l *limiter) wait(method string) {
	if l == nil || l.rate <= 0 {
		return
	}
	for {
		l.mu.Lock()
		b := l.m[method]
		if b == nil {
			b = &tokenBucket{tokens: l.burst, last: time.Now()}
			l.m[method] = b
		}
		now := time.Now()
		if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
			b.tokens = min(l.burst, b.tokens+elapsed*l.rate)
			b.last = now
		}
		if b.tokens >= 1 {
			b.tokens--
			l.mu.Unlock()
			return
		}
		wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
		l.mu.Unlock()
		time.Sleep(wait)
	}
}
