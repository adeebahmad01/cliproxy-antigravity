package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Resident `agy acp` mode: one long-lived agy process per account home serves requests
// through ACP sessions so sign-in, config fetches, and process startup are paid once.

const (
	acpInitTimeout      = 30 * time.Second
	acpSessionTimeout   = 60 * time.Second
	acpCloseTimeout     = 5 * time.Second
	acpWriteTimeout     = 10 * time.Second
	acpModelCacheTTL    = 10 * time.Minute
	acpStderrTailBytes  = 4096
	acpCancelGrace      = 3 * time.Second
	acpPermissionCancel = "cancelled"
)

type acpRPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpRPCError) Error() string { return fmt.Sprintf("agy acp error %d: %s", e.Code, e.Message) }

type acpMessage struct {
	ID     json.RawMessage `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *acpRPCError    `json:"error,omitempty"`
}

type acpReply struct {
	result json.RawMessage
	err    error
}

type acpUpdate struct {
	tool    *acpReadEvent
	Kind    string
	Text    string
	Content json.RawMessage
}

type acpWriteReq struct {
	data []byte
	done chan error
}

// acpSink queues one session's updates without blocking the shared reader.
type acpSink struct {
	stagedReads *acpStagedReads // Owned by the turn consuming updates.
	mu          sync.Mutex
	items       []acpUpdate
	notify      chan struct{}
}

func newACPSink() *acpSink { return &acpSink{notify: make(chan struct{}, 1)} }

func (s *acpSink) push(u acpUpdate) {
	s.mu.Lock()
	s.items = append(s.items, u)
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

func (s *acpSink) drain() []acpUpdate {
	s.mu.Lock()
	items := s.items
	s.items = nil
	s.mu.Unlock()
	return items
}

type acpModelOption struct {
	ID   string
	Name string
}

type acpModelSet struct {
	Bases    []acpModelOption // configOptions "model" values, e.g. gemini-4-hydrogen
	Variants []acpModelOption // models.availableModels, e.g. gemini-4-hydrogen-high
	Fetched  time.Time
}

func (m acpModelSet) has(id string) bool {
	for _, o := range m.Bases {
		if o.ID == id {
			return true
		}
	}
	for _, o := range m.Variants {
		if o.ID == id {
			return true
		}
	}
	return false
}

var errACPWorkerExited = errors.New("agy acp exited")

type acpClient struct {
	key           string
	home          string
	busy          atomic.Int64
	discoveryOnly atomic.Bool  // true until an execution path adopts a discovery-started worker
	lastUsed      atomic.Int64 // unix nanos of the last acquire, for LRU eviction
	lastDone      atomic.Int64 // unix nanos when the last prompt turn ended
	cmd           *exec.Cmd
	in            io.WriteCloser
	writeCh       chan acpWriteReq
	next          atomic.Int64

	mu       sync.Mutex
	pending  map[int64]chan acpReply
	sessions map[string]*acpSink
	models   acpModelSet

	skipPermissions bool
	dead            chan struct{}
	deadOnce        sync.Once
	deadErr         error
	stderr          *tailBuffer
}

type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
	max int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

type acpStart struct {
	home      string
	done      chan struct{}
	client    *acpClient
	err       error
	waiters   int // acquires blocked on done; each holds a reservation
	completed bool
	noEvict   bool // discovery: never evict warm conversation workers
}

var acpPool = struct {
	sync.Mutex
	generation uint64
	retired    bool
	clients    map[string]*acpClient
	starting   map[string]*acpStart
	temps      map[*acpClient]struct{}
	draining   map[*acpClient]struct{} // stalled residents still serving other turns
}{clients: map[string]*acpClient{}, starting: map[string]*acpStart{}, temps: map[*acpClient]struct{}{}}

func untrackTempACP(c *acpClient) {
	if c == nil {
		return
	}
	acpPool.Lock()
	delete(acpPool.temps, c)
	acpPool.Unlock()
}

var acpQuiesceState = struct {
	sync.Mutex
	draining bool
	inFlight int64
}{}

func beginACPWork() error {
	acpQuiesceState.Lock()
	defer acpQuiesceState.Unlock()
	if acpQuiesceState.draining {
		return pRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
	}
	acpQuiesceState.inFlight++
	return nil
}

func endACPWork() {
	acpQuiesceState.Lock()
	if acpQuiesceState.inFlight > 0 {
		acpQuiesceState.inFlight--
	}
	acpQuiesceState.Unlock()
}

func resetACPQuiesceForTest() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = false
	acpQuiesceState.inFlight = 0
	acpQuiesceState.Unlock()
	acpPool.Lock()
	acpPool.retired = false
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.Unlock()
}

func acpArgs(cfg pluginConfig) []string {
	args := []string{"acp"}
	if cfg.DangerouslySkipPermissions {
		args = append(args, "--dangerously-skip-permissions")
	}
	if cfg.Sandbox {
		args = append(args, "--sandbox")
	}
	return args
}

func acpPoolKey(cfg pluginConfig) string {
	return strings.Join(append([]string{resolveBinaryPath(cfg.BinaryPath), cfg.AccountHome, cfg.Workdir}, acpArgs(cfg)...), "\x00")
}

// resolveSessionWorkdir ensures ACP session/new always receives an absolute cwd.
func resolveSessionWorkdir(workdir string) string {
	if trimmed := strings.TrimSpace(workdir); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return trimmed
	}
	if wd, err := os.Getwd(); err == nil && wd != "" {
		return wd
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return string(filepath.Separator)
}

// acquireACP returns the live resident client for cfg's account, starting one when needed.
func acquireACP(cfg pluginConfig) (*acpClient, error) {
	return acquireACPContextMode(context.Background(), cfg, false)
}

// acquireACPDiscovery reuses or starts a pooled worker for model discovery
// without evicting warm conversation workers: a catalog refresh must never
// kick out the resident that holds retained sessions.
func acquireACPDiscovery(cfg pluginConfig) (*acpClient, error) {
	return acquireACPContextMode(context.Background(), cfg, true)
}

func acquireACPContextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return classifyAgyError(err, "")
	}
	return err
}

func waitForACPStart(ctx context.Context, pending *acpStart, discovery bool) (*acpClient, error) {
	select {
	case <-pending.done:
		if err := ctx.Err(); err != nil {
			if pending.client != nil && pending.err == nil {
				pending.client.busy.Add(-1)
				trimACPAfterWork()
			}
			return nil, acquireACPContextError(err)
		}
		if pending.client != nil && pending.err == nil && !discovery {
			pending.client.discoveryOnly.Store(false)
		}
		return pending.client, pending.err
	case <-ctx.Done():
		acpPool.Lock()
		if pending.completed {
			client, err := pending.client, pending.err
			acpPool.Unlock()
			if client != nil && err == nil {
				client.busy.Add(-1)
				trimACPAfterWork()
			}
			return nil, acquireACPContextError(ctx.Err())
		}
		pending.waiters--
		acpPool.Unlock()
		return nil, acquireACPContextError(ctx.Err())
	}
}

// acquireACPContext returns the live resident client for cfg's account, starting one when needed
// while respecting ctx cancellation and deadlines.
func acquireACPContext(ctx context.Context, cfg pluginConfig) (*acpClient, error) {
	return acquireACPContextMode(ctx, cfg, false)
}

func acquireACPContextMode(ctx context.Context, cfg pluginConfig, noEvict bool) (*acpClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, acquireACPContextError(err)
	}
	key := acpPoolKey(cfg)
	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		return nil, pRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
	}
	if err := accountCoolingError(cfg); err != nil {
		acpPool.Unlock()
		return nil, err
	}
	if c := acpPool.clients[key]; c != nil && c.alive() {
		if !noEvict {
			c.discoveryOnly.Store(false)
		}
		reserveACPClientLocked(c)
		acpPool.Unlock()
		return c, nil
	}
	if pending := acpPool.starting[key]; pending != nil {
		pending.waiters++
		acpPool.Unlock()
		return waitForACPStart(ctx, pending, noEvict)
	}
	gen := acpPool.generation
	pending := &acpStart{home: cfg.AccountHome, done: make(chan struct{}), waiters: 1, noEvict: noEvict}
	acpPool.starting[key] = pending
	acpPool.Unlock()

	safeGo("startACP", func() {
		client, err := startACP(cfg, key, false)

		var evicted []*acpClient
		orphanedDiscovery := false
		// Read the current cap before taking acpPool: setConfig holds configState
		// while it detaches pool generations, so the reverse order would deadlock.
		maxWorkers := currentConfig().ACPMaxWorkers
		acpPool.Lock()
		delete(acpPool.temps, client)
		stillValid := !acpPool.retired && acpPool.generation == gen && acpPool.starting[key] == pending
		if acpPool.starting[key] == pending {
			delete(acpPool.starting, key)
		}
		if err == nil && !stillValid {
			err = pRetryableError("agy_acp_invalidated", "agy acp pool was invalidated during startup", http.StatusServiceUnavailable)
			if client != nil {
				go client.shutdown(err)
				client = nil
			}
		}
		if err == nil && stillValid {
			client.discoveryOnly.Store(pending.noEvict)
			acpPool.clients[key] = client
			// Reserve one slot for every caller waiting on this startup.
			// This must happen under the pool lock: once it is unlocked an idle
			// worker is evictable and callers have no safe window to increment busy.
			for i := 0; i < pending.waiters; i++ {
				reserveACPClientLocked(client)
			}
			keepKey := key
			if pending.waiters == 0 {
				client.lastUsed.Store(time.Now().UnixNano())
				keepKey = ""
				orphanedDiscovery = pending.noEvict
			}
			if !pending.noEvict {
				evicted = evictIdleACPLocked(keepKey, maxWorkers)
			}
		}
		pending.client, pending.err, pending.completed = client, err, true
		acpPool.Unlock()
		for _, c := range evicted {
			c := c
			safeGo("evictACP", func() {
				c.shutdownSettled(errors.New("agy acp worker evicted by acp_max_workers"))
			})
		}
		if err == nil && stillValid && orphanedDiscovery {
			retireACPDiscoveryIfSurplus(client, maxWorkers)
		}
		if err == nil && stillValid && !pending.noEvict {
			if latest := currentConfig().ACPMaxWorkers; latest > 0 && latest != maxWorkers {
				trimACPIdle(latest)
			}
		}
		close(pending.done)
	})

	return waitForACPStart(ctx, pending, noEvict)
}

// reserveACPClientLocked marks c as in use. The caller must hold acpPool.
func reserveACPClientLocked(c *acpClient) {
	c.lastUsed.Store(time.Now().UnixNano())
	c.busy.Add(1)
}

// reserveACPClient reserves the pooled resident backing a stored session.
// Session reuse reads the client from the conversation record, so it must
// revalidate residency under the pool lock before touching it: an LRU eviction
// or a generation reload may already be shutting the worker down.
func reserveACPClient(c *acpClient) bool {
	if c == nil {
		return false
	}
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.retired || acpPool.clients[c.key] != c || !c.alive() {
		return false
	}
	c.discoveryOnly.Store(false)
	reserveACPClientLocked(c)
	return true
}

// evictIdleACPLocked removes idle residents beyond max workers, oldest first.
// Busy workers and the resident that is about to serve the current request are
// never candidates, so the cap is soft: a burst across more accounts than max
// still runs, and the surplus is reclaimed as soon as the turns finish.
// The caller must hold acpPool and shut the returned clients down after unlock.
func evictIdleACPLocked(keep string, max int) []*acpClient {
	if max <= 0 {
		return nil
	}
	var evicted []*acpClient
	for key, c := range acpPool.clients {
		if !c.alive() {
			delete(acpPool.clients, key)
			evicted = append(evicted, c)
		}
	}
	overflow := len(acpPool.clients) - max
	if overflow <= 0 {
		return evicted
	}
	candidates := make([]*acpClient, 0, len(acpPool.clients))
	for key, c := range acpPool.clients {
		if key == keep || c.busy.Load() > 0 || !c.alive() {
			continue
		}
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].lastUsed.Load() < candidates[j].lastUsed.Load()
	})
	if overflow > len(candidates) {
		overflow = len(candidates)
	}
	workerEvictions.Add(uint64(overflow))
	for _, c := range candidates[:overflow] {
		delete(acpPool.clients, c.key)
		evicted = append(evicted, c)
	}
	return evicted
}

// trimACPIdle evicts idle workers beyond max, oldest first. It is safe to call
// while the pool is empty or within cap.
func trimACPIdle(max int) {
	if max <= 0 {
		return
	}
	acpPool.Lock()
	var evicted []*acpClient
	if len(acpPool.clients) > max {
		evicted = evictIdleACPLocked("", max)
	}
	acpPool.Unlock()
	for _, c := range evicted {
		c := c
		safeGo("trimACP", func() {
			c.shutdownSettled(errors.New("agy acp worker evicted by acp_max_workers"))
		})
	}
}

// trimACPAfterWork applies the cap once a turn (or model discovery) releases
// its worker. Reading the config first avoids touching the pool at all when the
// cap is disabled.
func trimACPAfterWork() {
	if currentConfig().ACPMaxWorkers <= 0 {
		return
	}
	safeGo("trimACPAfterWork", func() {
		trimACPIdle(currentConfig().ACPMaxWorkers)
	})
}

// retireACPDiscoveryIfSurplus removes only an idle discovery-only worker that
// pushed the pool beyond the configured cap. The caller must not hold acpPool.
func retireACPDiscoveryIfSurplus(c *acpClient, max int) {
	if c == nil || max <= 0 || !c.discoveryOnly.Load() || c.busy.Load() > 0 {
		return
	}
	acpPool.Lock()
	retire := c.discoveryOnly.Load() && c.busy.Load() == 0 && acpPool.clients[c.key] == c && len(acpPool.clients) > max
	if retire {
		delete(acpPool.clients, c.key)
		workerEvictions.Add(1)
	}
	acpPool.Unlock()
	if retire {
		safeGo("retireACPDiscovery", func() {
			c.shutdownSettled(errors.New("agy acp worker evicted by acp_max_workers"))
		})
	}
}

// releaseACPDiscovery releases a discovery reservation and retires that exact
// worker when it is still discovery-only and surplus. Execution adoption clears
// the marker before this check, so it is never selected as a warm-worker trim.
func releaseACPDiscovery(c *acpClient) {
	if c == nil {
		return
	}
	c.busy.Add(-1)
	retireACPDiscoveryIfSurplus(c, currentConfig().ACPMaxWorkers)
}

// retireACPAccount closes the resident of one account once its turns finish.
// It backs the invalid-license account cooldown: that credential cannot serve
// until it is revalidated, so its worker is retired instead of waiting for LRU
// eviction. Quota and rate-limit errors never call this.
func retireACPAccount(home, reason string) {
	key := accountCooldownKeyForHome(home)
	var retired []*acpClient
	acpPool.Lock()
	for poolKey, pending := range acpPool.starting {
		if accountCooldownKeyForHome(pending.home) == key {
			delete(acpPool.starting, poolKey)
		}
	}
	var temporary []*acpClient
	for c := range acpPool.temps {
		if accountCooldownKeyForHome(c.home) == key {
			delete(acpPool.temps, c)
			temporary = append(temporary, c)
		}
	}
	for poolKey, c := range acpPool.clients {
		if accountCooldownKeyForHome(c.home) == key {
			delete(acpPool.clients, poolKey)
			retired = append(retired, c)
		}
	}
	acpPool.Unlock()
	for _, c := range temporary {
		c.shutdown(errors.New(reason))
	}
	for _, c := range retired {
		c := c
		safeGo("retireACPAccount", func() {
			for c.busy.Load() > 0 {
				time.Sleep(time.Second)
			}
			c.shutdown(errors.New(reason))
		})
	}
}

// retireACPExcept closes the residents of homes outside keep once their turns finish.
func retireACPExcept(keep map[string]bool) {
	var retired []*acpClient
	acpPool.Lock()
	for key, pending := range acpPool.starting {
		if !keep[pending.home] {
			delete(acpPool.starting, key)
		}
	}
	for key, c := range acpPool.clients {
		if !keep[c.home] {
			delete(acpPool.clients, key)
			retired = append(retired, c)
		}
	}
	acpPool.Unlock()
	for _, c := range retired {
		c := c
		safeGo("retireACP", func() {
			for c.busy.Load() > 0 {
				time.Sleep(time.Second)
			}
			c.shutdown(errors.New("agy acp account disabled"))
		})
	}
}

// livePooledACP returns the running resident for cfg's account, or nil when there is none.
func livePooledACP(cfg pluginConfig) *acpClient {
	acpPool.Lock()
	defer acpPool.Unlock()
	if acpPool.retired {
		return nil
	}
	if c := acpPool.clients[acpPoolKey(cfg)]; c != nil && c.alive() {
		reserveACPClientLocked(c)
		return c
	}
	return nil
}

// detachACPGeneration increments the pool generation and returns residents from the
// previous generation so config reloads never kill residents created for the new config.
func detachACPGeneration() []*acpClient {
	acpPool.Lock()
	acpPool.generation++
	clients := acpPool.clients
	draining := acpPool.draining
	acpPool.draining = nil
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.Unlock()
	suspendAllConvs()
	out := make([]*acpClient, 0, len(clients)+len(draining))
	for c := range draining {
		out = append(out, c)
	}
	for _, c := range clients {
		out = append(out, c)
	}
	return out
}

func closeDetachedACP(clients []*acpClient) {
	shutdownSettledAll(clients, errors.New("agy acp pool closed"))
}

func closeAllACP() {
	closeDetachedACP(detachACPGeneration())
}

func retireAllACP() {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	acpPool.Lock()
	acpPool.retired = true
	acpPool.generation++
	clients := acpPool.clients
	draining := acpPool.draining
	acpPool.draining = nil
	temps := acpPool.temps
	acpPool.clients = map[string]*acpClient{}
	acpPool.starting = map[string]*acpStart{}
	acpPool.temps = map[*acpClient]struct{}{}
	acpPool.Unlock()
	suspendAllConvs()
	all := make([]*acpClient, 0, len(clients)+len(draining))
	for _, c := range clients {
		all = append(all, c)
	}
	for c := range draining {
		all = append(all, c)
	}
	shutdownSettledAll(all, errors.New("agy acp pool retired"))
	for c := range temps {
		c.shutdown(errors.New("agy acp pool retired"))
	}
}

func startACP(cfg pluginConfig, key string, temporary bool) (*acpClient, error) {
	if err := validateBinaryPath(cfg.BinaryPath); err != nil {
		return nil, pError("invalid_binary", err.Error(), http.StatusBadRequest)
	}
	binPath := resolveBinaryPath(cfg.BinaryPath)
	cmd := exec.Command(binPath, acpArgs(cfg)...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	applyAccountEnv(cmd, cfg)
	configureSysProcAttr(cmd)
	// The resident process outlives any request context; Cancel is only valid with CommandContext,
	// and shutdown kills the process group itself.
	cmd.Cancel = nil
	stderr := &tailBuffer{max: acpStderrTailBytes}
	cmd.Stderr = stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, classifyAgyError(err, "")
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, classifyAgyError(err, "")
	}
	if err := cmd.Start(); err != nil {
		return nil, classifyAgyError(err, stderr.String())
	}
	c := &acpClient{
		key:             key,
		home:            cfg.AccountHome,
		cmd:             cmd,
		in:              in,
		writeCh:         make(chan acpWriteReq, 16),
		pending:         map[int64]chan acpReply{},
		sessions:        map[string]*acpSink{},
		skipPermissions: cfg.DangerouslySkipPermissions,
		dead:            make(chan struct{}),
		stderr:          stderr,
	}
	go c.writeLoop()
	go c.readLoop(out)

	acpPool.Lock()
	if acpPool.retired {
		acpPool.Unlock()
		err := pRetryableError("plugin_quiescing", "cliproxy-antigravity plugin is shutting down", http.StatusServiceUnavailable)
		c.shutdown(err)
		return nil, err
	}
	if err := accountCoolingError(cfg); err != nil {
		acpPool.Unlock()
		c.shutdown(err)
		return nil, err
	}
	// Track both temporary discovery processes and in-flight pool startups so shutdown stops them immediately.
	acpPool.temps[c] = struct{}{}
	acpPool.Unlock()

	initCtx, cancel := context.WithTimeout(context.Background(), acpInitTimeout)
	defer cancel()
	_, err = c.call(initCtx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{},
		"clientInfo":         map[string]any{"name": pluginID, "version": pluginVersion},
	})
	if err != nil {
		untrackTempACP(c)
		c.shutdown(err)
		return nil, c.wrapErr(err)
	}
	_ = temporary
	return c, nil
}

func (c *acpClient) alive() bool {
	select {
	case <-c.dead:
		return false
	default:
		return true
	}
}

// agy writes a finished turn to disk asynchronously. A session whose worker is
// killed within a few seconds of a turn resumes from an incomplete history and
// loses most of its prompt cache (measured: 36% cached at once, 91% after 5s).
var acpSettleWindow = 5 * time.Second

// shutdownSettled stops the worker once its last turn has had acpSettleWindow
// to persist, or at once if it exits first or has been idle that long. A turn
// that finishes while waiting extends the settle window, bounded to twice the
// configured window so repeated completions cannot delay shutdown forever.
func (c *acpClient) shutdownSettled(reason error) {
	deadline := time.Now().Add(2 * acpSettleWindow)
	for c.alive() {
		settleUntil := time.Unix(0, c.lastDone.Load()).Add(acpSettleWindow)
		if settleUntil.After(deadline) {
			settleUntil = deadline
		}
		wait := time.Until(settleUntil)
		if wait <= 0 {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-c.dead:
			timer.Stop()
			c.shutdown(reason)
			return
		case <-timer.C:
		}
	}
	c.shutdown(reason)
}

func shutdownSettledAll(clients []*acpClient, reason error) {
	var wg sync.WaitGroup
	for _, c := range clients {
		wg.Add(1)
		go func(c *acpClient) { defer wg.Done(); c.shutdownSettled(reason) }(c)
	}
	wg.Wait()
}

func (c *acpClient) shutdown(reason error) {
	c.markDead(reason)
	_ = c.in.Close()
	killProcessTree(c.cmd)
}

func (c *acpClient) markDead(reason error) {
	c.deadOnce.Do(func() {
		if reason == nil {
			reason = errACPWorkerExited
		}
		c.deadErr = reason
		close(c.dead)
		c.mu.Lock()
		for id, ch := range c.pending {
			ch <- acpReply{err: reason}
			delete(c.pending, id)
		}
		for _, sink := range c.sessions {
			sink.push(acpUpdate{Kind: "__dead"})
		}
		c.mu.Unlock()
	})
}

func (c *acpClient) writeLoop() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cliproxy-antigravity: acp writer panic: %v", r)
		}
	}()
	for {
		select {
		case <-c.dead:
			return
		case req := <-c.writeCh:
			_, err := c.in.Write(req.data)
			req.done <- err
		}
	}
}

func (c *acpClient) readLoop(out io.Reader) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("cliproxy-antigravity: acp reader panic: %v", r)
		}
		c.markDead(errACPWorkerExited)
		// agy spawns a language-server child in its process group; reap the whole group.
		killProcessTree(c.cmd)
		_ = c.cmd.Wait()
	}()
	scan := bufio.NewScanner(out)
	scan.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scan.Scan() {
		line := bytes.TrimSpace(scan.Bytes())
		if len(line) == 0 {
			continue
		}
		var msg acpMessage
		if json.Unmarshal(line, &msg) != nil {
			continue
		}
		c.dispatch(msg)
	}
	if err := scan.Err(); err != nil {
		c.markDead(fmt.Errorf("reading agy acp output: %w", err))
	}
}

func (c *acpClient) dispatch(msg acpMessage) {
	hasID := len(msg.ID) > 0 && string(msg.ID) != "null"
	switch {
	case msg.Method != "" && hasID:
		c.answerAgentRequest(msg)
	case msg.Method == "session/update":
		var p struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string          `json:"sessionUpdate"`
				Content json.RawMessage `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(msg.Params, &p) != nil {
			return
		}
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if sink == nil {
			return
		}
		u := acpUpdate{Kind: p.Update.Kind, Content: p.Update.Content}
		if u.Kind == "tool_call" || u.Kind == "tool_call_update" {
			u.tool = readEvent(msg.Params)
		}
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(p.Update.Content, &block) == nil && block.Type == "text" {
			u.Text = block.Text
		}
		sink.push(u)
	case msg.Method == "" && hasID:
		var id int64
		if json.Unmarshal(msg.ID, &id) != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch == nil {
			return
		}
		if msg.Error != nil {
			ch <- acpReply{err: msg.Error}
			return
		}
		ch <- acpReply{result: msg.Result}
	}
}

