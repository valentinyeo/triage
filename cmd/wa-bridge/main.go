package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8792", "listen address")
	storeRoot := flag.String("store-root", os.ExpandEnv("$HOME/.local/state"), "parent dir of the wacli stores (wacli, wacli-<name>)")
	accounts := flag.String("accounts", "", "comma-separated account names; empty = discover under the store root")
	wacliBin := flag.String("wacli", "wacli", "wacli binary path")
	keysFile := flag.String("keys-file", os.ExpandEnv("$HOME/.config/wa-bridge/keys.json"), "per-device key file (JSON array)")
	stateDir := flag.String("state-dir", os.ExpandEnv("$HOME/.local/state/wa-bridge"), "state dir: send idempotency log, upload temp files")
	timeout := flag.Duration("timeout", 30*time.Second, "wacli timeout for reads and sends")
	mediaTimeout := flag.Duration("media-timeout", 10*time.Minute, "wacli timeout for media downloads")
	pollEvery := flag.Duration("poll-interval", 2*time.Second, "poll each store for changes this often (SSE source)")
	hbEvery := flag.Duration("heartbeat", 20*time.Second, "SSE comment heartbeat interval")
	syncUnit := flag.String("sync-unit-template", "wacli-sync@%s.service", "systemd user unit template for the per-store sync service; empty disables store-lock pausing")
	noQueuedReads := flag.Bool("wazi-132", true, "answer 503 instead of 202 when a mark-read would queue behind a sync pause")
	newKey := flag.String("new-key", "", "print a new random key for NAME plus the keys-file line and exit")
	scope := flag.String("scope", "read", "scope for -new-key: read or send")
	flag.Parse()

	if *newKey != "" {
		if err := printNewKey(*newKey, *scope); err != nil {
			log.Fatal(err)
		}
		return
	}
	b, err := newBridge(config{
		storeRoot:        *storeRoot,
		accountsCSV:      *accounts,
		wacliBin:         *wacliBin,
		keysFile:         *keysFile,
		stateDir:         *stateDir,
		timeout:          *timeout,
		mediaTimeout:     *mediaTimeout,
		pollEvery:        *pollEvery,
		syncUnitTemplate: *syncUnit,
		noQueuedReads:    *noQueuedReads,
		hbEvery:          *hbEvery,
	})
	if err != nil {
		log.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go b.pollLoop(ctx)
	log.Printf("wa-bridge on %s, store root %s, accounts %s", *addr, *storeRoot, strings.Join(b.accounts(), ", "))
	srv := newServer(*addr, b.routes())
	log.Fatal(srv.ListenAndServe())
}

func printNewKey(name, scope string) error {
	if name == "" {
		return fmt.Errorf("-new-key needs a device name")
	}
	if scope != scopeRead && scope != scopeSend {
		return fmt.Errorf("-scope must be %q or %q", scopeRead, scopeSend)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	key := hex.EncodeToString(raw)
	line, err := json.Marshal(keyEntry{Name: name, SHA256: sha256Hex(key), Scope: scope})
	if err != nil {
		return err
	}
	fmt.Printf("key for %s (shown once, store it now):\n%s\n\nkeys file line:\n%s\n", name, key, line)
	return nil
}
