package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"icu-rcon-daemon/utils"
)

// Each endpoint has one exclusive lease. Waiters count towards the request
// budget and hold a reference so cleanup cannot split a queue in two.
type sessionPool struct {
	mu          sync.Mutex
	entries     map[string]*session
	localRelays map[int]int
	httpRelays  map[int]int
	closed      bool
}

type session struct {
	gate   chan struct{}
	refs   int
	expiry *time.Timer

	// Protected by gate while leased.
	key      [32]byte
	conn     *utils.RemoteConsole
	failures int
	retry    time.Time
}

func newSessionPool() *sessionPool {
	return &sessionPool{entries: make(map[string]*session)}
}

func (p *sessionPool) acquire(ctx context.Context, addr, password string) (*session, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, utils.ErrConnectionClosed
	}
	s := p.entries[addr]
	if s == nil {
		if len(p.entries) >= 256 {
			p.mu.Unlock()
			return nil, errors.New("RCON session limit reached")
		}
		s = &session{gate: make(chan struct{}, 1)}
		p.entries[addr] = s
	}
	if s.expiry != nil {
		s.expiry.Stop()
		s.expiry = nil
	}
	s.refs++
	p.mu.Unlock()
	select {
	case s.gate <- struct{}{}:
	case <-ctx.Done():
		p.unref(addr, s)
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		p.release(addr, s)
		return nil, err
	}
	key := sha256.Sum256([]byte(password))
	if s.key != key {
		s.drop()
		s.key = key
		s.failures = 0
		s.retry = time.Time{}
	}
	if time.Now().Before(s.retry) {
		p.release(addr, s)
		return nil, errors.New("RCON reconnect temporarily delayed")
	}
	if s.conn == nil {
		deadline, _ := ctx.Deadline()
		conn, err := utils.DialContext(ctx, addr, password, utils.Config{Deadline: deadline, RequireResponse: true})
		if err != nil {
			s.fail(err)
			p.release(addr, s)
			return nil, err
		}
		s.conn = conn
	}
	return s, nil
}

func (s *session) drop() {
	if s.conn != nil {
		_ = s.conn.Close()
		s.conn = nil
	}
}

func (s *session) fail(err error) {
	s.drop()
	s.failures++
	if errors.Is(err, utils.ErrAuthFailed) {
		s.failures = max(2, s.failures)
	}
	if s.failures >= 2 {
		s.retry = time.Now().Add(time.Duration(min(60, 5<<min(4, s.failures-2))) * time.Second)
	}
}

// Cancellation may race with completion. Only the captured socket may be
// interrupted, and it must never be handed to the next caller in that case.
func (s *session) exec(ctx context.Context, cmd string, timeout time.Duration) (string, error) {
	if s.conn == nil {
		return "", utils.ErrConnectionClosed
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	conn := s.conn
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	text, err := conn.Exec(cmd, timeout)
	if !stop() || ctx.Err() != nil {
		s.drop()
		return "", ctx.Err()
	}
	if err != nil || conn.Broken() {
		s.fail(err)
	} else {
		s.failures = 0
	}
	return text, err
}

func (p *sessionPool) release(addr string, s *session) {
	<-s.gate
	p.unref(addr, s)
}

func (p *sessionPool) unref(addr string, s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.refs--
	if s.refs != 0 {
		return
	}
	if p.closed {
		s.drop()
		delete(p.entries, addr)
		return
	}
	// Healthy sessions live until shutdown or a credential change. Only
	// disconnected entries need a timer to forget their backoff state.
	if s.conn != nil {
		return
	}
	if s.failures == 0 {
		delete(p.entries, addr)
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(5*time.Minute, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if s.expiry == timer && p.entries[addr] == s {
			s.drop()
			delete(p.entries, addr)
		}
	})
	s.expiry = timer
}

func (p *sessionPool) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	for addr, s := range p.entries {
		if s.refs == 0 {
			if s.expiry != nil {
				s.expiry.Stop()
			}
			s.drop()
			delete(p.entries, addr)
		}
	}
}