// answerAgentRequest refuses every agent->client request: built-in tool permissions are denied
// (so agy cannot touch the CLIProxyAPI host) and fs/terminal methods are not offered.
func (c *acpClient) answerAgentRequest(msg acpMessage) {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	if json.Unmarshal(msg.Params, &p) == nil && p.SessionID != "" {
		c.mu.Lock()
		sink := c.sessions[p.SessionID]
		c.mu.Unlock()
		if sink != nil {
			kind := "unsupported_agent_request"
			if msg.Method == "session/request_permission" {
				kind = msg.Method
			}
			sink.push(acpUpdate{Kind: kind})
		}
	}
	if msg.Method == "session/request_permission" {
		outcome := map[string]any{"outcome": acpPermissionCancel}
		if c.skipPermissions {
			if id := firstAllowOption(msg.Params); id != "" {
				outcome = map[string]any{"outcome": "selected", "optionId": id}
			}
		}
		_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"outcome": outcome}}, acpCancelGrace)
		return
	}
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": -32601, "message": "not supported by cliproxy-antigravity"}}, acpCancelGrace)
}

func firstAllowOption(params json.RawMessage) string {
	var p struct {
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	for _, o := range p.Options {
		if strings.HasPrefix(o.Kind, "allow") {
			return o.OptionID
		}
	}
	return ""
}

func (c *acpClient) write(v any) error {
	return c.writeWithTimeout(context.Background(), v, acpWriteTimeout)
}

func (c *acpClient) writeWithTimeout(ctx context.Context, v any, timeout time.Duration) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if c.writeCh == nil {
		// Direct writer fallback for unit tests constructing lightweight acpClient stubs.
		if _, err = c.in.Write(raw); err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
			return err
		}
		return nil
	}
	req := acpWriteReq{data: raw, done: make(chan error, 1)}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case c.writeCh <- req:
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// Not queued yet, so the resident connection framing is still intact.
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}

	select {
	case err := <-req.done:
		if err != nil {
			c.shutdown(fmt.Errorf("writing to agy acp: %w", err))
		}
		return err
	case <-c.dead:
		return c.deadErr
	case <-ctx.Done():
		// A partially written JSON-RPC line corrupts framing, so retire the resident.
		c.shutdown(ctx.Err())
		return ctx.Err()
	case <-timer.C:
		err := errors.New("writing to agy acp timed out")
		c.shutdown(err)
		return err
	}
}

