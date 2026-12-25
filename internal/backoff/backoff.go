// Package backoff is the one place that decides how long to leave a failing
// service alone.
package backoff

import (
	"sync"
	"time"
)

// Policy is an exponential delay: Base, doubling per failure, capped at Max.
type Policy struct {
	Base time.Duration
	Max  time.Duration
}

// Delay is how long to wait after the given number of consecutive failures.
func (p Policy) Delay(fails int) time.Duration {
	if fails <= 0 {
		return 0
	}
	d := p.Base
	for i := 1; i < fails && d < p.Max; i++ {
		d *= 2
	}
	return min(d, p.Max)
}

// Gate tracks one service's consecutive failures and holds callers off while
// it recovers. The zero value is open. Safe for concurrent use.
type Gate struct {
	mu    sync.Mutex
	fails int
	until time.Time
	now   func() time.Time // injected by tests
}

func (g *Gate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// Until returns when the pause ends, or the zero time if the gate is open.
func (g *Gate) Until() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.clock().Before(g.until) {
		return g.until
	}
	return time.Time{}
}

// Fails is the number of consecutive failures.
func (g *Gate) Fails() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.fails
}

// Fail records a failure and pauses for the policy's delay, or for atLeast if
// the service asked for longer. It returns the pause.
//
// A failure that lands during a pause is ignored: it belongs to a request that
// was already in flight, and one outage must not count once per connection.
func (g *Gate) Fail(p Policy, atLeast time.Duration) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.clock()
	if now.Before(g.until) {
		return g.until.Sub(now)
	}
	g.fails++
	d := max(p.Delay(g.fails), atLeast)
	g.until = now.Add(d)
	return d
}

// Succeed opens the gate and forgets past failures.
func (g *Gate) Succeed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fails = 0
	g.until = time.Time{}
}
