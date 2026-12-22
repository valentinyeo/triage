package main

import (
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	defaultCacheTTL = 15 * time.Second
	defaultCacheMax = 500
	threadCacheTTL  = 30 * time.Minute
	threadCacheMax  = 2000
	mediaCacheTTL   = 30 * time.Minute
	mediaCacheMax   = 2000
)

const (
	historyMethod = "conversations.history"
	repliesMethod = "conversations.replies"
)

type cacheEntry struct {
	body []byte
	at   time.Time
}

type respCache struct {
	mu             sync.Mutex
	ttl            time.Duration
	max            int
	m              map[string]*cacheEntry
	insertionOrder []string
}

func newRespCache(ttl time.Duration, max int) *respCache {
	return &respCache{ttl: ttl, max: max, m: map[string]*cacheEntry{}}
}

func cacheKey(method string, form url.Values) string {
	f := make(url.Values, len(form))
	for k, vs := range form {
		if k == "token" {
			continue
		}
		f[k] = append([]string(nil), vs...)
	}
	return method + "\x00" + f.Encode()
}

func (c *respCache) fresh(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[key]
	if e == nil {
		return nil, false
	}
	if time.Since(e.at) > c.ttl {
		return nil, false
	}
	return e.body, true
}

func (c *respCache) stale(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.m[key]
	if e == nil {
		return nil, false
	}
	return e.body, true
}

func (c *respCache) put(key string, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e := c.m[key]; e != nil {
		e.body, e.at = body, time.Now()
		return
	}
	c.m[key] = &cacheEntry{body: body, at: time.Now()}
	c.insertionOrder = append(c.insertionOrder, key)
	for len(c.insertionOrder) > c.max {
		oldest := c.insertionOrder[0]
		c.insertionOrder = c.insertionOrder[1:]
		delete(c.m, oldest)
	}
}

func (c *respCache) deleteLocked(key string) {
	delete(c.m, key)
	for i, k := range c.insertionOrder {
		if k == key {
			c.insertionOrder = append(c.insertionOrder[:i], c.insertionOrder[i+1:]...)
			break
		}
	}
}

func (c *respCache) invalidateChannel(ch string) {
	if ch == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := 0; i < len(c.insertionOrder); {
		k := c.insertionOrder[i]
		method, params, _ := strings.Cut(k, "\x00")
		if method == historyMethod || method == repliesMethod {
			if v, err := url.ParseQuery(params); err == nil && v.Get("channel") == ch {
				c.deleteLocked(k)
				continue
			}
		}
		i++
	}
}

func (c *respCache) invalidateMethod(method string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := 0; i < len(c.insertionOrder); {
		key := c.insertionOrder[i]
		if strings.HasPrefix(key, method+"\x00") {
			c.deleteLocked(key)
			continue
		}
		i++
	}
}