func (c *acpClient) notify(method string, params any) {
	_ = c.writeWithTimeout(context.Background(), map[string]any{"jsonrpc": "2.0", "method": method, "params": params}, acpCancelGrace)
}

func (c *acpClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.callWithWriteSignal(ctx, method, params, nil)
}

func (c *acpClient) callWithWriteSignal(ctx context.Context, method string, params any, written chan<- struct{}) (json.RawMessage, error) {
	id := c.next.Add(1)
	ch := make(chan acpReply, 1)
	c.mu.Lock()
	if !c.alive() {
		c.mu.Unlock()
		return nil, c.deadErr
	}
	c.pending[id] = ch
	c.mu.Unlock()
	if err := c.writeWithTimeout(ctx, map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, acpWriteTimeout); err != nil {
		c.forget(id)
		return nil, err
	}
	if written != nil {
		close(written)
	}
	select {
	case r := <-ch:
		return r.result, r.err
	case <-ctx.Done():
		c.forget(id)
		return nil, ctx.Err()
	}
}

func (c *acpClient) forget(id int64) {
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
}

func (c *acpClient) register(sessionID string) *acpSink {
	sink := newACPSink()
	c.mu.Lock()
	c.sessions[sessionID] = sink
	c.mu.Unlock()
	return sink
}

