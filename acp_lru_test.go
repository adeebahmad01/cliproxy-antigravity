package main

import (
	"testing"
	"time"
)

// releaseACPReservation releases a reservation taken by acquireACP or
// livePooledACP, mimicking a turn that finished using the worker.
func releaseACPReservation(c *acpClient) {
	if c != nil {
		c.busy.Add(-1)
	}
}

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
	releaseACPReservation(ca)
	time.Sleep(20 * time.Millisecond)
	cb, err := acquireACP(cfgFor(homeB))
	if err != nil {
		t.Fatal(err)
	}
	releaseACPReservation(cb)
	// Re-acquiring A makes B the least recently used resident.
	time.Sleep(20 * time.Millisecond)
	if again, err := acquireACP(cfgFor(homeA)); err != nil || again != ca {
		t.Fatalf("re-acquire A = %v, %v", again, err)
	} else {
		releaseACPReservation(again)
	}
	time.Sleep(20 * time.Millisecond)
	cc, err := acquireACP(cfgFor(homeC))
	if err != nil {
		t.Fatal(err)
	}
	releaseACPReservation(cc)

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
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		releaseACPReservation(ca)
		releaseACPReservation(cb)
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
		c, err := acquireACP(cfgFor(t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		releaseACPReservation(c)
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
		c, err := acquireACP(cfgFor(home))
		if err != nil {
			t.Fatal(err)
		}
		releaseACPReservation(c)
	}
	acpPool.Lock()
	poolLen := len(acpPool.clients)
	acpPool.Unlock()
	if poolLen != 4 {
		t.Fatalf("pool len = %d, want 4 (unlimited)", poolLen)
	}
}

// acquireACP must return the worker already reserved. A caller that has not
// incremented busy itself cannot be protected from a concurrent acquire
// evicting the just-returned worker.
func TestACPDiscoveryDoesNotAccumulateIdleWorkers(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 1
	setConfig(base)

	cfgFor := func(home string) pluginConfig {
		cfg := base
		cfg.AccountHome = home
		return cfg
	}
	for i := 0; i < 3; i++ {
		if _, _, err := discoverModelsACP(cfgFor(t.TempDir())); err != nil {
			t.Fatal(err)
		}
		acpPool.Lock()
		poolLen := len(acpPool.clients)
		acpPool.Unlock()
		if poolLen != 1 {
			t.Fatalf("pool len after discovery %d = %d, want 1", i+1, poolLen)
		}
	}
}

func TestACPDiscoveryRetiresItsOwnSurplusWorker(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 1
	setConfig(base)

	cfgFor := func(home string) pluginConfig {
		cfg := base
		cfg.AccountHome = home
		return cfg
	}
	conversationCfg := cfgFor(t.TempDir())
	conversation, err := acquireACP(conversationCfg)
	if err != nil {
		t.Fatal(err)
	}
	conversation.lastUsed.Store(time.Now().Add(-time.Minute).UnixNano())
	defer releaseACPReservation(conversation)

	discoveryCfg := cfgFor(t.TempDir())
	if _, _, err := discoverModelsACP(discoveryCfg); err != nil {
		t.Fatal(err)
	}

	acpPool.Lock()
	_, conversationPooled := acpPool.clients[conversation.key]
	_, discoveryPooled := acpPool.clients[acpPoolKey(discoveryCfg)]
	acpPool.Unlock()
	if !conversationPooled || !conversation.alive() {
		t.Fatal("busy conversation worker was evicted")
	}
	if discoveryPooled {
		t.Fatal("surplus discovery worker remained pooled")
	}
}

func TestACPAcquireReservesWorkerUnderPoolLock(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 1
	setConfig(base)

	homeA := t.TempDir()
	homeB := t.TempDir()
	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}

	ca, err := acquireACP(cfgFor(homeA))
	if err != nil {
		t.Fatal(err)
	}
	// No caller-side busy.Add here: that is exactly the window the reservation
	// inside acquireACP has to close. B's acquire would evict A under the old
	// (unreserved) contract.
	cb, err := acquireACP(cfgFor(homeB))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseACPReservation(cb)

	if !ca.alive() {
		t.Fatal("acquire returned a worker that a concurrent acquire could evict")
	}
	acpPool.Lock()
	_, pooled := acpPool.clients[acpPoolKey(cfgFor(homeA))]
	acpPool.Unlock()
	if !pooled {
		t.Fatal("acquired worker was evicted before its caller could use it")
	}
	releaseACPReservation(ca)
}

// Session reuse reads the worker from a conversation record, so it must
// revalidate residency under the pool lock before reserving it.
func TestACPReuseReservationRejectsEvictedWorker(t *testing.T) {
	base, _, _, _ := setupFakeACP(t)
	base.ACPMaxWorkers = 1
	setConfig(base)

	homeA := t.TempDir()
	homeB := t.TempDir()
	cfgFor := func(home string) pluginConfig {
		c := base
		c.AccountHome = home
		return c
	}

	ca, err := acquireACP(cfgFor(homeA))
	if err != nil {
		t.Fatal(err)
	}
	releaseACPReservation(ca) // the turn finished, the conversation keeps the client
	if !reserveACPClient(ca) {
		t.Fatal("live pooled worker must be reservable for session reuse")
	}
	releaseACPReservation(ca)

	cb, err := acquireACP(cfgFor(homeB))
	if err != nil {
		t.Fatal(err)
	}
	defer releaseACPReservation(cb)
	deadline := time.Now().Add(3 * time.Second)
	for ca.alive() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if ca.alive() {
		t.Fatal("idle worker A was not evicted for B")
	}
	if reserveACPClient(ca) {
		t.Fatal("evicted worker must not be reservable for session reuse")
	}
}
