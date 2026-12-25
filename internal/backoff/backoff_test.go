package backoff

import (
	"testing"
	"time"
)

func TestDelayDoublesToTheCap(t *testing.T) {
	p := Policy{Base: time.Minute, Max: 5 * time.Minute}
	for fails, want := range map[int]time.Duration{
		0: 0, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 4: 5 * time.Minute, 1000: 5 * time.Minute,
	} {
		if got := p.Delay(fails); got != want {
			t.Errorf("Delay(%d) = %v, want %v", fails, got, want)
		}
	}
}

func TestGate(t *testing.T) {
	now := time.Unix(1000, 0)
	g := Gate{now: func() time.Time { return now }}
	p := Policy{Base: time.Minute, Max: time.Hour}

	if !g.Until().IsZero() {
		t.Fatal("a new gate should be open")
	}
	g.Fail(p, 0)
	g.Fail(p, 0) // in flight when the pause began
	if g.Fails() != 1 || !g.Until().Equal(now.Add(time.Minute)) {
		t.Fatalf("fails=%d until=%v: a failure during the pause was counted", g.Fails(), g.Until())
	}
	now = now.Add(time.Minute)
	if !g.Until().IsZero() {
		t.Fatal("gate should reopen for one try")
	}
	if d := g.Fail(p, 0); d != 2*time.Minute {
		t.Errorf("second pause = %v, want it doubled", d)
	}
	now = now.Add(2 * time.Minute)
	if d := g.Fail(p, 3*time.Hour); d != 3*time.Hour {
		t.Errorf("pause = %v, want the 3h the service asked for", d)
	}
	g.Succeed()
	if !g.Until().IsZero() || g.Fails() != 0 {
		t.Error("success should reset the gate")
	}
}