func (c *acpClient) unregister(sessionID string) {
	c.mu.Lock()
	delete(c.sessions, sessionID)
	c.mu.Unlock()
}

func (c *acpClient) wrapErr(err error) error {
	classified := c.classifyErr(err)
	noteAccountCooldownFromError(c.home, classified)
	return classified
}

func (c *acpClient) classifyErr(err error) error {
	if err == nil {
		return nil
	}
	var pe *pluginError
	if errors.As(err, &pe) {
		return err
	}
	var rpcErr *acpRPCError
	if errors.As(err, &rpcErr) {
		if structured := acpStructuredAccountError(rpcErr); structured != nil {
			return classifyAgyFailure(errors.New(rpcErr.Message), *structured, true, "")
		}
		return classifyAgyError(errors.New(rpcErr.Message), "")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return classifyAgyError(err, "")
	}
	// A resident worker's stderr spans turns and cannot identify this failure.
	return classifyAgyError(err, "")
}

// Only the current RPC's structured data can authorize a disable. The
// message, streamed text and resident stderr are not evidence.
func acpStructuredAccountError(err *acpRPCError) *agyStructuredError {
	var structured agyStructuredError
	if json.Unmarshal(err.Data, &structured) == nil &&
		(isAgyTOSReason(structured.Reason) || agyLicenseUnavailable(structured.ShortError) || agyAccountNotEligible(structured.ShortError)) {
		return &structured
	}
	return nil
}

