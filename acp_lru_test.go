package main

import (
	"testing"
	"time"
)

func TestACPMaxWorkersEvictsIdleLRU(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 2
	setConfig(base)

	homeA := t.TempDir()
	homeB := t.TempDir()
	homeC := t.TempDir()
	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}

	ca, err := acquireACP(cfgFor(homeA))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	cb, err := acquireACP(cfgFor(homeB))
	if err != nil {
		t.Fatal(err)
	}
	// Re-acquiring A makes B the least recently used resident.
	time.Sleep(20 * time.Millisecond)
	if again, err := acquireACP(cfgFor(homeA)); err != nil || again != ca {
		t.Fatalf("re-acquire A = %v, %v", again, err)
	}
	time.Sleep(20 * time.Millisecond)
	cc, err := acquireACP(cfgFor(homeC))
	if err != nil {
		t.Fatal(err)
	}

	acpPool.Lock()
	poolLen := len(acpPool.clients)
	_, bStillPooled := acpPool.clients[acpPoolKey(cfgFor(homeB))]
	acpPool.Unlock()
	if poolLen != 2 {
		t.Fatalf("pool len = %d, want 2", poolLen)
	}
	if bStillPooled {
		t.Fatal("least recently used worker B was not evicted")
	}
	deadline := time.Now().Add(3 * time.Second)
	for cb.alive() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if cb.alive() {
		t.Fatal("evicted worker B is still running")
	}
	if !ca.alive() || !cc.alive() {
		t.Fatal("the recently used workers must stay alive")
	}
}

func TestACPMaxWorkersNeverEvictsBusyWorkers(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 2
	setConfig(base)

	homeA := t.TempDir()
	homeB := t.TempDir()
	homeC := t.TempDir()
	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}

	ca, err := acquireACP(cfgFor(homeA))
	if err != nil {
		t.Fatal(err)
	}
	cb, err := acquireACP(cfgFor(homeB))
	if err != nil {
		t.Fatal(err)
	}
	ca.busy.Add(1)
	cb.busy.Add(1)
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		ca.busy.Add(-1)
		cb.busy.Add(-1)
	}
	defer release()

	cc, err := acquireACP(cfgFor(homeC))
	if err != nil {
		t.Fatal(err)
	}
	// Both residents are busy, so the cap is soft and C is allowed in.
	acpPool.Lock()
	poolLen := len(acpPool.clients)
	acpPool.Unlock()
	if poolLen != 3 {
		t.Fatalf("pool len with busy workers = %d, want 3", poolLen)
	}
	if !ca.alive() || !cb.alive() || !cc.alive() {
		t.Fatal("busy workers must not be killed")
	}

	// Once the turns finish, the next acquire reclaims the surplus LRU workers.
	release()
	homeD := t.TempDir()
	if _, err := acquireACP(cfgFor(homeD)); err != nil {
		t.Fatal(err)
	}
	acpPool.Lock()
	poolLen = len(acpPool.clients)
	acpPool.Unlock()
	if poolLen != 2 {
		t.Fatalf("pool len after idle reclaim = %d, want 2", poolLen)
	}
}

func TestACPMaxWorkersLoweredConfigEvictsIdle(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 0
	setConfig(base)

	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}
	for i := 0; i < 4; i++ {
		if _, err := acquireACP(cfgFor(t.TempDir())); err != nil {
			t.Fatal(err)
		}
	}
	acpPool.Lock()
	before := len(acpPool.clients)
	acpPool.Unlock()
	if before != 4 {
		t.Fatalf("pool len before lowering = %d, want 4", before)
	}

	lowered := base
	lowered.ACPMaxWorkers = 2
	setConfig(lowered)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		acpPool.Lock()
		n := len(acpPool.clients)
		acpPool.Unlock()
		if n == 2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	acpPool.Lock()
	after := len(acpPool.clients)
	acpPool.Unlock()
	t.Fatalf("pool len after lowering = %d, want 2", after)
}

func TestACPMaxWorkersZeroKeepsUnlimited(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 0
	setConfig(base)

	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}
	for i := 0; i < 4; i++ {
		home := t.TempDir()
		if _, err := acquireACP(cfgFor(home)); err != nil {
			t.Fatal(err)
		}
	}
	acpPool.Lock()
	poolLen := len(acpPool.clients)
	acpPool.Unlock()
	if poolLen != 4 {
		t.Fatalf("pool len = %d, want 4 (unlimited)", poolLen)
	}
}
