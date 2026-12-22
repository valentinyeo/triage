package main

import (
	"context"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"
	"sync"
	"time"
)

type timingKey struct{}

type methodTiming struct {
	calls, attempts, fresh, stale, miss, bypass, thread int
	wait, network                                       time.Duration
}

type requestTiming struct {
	mu      sync.Mutex
	methods map[string]methodTiming
}

var slackTimingMethods = []string{
	"auth.test", "users.list", "users.info", "users.counts", "client.counts", "conversations.list", "conversations.history", "conversations.replies", "conversations.mark", "chat.postMessage", "reactions.add", "reactions.remove", "emoji.list", "team.info", "files.getUploadURLExternal", "files.completeUploadExternal", "files.info", "other",
}

func knownSlackMethod(method string) string {
	for _, known := range slackTimingMethods {
		if method == known {
			return known
		}
	}
	return "other"
}

func (s *requestTiming) add(method, cache string, attempted bool, wait, network time.Duration) {
	if s == nil {
		return
	}
	method = knownSlackMethod(method)
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.methods[method]
	v.calls++
	if attempted {
		v.attempts++
	}
	switch cache {
	case "fresh":
		v.fresh++
	case "stale":
		v.stale++
	case "miss":
		v.miss++
	case "bypass":
		v.bypass++
	case "thread":
		v.thread++
	}
	v.wait += wait
	v.network += network
	s.methods[method] = v
}

func timingFrom(ctx context.Context) *requestTiming {
	s, _ := ctx.Value(timingKey{}).(*requestTiming)
	return s
}

func (s *requestTiming) log(route string, elapsed time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.methods) == 0 || (elapsed < time.Second && rand.Uint64N(10) != 0) {
		return
	}
	var parts []string
	for _, method := range slackTimingMethods {
		v, ok := s.methods[method]
		if !ok {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s:%d/%d/%d/%d/%d/%d/%d/%d/%d", method, v.calls, v.attempts, v.fresh, v.stale, v.miss, v.bypass, v.thread, v.wait.Milliseconds(), v.network.Milliseconds()))
	}
	log.Printf("slack_timing route=%s total_ms=%d methods=%s", route, elapsed.Milliseconds(), strings.Join(parts, ","))
}