func isACPModelRejection(err *acpRPCError) bool {
	if err == nil {
		return false
	}
	if err.Code == -32602 {
		return true
	}
	lower := strings.ToLower(err.Message)
	return strings.Contains(lower, "model") && (strings.Contains(lower, "not found") ||
		strings.Contains(lower, "unknown") ||
		strings.Contains(lower, "not available") ||
		strings.Contains(lower, "unavailable") ||
		strings.Contains(lower, "unsupported") ||
		strings.Contains(lower, "invalid"))
}

type acpSessionInfo struct {
	SessionID     string `json:"sessionId"`
	ConfigOptions []struct {
		ID       string `json:"id"`
		Category string `json:"category"`
		Options  []struct {
			Value string `json:"value"`
			Name  string `json:"name"`
		} `json:"options"`
	} `json:"configOptions"`
	Models struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
	} `json:"models"`
}

func (s acpSessionInfo) modelSet() acpModelSet {
	set := acpModelSet{Fetched: time.Now()}
	for _, o := range s.ConfigOptions {
		if o.Category != "model" && o.ID != "model" {
			continue
		}
		for _, v := range o.Options {
			if v.Value != "" {
				set.Bases = append(set.Bases, acpModelOption{ID: v.Value, Name: v.Name})
			}
		}
	}
	for _, m := range s.Models.AvailableModels {
		if m.ModelID != "" {
			set.Variants = append(set.Variants, acpModelOption{ID: m.ModelID, Name: m.Name})
		}
	}
	return set
}

func (c *acpClient) newSession(ctx context.Context, cwd string) (acpSessionInfo, error) {
	var info acpSessionInfo
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	raw, err := c.call(sctx, "session/new", map[string]any{"cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.SessionID == "" {
		return info, pError("invalid_upstream_response", "agy acp returned no session ID", http.StatusBadGateway)
	}
	if set := info.modelSet(); len(set.Bases)+len(set.Variants) > 0 {
		c.mu.Lock()
		c.models = set
		c.mu.Unlock()
	}
	return info, nil
}

func (c *acpClient) closeSession(sessionID string) {
	c.unregister(sessionID)
	if !c.alive() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpCloseTimeout)
	defer cancel()
	_, _ = c.call(ctx, "session/close", map[string]any{"sessionId": sessionID})
}

// listModels returns the account's ACP model set, opening a throwaway session when the cache is stale.
func (c *acpClient) listModels(ctx context.Context, cwd string) (acpModelSet, error) {
	c.mu.Lock()
	cached := c.models
	c.mu.Unlock()
	if len(cached.Bases)+len(cached.Variants) > 0 && time.Since(cached.Fetched) < acpModelCacheTTL {
		return cached, nil
	}
	info, err := c.newSession(ctx, cwd)
	if err != nil {
		return acpModelSet{}, err
	}
	c.closeSession(info.SessionID)
	return info.modelSet(), nil
}

// acpModelChoice maps the plugin's model and effort to an ACP model ID, preferring the effort
// variant (e.g. gemini-4-hydrogen-xhigh) and falling back to the bare model.
func acpModelChoice(opts agyOptions, models acpModelSet) string {
	native := strings.TrimSpace(opts.NativeModel)
	if native == "" {
		return ""
	}
	effort := strings.TrimSpace(opts.ReasoningEffort)
	if effort != "" && extractEffortSuffix(native) == "" {
		candidates := []string{native + "-" + effort}
		switch effort {
		case "xhigh":
			candidates = append(candidates, native+"-x-high", native+"-extra-high")
		case "medium":
			candidates = append(candidates, native+"-med")
		}
		for _, candidate := range candidates {
			if models.has(candidate) {
				return candidate
			}
		}
	}
	return native
}

type acpPromptBlock = map[string]any

func acpUsageToAgy(raw json.RawMessage) agyUsage {
	var u struct {
		InputTokens      int `json:"inputTokens"`
		OutputTokens     int `json:"outputTokens"`
		CachedReadTokens int `json:"cachedReadTokens"`
		ThoughtTokens    int `json:"thoughtTokens"`
		TotalTokens      int `json:"totalTokens"`
	}
	_ = json.Unmarshal(raw, &u)
	// ACP inputTokens excludes cache reads; OpenAI prompt_tokens counts them (cached_tokens is a subset).
	input := u.InputTokens + u.CachedReadTokens
	return agyUsage{
		InputTokens:     input,
		OutputTokens:    u.OutputTokens,
		ThinkingTokens:  u.ThoughtTokens,
		CacheReadTokens: u.CachedReadTokens,
		TotalTokens:     input + u.OutputTokens,
	}
}

var errACPCancelConfirmed = errors.New("ACP confirmed cancellation before answer text")
var errACPClientGone = errors.New("client stream closed")

// errACPRepairReplay marks a retryable failure of a repair, continuation or
// replan turn so the caller can replay the full transcript when no output was
// sent yet, instead of returning the raw upstream error.
var errACPRepairReplay = errors.New("ACP repair turn failed retryably before output")

func drainACP(limit time.Duration) {
	acpQuiesceState.Lock()
	acpQuiesceState.draining = true
	acpQuiesceState.Unlock()

	safeGo("drainACP", func() {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			acpQuiesceState.Lock()
			inFlight := acpQuiesceState.inFlight
			acpQuiesceState.Unlock()
			if inFlight <= 0 {
				break
			}
			time.Sleep(time.Second)
		}
		retireAllACP()
	})
}

