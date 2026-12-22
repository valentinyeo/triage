package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net/http"
	"os/exec"
	"sync"
	"time"

	"github.com/valentin-yeo/triage/internal/whatsapp"
)

var firstLockWait = whatsapp.NoLockWait

const pauseCooldown = 5 * time.Minute

type unitRunner interface {
	unitStop(unit string) error
	unitStart(unit string) error
}

type execUnitRunner struct{}

func (execUnitRunner) systemctl(verb, unit string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", verb, unit)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("systemctl --user %s %s: %w (%s)", verb, unit, err, bytes.TrimSpace(stderr.Bytes()))
	}
	return nil
}

func (e execUnitRunner) unitStop(unit string) error  { return e.systemctl("stop", unit) }
func (e execUnitRunner) unitStart(unit string) error { return e.systemctl("start", unit) }

func storeUnitName(template, account string) (string, error) {
	store := "wacli"
	if account != "" && account != "personal" {
		store = "wacli-" + account
	}
	return fmt.Sprintf(template, store), nil
}

type pauseReq struct {
	kind, chat string
	timeout    time.Duration
	op         func(cli wacli) error
	done       chan error
}

type pauser struct {
	template string
	units    unitRunner
	newCLI   func(account string, timeout time.Duration) (wacli, error)
	emit     func(account, chat, kind string)

	batchWait   time.Duration
	cooldown    time.Duration
	respondWait time.Duration

	now func() time.Time

	mu    sync.Mutex
	last  map[string]time.Time
	loops map[string]chan pauseReq
	held  map[string]*sync.Mutex
}

func newPauser(template string, units unitRunner, emit func(account, chat, kind string)) *pauser {
	return &pauser{
		template:    template,
		units:       units,
		emit:        emit,
		batchWait:   3 * time.Second,
		cooldown:    pauseCooldown,
		respondWait: 10 * time.Second,
		now:         time.Now,
		last:        map[string]time.Time{},
		loops:       map[string]chan pauseReq{},
	}
}

func (p *pauser) estimate(account string) time.Duration {
	wait := p.batchWait
	p.mu.Lock()
	if last, ok := p.last[account]; ok {
		if since := p.now().Sub(last); since < p.cooldown {
			wait += p.cooldown - since
		}
	}
	p.mu.Unlock()
	return wait
}

func (p *pauser) run(account string, timeout time.Duration, kind, chat string, op func(cli wacli) error) (int, bool) {
	if p.estimate(account) > p.respondWait {
		p.enqueue(account, timeout, kind, chat, op)
		return http.StatusAccepted, true
	}
	if err := p.runAndWait(account, timeout, kind, chat, op); err != nil {
		log.Printf("store op %s %s: %v", kind, account, err)
		return http.StatusBadGateway, false
	}
	return http.StatusOK, false
}

func (p *pauser) runAndWait(account string, timeout time.Duration, kind, chat string, op func(cli wacli) error) error {
	req := p.enqueue(account, timeout, kind, chat, op)
	return <-req.done
}

func (p *pauser) enqueue(account string, timeout time.Duration, kind, chat string, op func(cli wacli) error) *pauseReq {
	p.mu.Lock()
	if p.loops == nil {
		p.loops = map[string]chan pauseReq{}
	}
	ch, ok := p.loops[account]
	if !ok {
		ch = make(chan pauseReq, 256)
		p.loops[account] = ch
		go p.loop(account, ch)
	}
	p.mu.Unlock()
	req := &pauseReq{kind: kind, chat: chat, timeout: timeout, op: op, done: make(chan error, 1)}
	ch <- *req
	return req
}

func (p *pauser) loop(account string, ch chan pauseReq) {
	unit, err := storeUnitName(p.template, account)
	if err != nil {
		log.Printf("pause %s: %v", account, err)
		return
	}
	for req := range ch {
		batch := []pauseReq{req}
		timer := time.NewTimer(p.batchWait)
	collect:
		for {
			select {
			case r := <-ch:
				batch = append(batch, r)
			case <-timer.C:
				break collect
			}
		}
		timer.Stop()
		if sleep := p.cooldown - time.Since(p.lastPause(account)); sleep > 0 {
			time.Sleep(sleep)
		}
		p.runBatch(account, unit, batch)
	}
}

func (p *pauser) lastPause(account string) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.last[account]
}

func (p *pauser) setLastPause(account string, at time.Time) {
	p.mu.Lock()
	p.last[account] = at
	p.mu.Unlock()
}

func (p *pauser) unitLock(account string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.held == nil {
		p.held = map[string]*sync.Mutex{}
	}
	lock, ok := p.held[account]
	if !ok {
		lock = &sync.Mutex{}
		p.held[account] = lock
	}
	return lock
}

func (p *pauser) pauseUnit(account, unit string, ops int) (resume func()) {
	lock := p.unitLock(account)
	lock.Lock()
	log.Printf("pausing %s for %d op(s)", unit, ops)
	if err := p.units.unitStop(unit); err != nil {
		log.Printf("stop %s: %v", unit, err)
	}
	return func() {
		if err := p.units.unitStart(unit); err != nil {
			log.Printf("start %s: %v", unit, err)
		}
		lock.Unlock()
	}
}

func (p *pauser) runBatch(account, unit string, batch []pauseReq) {
	defer p.pauseUnit(account, unit, len(batch))()
	p.setLastPause(account, p.now())
	for _, r := range batch {
		r.done <- p.runOp(account, r)
	}
}

func (p *pauser) runImmediate(account string, timeout time.Duration, kind, chat string, op func(cli wacli) error) error {
	unit, err := storeUnitName(p.template, account)
	if err != nil {
		return err
	}
	defer p.pauseUnit(account, unit, 1)()
	return p.runOp(account, pauseReq{kind: kind, chat: chat, timeout: timeout, op: op})
}

func (p *pauser) runOp(account string, r pauseReq) error {
	err := func() (err error) {
		defer func() {
			if rec := recover(); rec != nil {
				err = fmt.Errorf("panic: %v", rec)
			}
		}()
		cli, cerr := p.newCLI(account, r.timeout)
		if cerr != nil {
			return cerr
		}
		return r.op(cli)
	}()
	if err != nil {
		log.Printf("paused op %s %s: %v", r.kind, account, err)
		return err
	}
	if r.kind != "" {
		p.emit(account, r.chat, r.kind)
	}
	return nil
}
