package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
)

const (
	scopeRead = "read"
	scopeSend = "send"
)

type keyEntry struct {
	Name   string `json:"name"`
	SHA256 string `json:"sha256"`
	Scope  string `json:"scope"`
}

func loadKeys(path string) ([]keyEntry, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("keys file %s missing", path)
		}
		return nil, err
	}
	var keys []keyEntry
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return keys, nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func authorize(keys []keyEntry, r *http.Request) (keyEntry, bool, int) {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if tok == "" {
		return keyEntry{}, false, http.StatusUnauthorized
	}
	got := []byte(sha256Hex(tok))
	for _, k := range keys {
		if k.Scope != scopeRead && k.Scope != scopeSend {
			continue
		}
		if subtle.ConstantTimeCompare(got, []byte(k.SHA256)) == 1 {
			if k.Scope == scopeRead && r.Method != http.MethodGet && r.Method != http.MethodHead {
				return k, false, http.StatusForbidden
			}
			return k, true, 0
		}
	}
	return keyEntry{}, false, http.StatusUnauthorized
}