// runACP executes one prompt on the resident agy for cfg's account. onUpdate, when set, receives
// each agent_message_chunk and agent_thought_chunk as it streams; returning an error from it cancels the ACP turn.
func runACP(parentCtx context.Context, cfg pluginConfig, opts agyOptions, plan *acpPlan, onUpdate func(acpUpdate) error, onPromptStart func(), canRetry func() bool) (agyResult, *acpConv, error) {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	ctx, cancel := context.WithTimeout(parentCtx, commandTimeout(cfg))
	defer cancel()

	// Reserve the successful initial worker before its per-turn release can
	// trigger eviction. Failed attempts retain nothing across a full replay.
	if (opts.HasTools && cfg.ToolCallRepairAttempts > 0) || cfg.EmptyResponseRepairAttempts > 0 {
		var held *acpClient
		opts.holdForRepair = func(c *acpClient) {
			c.busy.Add(1)
			held = c
		}
		defer func() {
			if held != nil {
				held.busy.Add(-1)
				trimACPAfterWork()
			}
		}()
	}

	emitted := false
	wrapped := func(u acpUpdate) error {
		if onUpdate == nil {
			// Non-streaming turns only collect message text, so a discarded thought must not block a retry.
			emitted = emitted || u.Kind == "agent_message_chunk"
			return nil
		}
		if err := onUpdate(u); err != nil {
			return err
		}
		// Streaming may buffer protocol markup or deferred reasoning without
		// sending anything; only committed output blocks a pre-output replay.
		if plan.outputCommitted != nil {
			emitted = emitted || plan.outputCommitted()
		} else {
			emitted = true
		}
		return nil
	}
	var blocks []acpPromptBlock
	var reuse *acpConv
	if plan.reuse != nil {
		blocks, reuse = plan.follow, plan.reuse
	} else {
		var err error
		if blocks, err = plan.ensureFull(); err != nil {
			return agyResult{}, nil, err
		}
	}
	var follow *followupMetric
	if reuse != nil && cfg.ACPCacheMetricsFile != "" && !reuse.lastUsed.IsZero() {
		follow = &followupMetric{idle: time.Since(reuse.lastUsed), previous: reuse.lastUsage, saved: plan.followupSaved}
		for _, block := range blocks {
			if text, ok := block["text"].(string); ok {
				follow.bytes += len(text)
			}
		}
	}
	result, conv, err, retryable := runACPWithRetention(ctx, cfg, opts, blocks, wrapped, onPromptStart, reuse, plan)
	replayed := false
	metricWritten := false
	replayFull := func(reason string) error {
		plan.replay = replayDiagnostic{Reason: reason}
		ctx = opts.recovery.begin(ctx)
		full, fullErr := plan.ensureFull()
		if fullErr != nil {
			return fullErr
		}
		if ctx.Err() != nil && opts.recovery != nil {
			if ctx.Err() == context.Canceled {
				return errACPClientGone
			}
			return classifyAgyError(ctx.Err(), "")
		}
		plan.cacheMetric = "retry_full_replay"
		follow = nil
		previousUsage := result.Usage
		result, conv, err, _ = runACPWithRetention(ctx, cfg, opts, full, wrapped, onPromptStart, nil, plan)
		if opts.recovery != nil {
			result.Usage.addTurn(previousUsage)
		}
		replayed = true
		return nil
	}
	for {
		// A reused session that is gone (agy restarted, session evicted) is replayed in full, as is a
		// fresh session whose resident died; both only before any chunk reached the client.
		var violation *structuredTOSError
		if err == errACPCancelConfirmed {
			return result, nil, errACPClientGone
		}
		canReplay := !replayed && err != nil && !result.nativeActivity && !errors.As(err, &violation) && (canRetry == nil || canRetry()) && ctx.Err() == nil
		if opts.recovery != nil && canReplay && !plan.boundedReplay() {
			canReplay = false
		}
		if canReplay && ((!emitted && (retryable || (reuse != nil && sessionGone(err)))) || (!opts.WebSearch && opts.recovery.retryIdle(ctx, result, err))) {
			if rerr := replayFull(errorReplayReason(err)); rerr != nil {
				if rerr == errACPClientGone {
					return result, nil, rerr
				}
				var pe *pluginError
				if errors.As(rerr, &pe) {
					return result, nil, rerr
				}
				return agyResult{}, nil, rerr
			}
		}
		if !metricWritten && err == nil && result.Status == "SUCCESS" {
			metricWritten = true
			outcome := plan.cacheMetric
			if outcome == "" {
				outcome = "fresh"
			}
			diag := plan.replay
			if (outcome == "full_replay" || outcome == "retry_full_replay") && diag.Reason == "" {
				diag.Reason = "lookup_miss"
			}
			appendACPCacheMetric(cfg.ACPCacheMetricsFile, outcome, result.cacheMetricsUsage, follow, diag)
		}
		if err == nil && conv != nil {
			opts.holdForRepair = nil
			opts.onStreamGrace = nil
			uncommitted := plan.canRepair == nil || plan.canRepair()
			if uncommitted && plan.stagedBytes == 0 && !opts.WebSearch && cfg.EmptyResponseRepairAttempts > 0 {
				result, conv, err = repairACPEmpty(ctx, cfg, opts, result, conv)
			}
			if err == nil && conv != nil && opts.HasTools {
				// An empty continuation has no streamed deltas. Classify its actual
				// response just like the initial turn instead of relying on emittedLen.
				// Mixed prose/tool extraction is opt-in with stream recovery; without it,
				// prose that mentions tool markup stays ordinary text.
				if plan.canRepair != nil && needsMixedClassification(result.Response, opts.recovery != nil) {
					result, conv, err = confirmMixedACP(ctx, cfg, opts, plan, result, conv)
				} else if (uncommitted || lateInspectionEligible(result, opts.recovery != nil)) && cfg.ToolCallRepairAttempts > 0 {
					result, conv, err = repairACPToolCall(ctx, cfg, opts, plan, result, conv)
				}
			}
		}
		// A repair, continuation or replan turn failed retryably before any
		// bytes reached the client: run the normal full-transcript replay.
		if errors.Is(err, errACPRepairReplay) && !replayed && !emitted {
			var violation *structuredTOSError
			canReplay := !result.nativeActivity && !errors.As(err, &violation) && (canRetry == nil || canRetry()) && ctx.Err() == nil
			if opts.recovery != nil && canReplay && !plan.boundedReplay() {
				canReplay = false
			}
			if canReplay && plan.resetOutput != nil && !plan.resetOutput() {
				canReplay = false
			}
			if canReplay {
				if rerr := replayFull(errorReplayReason(err)); rerr != nil {
					if rerr == errACPClientGone {
						return result, nil, rerr
					}
					var pe *pluginError
					if errors.As(rerr, &pe) {
						return result, nil, rerr
					}
					return agyResult{}, nil, rerr
				}
				continue
			}
		}
		break
	}
	if errors.Is(err, errACPRepairReplay) {
		err = stripACPRepairReplay(err)
	}
	if err == nil && opts.recovery != nil && opts.recovery.ctx != nil && opts.recovery.ctx.Err() != nil {
		if conv != nil {
			rememberClosedConv(conv, "error_reset")
			closeConvs([]*acpConv{conv})
		}
		return result, nil, opts.recovery.check()
	}
	if u := result.Usage; cfg.ACPCacheMetricsFile != "" && u.latest != nil {
		log.Printf("cliproxy-antigravity: ACP cumulative usage prompt_tokens=%d cached_tokens=%d output_tokens=%d thinking_tokens=%d latest_prompt_tokens=%d", u.InputTokens, u.CacheReadTokens, u.OutputTokens, u.ThinkingTokens, u.latest.InputTokens)
	}
	return result, conv, handleTOSFailover(cfg.AccountHome, err)
}

func sessionGone(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "session") && (strings.Contains(msg, "not found") || strings.Contains(msg, "unknown") || strings.Contains(msg, "no such"))
}

// runACPOnce runs one turn on reuse's session, or a fresh one. A successful turn leaves the session
// open for the caller to retain; retryable=true only when the resident died under the request.
func runACPOnce(ctx context.Context, cfg pluginConfig, opts agyOptions, blocks []acpPromptBlock, onUpdate func(acpUpdate) error, onPromptStart func(), reuse *acpConv) (agyResult, *acpConv, error, bool) {
	return runACPWithRetention(ctx, cfg, opts, blocks, onUpdate, onPromptStart, reuse, nil)
}

func runACPWithRetention(ctx context.Context, cfg pluginConfig, opts agyOptions, blocks []acpPromptBlock, onUpdate func(acpUpdate) error, onPromptStart func(), reuse *acpConv, plan *acpPlan) (agyResult, *acpConv, error, bool) {
	var c *acpClient
	var sessionID string
	if reuse != nil && reuse.client != nil && reserveACPClient(reuse.client) {
		c, sessionID = reuse.client, reuse.sessionID
		defer func() { c.busy.Add(-1); trimACPAfterWork() }()
	} else if reuse != nil && !resumeEnabled() {
		forgetInFlightSession(reuse.sessionID)
		return agyResult{}, nil, errors.New("resident agy of the reused session exited"), true
	} else if reuse != nil {
		// The worker that held this session is gone. Its cache follows the
		// session ID, so reopen it on the account's current worker.
		var err error
		if opts.recovery != nil && opts.recovery.ctx != nil {
			c, err = acquireACPContext(ctx, cfg)
		} else {
			c, err = acquireACP(cfg)
		}
		if err != nil {
			forgetInFlightSession(reuse.sessionID)
			return agyResult{}, nil, err, false
		}
		defer func() { c.busy.Add(-1); trimACPAfterWork() }()
		sessionID = reuse.sessionID
		info, err := c.resumeSession(ctx, sessionID, resolveSessionWorkdir(cfg.Workdir))
		if err == nil {
			if model := acpModelChoice(opts, info.modelSet()); model != "" {
				_, err = c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model})
			}
		}
		if err != nil {
			log.Printf("cliproxy-antigravity: ACP session resume failed: %v", err)
			c.closeSession(sessionID)
			forgetInFlightSession(sessionID)
			if ctxErr := ctx.Err(); ctxErr != nil {
				if errors.Is(ctxErr, context.Canceled) {
					return agyResult{}, nil, errACPClientGone, false
				}
				return agyResult{}, nil, classifyAgyError(ctxErr, ""), false
			}
			rememberClosedConv(reuse, "session_evicted")
			// Retryable before any output: the caller replays the full transcript.
			return agyResult{}, nil, errors.New("session not found: resume failed"), true
		}
		log.Print("cliproxy-antigravity: resumed dormant ACP session")
		if plan != nil {
			plan.cacheMetric = "resumed_" + plan.cacheMetric
		}
	} else {
		var err error
		if opts.recovery != nil && opts.recovery.ctx != nil {
			c, err = acquireACPContext(ctx, cfg)
		} else {
			c, err = acquireACP(cfg)
		}
		if err != nil {
			return agyResult{}, nil, err, false
		}
		defer func() { c.busy.Add(-1); trimACPAfterWork() }()
		info, err := c.newSession(ctx, resolveSessionWorkdir(cfg.Workdir))
		if err != nil {
			return agyResult{}, nil, c.wrapErr(err), !c.alive()
		}
		sessionID = info.SessionID
		if model := acpModelChoice(opts, info.modelSet()); model != "" {
			if _, err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sessionID, "modelId": model}); err != nil {
				c.closeSession(sessionID)
				var rpcErr *acpRPCError
				if errors.As(err, &rpcErr) && isACPModelRejection(rpcErr) && acpStructuredAccountError(rpcErr) == nil {
					return agyResult{}, nil, pError(errorCodeModelNotFound, "Antigravity model not available: "+model+" ("+rpcErr.Message+")", http.StatusNotFound), false
				}
				return agyResult{}, nil, c.wrapErr(err), !c.alive()
			}
		}
	}

	if err := opts.recovery.check(); err != nil {
		if plan != nil {
			rememberClosedConv(plan.reuse, "error_reset")
		}
		closeConvs([]*acpConv{{client: c, sessionID: sessionID}})
		return agyResult{}, nil, err, false
	}
	sink := c.register(sessionID)
	if opts.recovery != nil && plan != nil && !opts.WebSearch && len(plan.staged) > 0 {
		sink.stagedReads = &acpStagedReads{path: plan.staged[len(plan.staged)-1], pending: make(map[string]acpReadEvent), layout: plan.stagedLayout}
	}
	cfg.ACPFirstResponseTimeout = plan.firstDeadline(cfg, blocks)
	if onPromptStart != nil && cfg.ACPFirstResponseTimeout <= 0 {
		onPromptStart()
	}
	result, err, retryable := runACPTurn(ctx, c, sessionID, sink, blocks, onUpdate, cfg, opts.onStreamGrace)
	result.nativeActivity = result.completion.nativeActivity()
	c.lastDone.Store(time.Now().UnixNano())
	if plan != nil && result.completion.stagedRead {
		plan.stagedRead = true
	}
	if opts.recovery != nil {
		if err != nil && err != errACPCancelConfirmed && err != errACPClientGone {
			opts.recovery.begin(ctx)
		} else if err == nil && opts.recovery.ctx != nil && opts.recovery.ctx.Err() != nil {
			err = opts.recovery.check()
		}
	}
	if err == errACPCancelConfirmed {
		if plan != nil && len(plan.staged) == 0 {
			c.unregister(sessionID)
			plan.retainConv(&acpConv{client: c, sessionID: sessionID}, "", nil, false)
			return result, nil, err, false
		}
		err = errACPClientGone
	}
	if err != nil {
		reason := errorReplayReason(err)
		closed := reuse
		if closed == nil && plan != nil {
			closed = plan.reuse
		}
		if closed != nil {
			rememberClosedConv(closed, reason)
		} else if plan != nil && !plan.fingerprint.empty() {
			rememberClosedConv(&acpConv{fingerprint: plan.fingerprint}, reason)
		}
		if opts.recovery != nil && opts.recovery.ctx != nil && opts.recovery.ctx.Err() != nil {
			closeConvs([]*acpConv{{client: c, sessionID: sessionID}})
		} else {
			forgetInFlightSession(sessionID)
			c.closeSession(sessionID)
		}
		result.ConversationID = sessionID
		return result, nil, err, retryable
	}
	c.unregister(sessionID)
	if opts.holdForRepair != nil {
		opts.holdForRepair(c)
	}
	next := &acpConv{client: c, sessionID: sessionID, lastUsage: result.cacheMetricsUsage, fingerprint: reuseFingerprint(reuse, plan)}
	if reuse != nil {
		// A parked lineage stays parked until a turn succeeds (retainConv clears it).
		next.parked = reuse.parked
	}
	return result, next, nil, false
}

// acpTurnResult converts a completed ACP turn into a plugin result. A leading
// ⚠ error banner is an upstream failure even when the failed turn reports
// usage, so it must never leak to the client as assistant content.
func acpTurnResult(sessionID, text string, usage agyUsage) (agyResult, error) {
	if agyErrorBanner(text) {
		return agyResult{}, classifyAgyError(errors.New(strings.TrimSpace(text)), "")
	}
	return agyResult{
		ConversationID: sessionID,
		Status:         "SUCCESS",
		Response:       text,
		Usage:          usage,
	}, nil
}

// runACPTurn sends one prompt on an open session and streams its reply and thoughts through onUpdate.
func runACPTurn(ctx context.Context, c *acpClient, sessionID string, sink *acpSink, blocks []acpPromptBlock, onUpdate func(acpUpdate) error, cfg pluginConfig, onGrace func() error) (agyResult, error, bool) {
	// Keep the reply registered until the CLI acknowledges cancellation, not just
	// until the downstream context ends. The select below owns the deadline.
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return agyResult{}, errACPClientGone, false
		}
		return agyResult{}, classifyAgyError(context.DeadlineExceeded, ""), false
	}
	rpcCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	written := make(chan struct{})
	done := make(chan acpPromptOutcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- acpPromptOutcome{err: fmt.Errorf("acp prompt panic: %v", r)}
			}
		}()
		raw, err := c.callWithWriteSignal(rpcCtx, "session/prompt", map[string]any{"sessionId": sessionID, "prompt": blocks}, written)
		done <- acpPromptOutcome{raw: raw, err: err}
	}()

	start := time.Now()
	watch := acpProgress{start: start, last: start, idle: cfg.ACPInactivityTimeout, phase: "first response"}
	defer watch.finish(cfg.ACPCacheMetricsFile != "")
	watch.arm(cfg.ACPFirstResponseTimeout)
	// Run the grace callback on the update loop, never concurrently with output or cancellation.
	var grace <-chan time.Time
	if onGrace != nil && cfg.ACPStreamGracePeriod > 0 {
		timer := time.NewTimer(cfg.ACPStreamGracePeriod)
		defer timer.Stop()
		grace = timer.C
	}
	var text strings.Builder
	var completion acpCompletion
	cancelTurn := func() error {
		// Never send cancel ahead of the prompt on a busy worker.
		select {
		case <-written:
		case <-done:
			return errACPClientGone
		case <-time.After(acpCancelGrace):
			return errACPClientGone
		}
		c.notify("session/cancel", map[string]any{"sessionId": sessionID})
		confirmed := waitPrompt(done)
		if confirmed && text.Len() == 0 && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			for _, u := range sink.drain() {
				if u.Kind == "agent_message_chunk" && u.Text != "" {
					return errACPClientGone
				}
			}
			return errACPCancelConfirmed
		}
		return errACPClientGone
	}
	handle := func(items []acpUpdate) error {
		var deliveryErr error
		for _, u := range items {
			completion.observe(u)
			if sink.stagedReads != nil {
				sink.stagedReads.observe(u)
			}
			watch.observe(u)
			if u.Text == "" || (u.Kind != "agent_message_chunk" && u.Kind != "agent_thought_chunk") {
				continue
			}
			if u.Kind == "agent_message_chunk" {
				text.WriteString(u.Text)
			}
			if deliveryErr == nil {
				deliveryErr = onUpdate(u)
			}
		}
		return deliveryErr
	}

	var out acpPromptOutcome
	for {
		select {
		case <-sink.notify:
			if err := handle(sink.drain()); err != nil {
				return agyResult{}, cancelTurn(), false
			}
			continue
		case <-grace:
			grace = nil
			select {
			case out = <-done:
			default:
				if ctx.Err() == nil {
					if err := onGrace(); err != nil {
						return agyResult{}, cancelTurn(), false
					}
				}
				continue
			}
		case <-watch.tick:
			// Prefer already queued progress and a completed RPC over a simultaneous tick.
			previous := watch.last
			if err := handle(sink.drain()); err != nil {
				return agyResult{}, cancelTurn(), false
			}
			if watch.last != previous {
				continue
			}
			select {
			case out = <-done:
			default:
				disconnect := cancelTurn()
				if errors.Is(ctx.Err(), context.Canceled) {
					return agyResult{}, disconnect, false
				}
				c.retireAfterStall()
				log.Printf("cliproxy-antigravity: ACP %s timeout", watch.phase)
				return agyResult{}, pRetryableError("agy_timeout", "Antigravity ACP "+watch.phase+" timeout", http.StatusGatewayTimeout), false
			}
		case out = <-done:
		case <-ctx.Done():
			disconnect := cancelTurn()
			if errors.Is(ctx.Err(), context.Canceled) {
				return agyResult{}, disconnect, false
			}
			return agyResult{}, classifyAgyError(context.DeadlineExceeded, ""), false
		}
		if err := handle(sink.drain()); err != nil {
			return agyResult{}, errACPClientGone, false
		}
		if out.err != nil {
			if ctx.Err() != nil {
				if errors.Is(ctx.Err(), context.Canceled) {
					return agyResult{}, errACPClientGone, false
				}
				return agyResult{}, classifyAgyError(context.DeadlineExceeded, ""), false
			}
			classified := c.classifyErr(out.err)
			var violation *structuredTOSError
			if errors.As(classified, &violation) {
				// Contradictory entitlement or eligibility output is not ToS evidence.
				if message := text.String(); agyLicenseUnavailable(message) || agyAccountNotEligible(message) {
					classified = classifyAgyError(errors.New(strings.TrimSpace(message)), "")
				}
			}
			noteAccountCooldownFromError(c.home, classified)
			return agyResult{}, classified, !c.alive()
		}
		var res struct {
			StopReason string          `json:"stopReason"`
			Usage      json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(out.raw, &res) == nil {
			completion.stop = res.StopReason
		}
		if res.StopReason == "cancelled" {
			return agyResult{}, pRetryableError("agy_cancelled", "Antigravity turn was cancelled", http.StatusBadGateway), false
		}
		if res.StopReason == "refusal" {
			return agyResult{}, pError("agy_refusal", "Antigravity refused the request", http.StatusBadRequest), false
		}
		usage := acpUsageToAgy(res.Usage)
		result, err := acpTurnResult(sessionID, text.String(), usage)
		if err != nil && cfg.ACPRecoveryTimeout > 0 {
			result.Usage = usage
		}
		if reads := sink.stagedReads; reads != nil && completion.calls > 0 && len(reads.pending) == 0 && !completion.unsupportedRequest && completion.permissions == 0 && completion.stop == "end_turn" && reads.complete() {
			completion.stagedReadOnly = true
		}
		if reads := sink.stagedReads; reads != nil && reads.complete() {
			completion.stagedRead = true
		}
		result.completion = completion
		if err == nil && strings.TrimSpace(result.Response) == "" {
			completion.logEmpty()
		}
		if cfg.ACPCacheMetricsFile != "" {
			var metricsUsage acpCacheMetricsUsage
			if json.Unmarshal(res.Usage, &metricsUsage) == nil {
				result.cacheMetricsUsage = &metricsUsage
			}
		}
		noteAccountCooldownFromError(c.home, err)
		return result, err, false
	}
}

type acpPromptOutcome struct {
	raw json.RawMessage
	err error
}

// waitPrompt lets a cancelled turn settle so the session can be closed cleanly.
func waitPrompt(done <-chan acpPromptOutcome) bool {
	select {
	case out := <-done:
		var res struct {
			StopReason string `json:"stopReason"`
		}
		confirmed := out.err == nil && json.Unmarshal(out.raw, &res) == nil && res.StopReason == "cancelled"
		log.Printf("cliproxy-antigravity: ACP cancel confirmed=%t", confirmed)
		return confirmed
	case <-time.After(acpCancelGrace):
		log.Print("cliproxy-antigravity: ACP cancel acknowledgement timed out")
		return false
	}
}
