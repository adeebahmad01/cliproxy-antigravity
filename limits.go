package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Antigravity reports per-account usage limits through the `agy usage` command:
// models are grouped, and every group has a weekly and a five-hour bucket.

type agyLimitBucket struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	Window            string   `json:"window"`
	Disabled          bool     `json:"disabled"`
	RemainingFraction *float64 `json:"remaining_fraction"`
	ResetTime         string   `json:"reset_time"`
}

type agyLimitGroup struct {
	Name        string           `json:"name"`
	Description string           `json:"description"`
	Buckets     []agyLimitBucket `json:"buckets"`
}

type agyLimits struct {
	Description string          `json:"description"`
	Groups      []agyLimitGroup `json:"groups"`
}

type agyUsageCommandOutput struct {
	Status  string `json:"status"`
	Error   string `json:"error"`
	Command *struct {
		Name string    `json:"name"`
		Data agyLimits `json:"data"`
	} `json:"command"`
}

// exhausted reports whether an enabled bucket has no quota left and has not reset yet.
func (b agyLimitBucket) exhausted(now time.Time) bool {
	if b.Disabled || b.RemainingFraction == nil || *b.RemainingFraction != 0 {
		return false
	}
	reset, ok := b.resetAt()
	return ok && reset.After(now)
}

func (b agyLimitBucket) resetAt() (time.Time, bool) {
	if strings.TrimSpace(b.ResetTime) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339, b.ResetTime)
	return t, err == nil
}

func quotaModelSlug(model string) string {
	slug := slugifyModelLabel(model)
	return strings.TrimSuffix(stripEffortSuffix(slug), "-thinking")
}

// Only an explicit, unambiguous usage list establishes shared quota. A model
// sharing a prefix with a listed model may belong to a different group.
func (l *agyLimits) groupForModel(nativeModel string) *agyLimitGroup {
	slug := quotaModelSlug(nativeModel)
	if l == nil || slug == "" || slug == "default" {
		return nil
	}
	var match *agyLimitGroup
	for i := range l.Groups {
		group := &l.Groups[i]
		label, names, ok := strings.Cut(group.Description, ":")
		if !ok || !strings.EqualFold(strings.TrimSpace(label), "Models within this group") {
			continue
		}
		for _, name := range strings.Split(names, ",") {
			if quotaModelSlug(name) != slug {
				continue
			}
			if match != nil {
				return nil
			}
			match = group
			break
		}
	}
	return match
}

func parseAgyUsageOutput(raw []byte) (agyLimits, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return agyLimits{}, fmt.Errorf("empty stdout")
	}
	var out agyUsageCommandOutput
	if err := json.Unmarshal(trimmed, &out); err != nil {
		// Fall back to the last JSON line if agy printed anything before the result.
		lines := bytes.Split(trimmed, []byte("\n"))
		if errLine := json.Unmarshal(bytes.TrimSpace(lines[len(lines)-1]), &out); errLine != nil {
			return agyLimits{}, fmt.Errorf("decode usage output: %w", err)
		}
	}
	if !strings.EqualFold(out.Status, "SUCCESS") {
		return agyLimits{}, fmt.Errorf("usage command ended with status %q: %s", out.Status, out.Error)
	}
	if out.Command == nil || len(out.Command.Data.Groups) == 0 {
		return agyLimits{}, fmt.Errorf("usage command returned no limit groups")
	}
	return out.Command.Data, nil
}

func fetchAgyLimits(cfg pluginConfig) (agyLimits, error) {
	if err := validateBinaryPath(cfg.BinaryPath); err != nil {
		return agyLimits{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	limits, err, unsupported := runAgyUsage(ctx, cfg, false)
	if !unsupported {
		return limits, err
	}
	// Older agy builds only expose the read-only quota command via print mode.
	limits, err, _ = runAgyUsage(ctx, cfg, true)
	return limits, err
}

func runAgyUsage(ctx context.Context, cfg pluginConfig, legacy bool) (agyLimits, error, bool) {
	args := []string{"usage", "--json"}
	if legacy {
		args = []string{"--output-format", "json", "--print-timeout", "30s"}
	}
	cmd := exec.CommandContext(ctx, resolveBinaryPath(cfg.BinaryPath), args...)
	if cfg.Workdir != "" {
		cmd.Dir = cfg.Workdir
	}
	applyAccountEnv(cmd, cfg)
	configureSysProcAttr(cmd)
	if legacy {
		cmd.Stdin = strings.NewReader("/usage\n")
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return agyLimits{}, classifyAgyError(err, stderr.String()), false
	}
	activeProcesses.add(cmd)
	errWait := cmd.Wait()
	activeProcesses.remove(cmd)
	if ctx.Err() != nil {
		return agyLimits{}, fmt.Errorf("agy usage: %w", ctx.Err()), false
	}
	if errWait != nil {
		if challenge := agyQuotaVerificationError(stderr.String() + "\n" + stdout.String()); challenge != nil {
			return agyLimits{}, challenge, false
		}
		return agyLimits{}, classifyAgyError(errWait, stderr.String()), !legacy && unsupportedAgyUsage(stderr.String())
	}
	limits, err := parseAgyUsageOutput(stdout.Bytes())
	if err != nil {
		if challenge := agyQuotaVerificationError(stderr.String() + "\n" + stdout.String()); challenge != nil {
			return agyLimits{}, challenge, false
		}
	}
	return limits, err, false
}

const agyQuotaVerificationCode = "agy_validation_required"

var agyQuotaVerificationMarker = regexp.MustCompile(`(?i)\b(?:VALIDATION_REQUIRED|verify your account to continue|please verify your account in your browser to continue)\b`)
var agyQuotaVerificationCandidate = regexp.MustCompile(`(?i)https://[^\s<>"'\\]+`)

// Detect the challenge only for the usage command. Verification is not a generic
// permission failure, rate limit, or a signal to change an account's state.
func agyQuotaVerificationError(stderr string) error {
	structured, _, text := splitAgyStderr(stderr)
	if !strings.EqualFold(structured.Reason, "VALIDATION_REQUIRED") &&
		!agyQuotaVerificationMarker.MatchString(text) && !agyQuotaVerificationMarker.MatchString(structured.ShortError) {
		return nil
	}
	message := "Verify your account to continue"
	if link := agyQuotaVerificationURL(text + "\n" + structured.ShortError); link != "" {
		message += ": " + link
	}
	return pError(agyQuotaVerificationCode, message, http.StatusForbidden)
}

func agyQuotaVerificationURL(text string) string {
	text = strings.NewReplacer(`\/`, `/`, `\u0026`, `&`).Replace(text)
	for _, candidate := range agyQuotaVerificationCandidate.FindAllString(text, -1) {
		link, err := url.Parse(candidate)
		if err == nil && link.Scheme == "https" && strings.EqualFold(link.Host, "accounts.google.com") &&
			link.User == nil && link.EscapedPath() == "/v3/signin/continue" && link.RawQuery != "" && link.Fragment == "" {
			return link.String()
		}
	}
	return ""
}

func isAgyQuotaVerificationError(err error) bool {
	var pe *pluginError
	return errors.As(err, &pe) && pe.Code == agyQuotaVerificationCode
}

func unsupportedAgyUsage(stderr string) bool {
	for _, line := range strings.Split(strings.ToLower(stderr), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "error:"))
		for _, prefix := range []string{"unexpected argument ", "unknown command ", "unrecognized subcommand "} {
			if argument, ok := strings.CutPrefix(line, prefix); ok && strings.Trim(argument, " \t.\"'`") == "usage" {
				return true
			}
		}
	}
	return false
}

type limitsCache struct {
	sync.Mutex
	limits     *agyLimits
	fetchedAt  time.Time
	binaryPath string
	lastErr    error
	stale      bool
	// invalidated stays set from markAccountLimitsStale until a probe that
	// started afterwards finishes, so enforcement keeps waiting for it.
	invalidated bool
	refreshing  chan struct{}
}

// limitsState holds one cache per account home ("" is the CLIProxyAPI process HOME).
var limitsState = struct {
	sync.Mutex
	byHome map[string]*limitsCache
}{byHome: map[string]*limitsCache{}}

// fetchLimitsFunc is swapped out in tests.
var fetchLimitsFunc = fetchAgyLimits

func limitsRefreshInterval(cfg pluginConfig) time.Duration {
	d, err := time.ParseDuration(cfg.LimitsRefreshInterval)
	if err != nil || d <= 0 {
		return time.Minute
	}
	return d
}

func limitsCacheFor(cfg pluginConfig) *limitsCache {
	limitsState.Lock()
	defer limitsState.Unlock()
	c := limitsState.byHome[cfg.AccountHome]
	if c == nil {
		c = &limitsCache{}
		limitsState.byHome[cfg.AccountHome] = c
	}
	return c
}

func invalidateLimits() {
	limitsState.Lock()
	limitsState.byHome = map[string]*limitsCache{}
	limitsState.Unlock()
}

// peekLimits returns the cached limits without starting a refresh. The accounts
// list uses it so opening the page never spawns an agy process per account.
func peekLimits(cfg pluginConfig) (*agyLimits, time.Time, error) {
	c := limitsCacheFor(cfg)
	c.Lock()
	defer c.Unlock()
	if c.binaryPath != cfg.BinaryPath {
		return nil, time.Time{}, nil
	}
	return c.limits, c.fetchedAt, c.lastErr
}

func (c *limitsCache) needsRefreshLocked(cfg pluginConfig) bool {
	return c.stale || c.binaryPath != cfg.BinaryPath || time.Since(c.fetchedAt) >= limitsRefreshInterval(cfg)
}

// Start one probe for all readers. Consume the stale flag at launch, not
// completion: a generation error during the probe requires another snapshot.
func (c *limitsCache) refreshLocked(cfg pluginConfig) chan struct{} {
	if c.refreshing != nil {
		return c.refreshing
	}
	done := make(chan struct{})
	c.refreshing = done
	c.stale = false
	fetch := fetchLimitsFunc
	go func() {
		limits, err := fetch(cfg)
		c.Lock()
		defer c.Unlock()
		if err == nil {
			c.limits = &limits
		} else if c.binaryPath != cfg.BinaryPath {
			c.limits = nil
		}
		c.binaryPath = cfg.BinaryPath
		c.fetchedAt = time.Now()
		c.lastErr = err
		c.invalidated = c.stale
		c.refreshing = nil
		close(done)
	}()
	return done
}

// Management waits for a probe, headers never wait, and enforcement has one
// time budget even when a concurrent invalidation requires a second probe.
func lookupLimits(cfg pluginConfig, wait time.Duration) (*agyLimits, time.Time, error) {
	c := limitsCacheFor(cfg)
	var timeout <-chan time.Time
	c.Lock()
	defer c.Unlock()
	// Only a cold or invalidated cache is worth blocking for. A snapshot that
	// merely aged past the refresh interval is served while it refreshes.
	if wait > 0 && c.limits != nil && !c.stale && !c.invalidated && c.binaryPath == cfg.BinaryPath {
		wait = 0
	}
refresh:
	for attempts := 0; attempts < 2 && (c.refreshing != nil || c.needsRefreshLocked(cfg)); attempts++ {
		done := c.refreshLocked(cfg)
		if wait == 0 {
			break
		}
		if wait > 0 && timeout == nil {
			timeout = time.After(wait)
		}
		c.Unlock()
		select {
		case <-done:
			c.Lock()
		case <-timeout:
			c.Lock()
			break refresh
		}
	}
	if c.binaryPath != cfg.BinaryPath {
		return nil, time.Time{}, nil
	}
	return c.limits, c.fetchedAt, c.lastErr
}

func currentLimits(cfg pluginConfig) (*agyLimits, time.Time, error) {
	return lookupLimits(cfg, -1)
}

func cachedLimits(cfg pluginConfig) *agyLimits {
	limits, _, _ := lookupLimits(cfg, 0)
	return limits
}

// checkModelLimits rejects a request up front when the model's quota group is known to be exhausted.
func checkModelLimits(cfg pluginConfig, nativeModel string) error {
	if !cfg.LimitsTracking || !cfg.EnforceLimits {
		return nil
	}
	if strings.TrimSpace(nativeModel) == "" {
		return nil
	}
	limits, _, _ := lookupLimits(cfg, 750*time.Millisecond)
	group := limits.groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	now := time.Now()
	for _, b := range group.Buckets {
		if !b.exhausted(now) {
			continue
		}
		msg := fmt.Sprintf("Antigravity %s limit for %s is exhausted", nonEmpty(b.Window, b.ID), group.Name)
		reset, _ := b.resetAt()
		msg += fmt.Sprintf("; resets at %s (in %s)", reset.UTC().Format(time.RFC3339), reset.Sub(now).Round(time.Minute))
		retryAfter := int(math.Ceil(reset.Sub(now).Seconds()))
		err := &pluginError{Code: "agy_quota_exhausted", Message: msg, HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: retryAfter}
		return err
	}
	return nil
}

// limitHeaders describes the quota group of a model as response headers.
func limitHeaders(cfg pluginConfig, nativeModel string) http.Header {
	if !cfg.LimitsTracking {
		return nil
	}
	group := cachedLimits(cfg).groupForModel(nativeModel)
	if group == nil {
		return nil
	}
	h := http.Header{}
	h.Set("X-AGY-Limit-Group", group.Name)
	for _, b := range group.Buckets {
		window := strings.TrimSpace(b.Window)
		if window == "" {
			window = b.ID
		}
		prefix := "X-AGY-Limit-" + http.CanonicalHeaderKey(window)
		switch {
		case b.Disabled:
			h.Set(prefix+"-Remaining", "disabled")
		case b.RemainingFraction != nil:
			h.Set(prefix+"-Remaining", formatPercent(*b.RemainingFraction))
		}
		if reset, ok := b.resetAt(); ok {
			h.Set(prefix+"-Reset", reset.UTC().Format(time.RFC3339))
		}
	}
	return h
}

func formatPercent(fraction float64) string {
	return strconv.FormatFloat(math.Round(fraction*1000)/10, 'f', -1, 64) + "%"
}

func mergeHeaders(dst, src http.Header) {
	for k, values := range src {
		for _, v := range values {
			dst.Add(k, v)
		}
	}
}

const limitsManagementPath = "/agy/limits"

// Management API wire types. The host's structs carry no json tags, so Go field names are the keys.
type managementRegistrationResponse struct {
	Routes    []managementRoute `json:"routes,omitempty"`
	Resources []resourceRoute   `json:"resources,omitempty"`
}

// resourceRoute is a browser page served without management auth, listed in the UI sidebar.
type resourceRoute struct {
	Path        string
	Menu        string
	Description string
}

type managementRoute struct {
	Method      string
	Path        string
	Description string
}

type managementRequest struct {
	Method  string
	Path    string
	Headers http.Header
	Query   map[string][]string
	Body    []byte
}

type managementResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

type limitsReport struct {
	Provider        string          `json:"provider"`
	Tracking        bool            `json:"tracking"`
	FetchedAt       string          `json:"fetched_at,omitempty"`
	Description     string          `json:"description,omitempty"`
	Groups          []agyLimitGroup `json:"groups"`
	Error           string          `json:"error,omitempty"`
	Code            string          `json:"code,omitempty"`
	VerificationURL string          `json:"verification_url,omitempty"`
}

// handleAccountLimits returns the usage limits for one auth file. The accounts
// page calls it only when the user asks for an account's limits, so loading the
// page never probes every account at once.
func handleAccountLimits(cfg pluginConfig, authDir, file string, refresh bool) managementResponse {
	name := filepath.Base(file)
	if name != file || !strings.HasSuffix(strings.ToLower(name), ".json") {
		return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid account file"})
	}
	raw, err := os.ReadFile(filepath.Join(authDir, name))
	if os.IsNotExist(err) {
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "account file not found"})
	}
	if err != nil {
		return jsonManagementResponse(http.StatusInternalServerError, map[string]string{"error": "could not read account file"})
	}
	var meta map[string]any
	if json.Unmarshal(raw, &meta) != nil {
		return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": "invalid account file"})
	}
	if typ, _ := meta["type"].(string); !strings.EqualFold(typ, providerID) {
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "not an antigravity account"})
	}
	accCfg, err := withAccount(cfg, meta)
	if err != nil {
		return jsonManagementResponse(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	report := limitsReport{Provider: providerID, Tracking: cfg.LimitsTracking, Groups: []agyLimitGroup{}}
	if !cfg.LimitsTracking {
		return jsonManagementResponse(http.StatusOK, report)
	}
	home := accCfg.AccountHome
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if !accountSignedIn(home) {
		report.Error = "account is not signed in"
		return jsonManagementResponse(http.StatusOK, report)
	}
	if refresh {
		markAccountLimitsStale(accCfg)
	}
	limits, fetchedAt, limitErr := currentLimits(accCfg)
	if limits != nil {
		report.Description = limits.Description
		report.Groups = limits.Groups
	}
	if !fetchedAt.IsZero() {
		report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
	}
	status := http.StatusOK
	if limitErr != nil {
		report.Error = limitErr.Error()
		if isAgyQuotaVerificationError(limitErr) {
			report.Code = agyQuotaVerificationCode
			report.VerificationURL = agyQuotaVerificationURL(report.Error)
			report.Error = "Verify your account to continue."
			report.Groups = []agyLimitGroup{}
			report.FetchedAt = ""
			report.Description = ""
		} else if limits == nil {
			status = http.StatusBadGateway
		}
	}
	resp := jsonManagementResponse(status, report)
	resp.Headers.Set("Cache-Control", "no-store")
	return resp
}
func handleManagement(req managementRequest) managementResponse {
	path := strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(req.Path), "/v0/management"), "/")
	// Resource pages are served without management auth: only the static page lives there.
	if page, ok := strings.CutPrefix(path, "/v0/resource/plugins/"+pluginID); ok {
		if page != accountsResourcePath {
			return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cliproxy-antigravity resource"})
		}
		return accountsPageResponse()
	}
	if method := strings.ToUpper(strings.TrimSpace(req.Method)); method != "" && method != http.MethodGet {
		return jsonManagementResponse(http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
	refresh := false
	if v := firstQueryValue(req.Query, "refresh"); v != "" && v != "0" && !strings.EqualFold(v, "false") {
		refresh = true
	}

	switch path {
	case limitsManagementPath:
		if files := req.Query["file"]; len(files) > 0 && files[0] != "" {
			file := files[0]
			return handleAccountLimits(currentConfig(), currentAuthDir(), file, refresh)
		}
	case accountsManagementPath:
		eager := false
		if v := firstQueryValue(req.Query, "limits"); v != "" && v != "0" && !strings.EqualFold(v, "false") {
			eager = true
		}
		resp := jsonManagementResponse(http.StatusOK, listAccounts(currentConfig(), currentAuthDir(), refresh, eager))
		resp.Headers.Set("Cache-Control", "no-store")
		return resp
	default:
		return jsonManagementResponse(http.StatusNotFound, map[string]string{"error": "unknown cliproxy-antigravity management route"})
	}

	cfg := currentConfig()
	report := limitsReport{Provider: providerID, Tracking: cfg.LimitsTracking, Groups: []agyLimitGroup{}}
	if !cfg.LimitsTracking {
		return jsonManagementResponse(http.StatusOK, report)
	}
	if refresh {
		markAccountLimitsStale(cfg)
	}
	limits, fetchedAt, err := currentLimits(cfg)
	if limits != nil {
		report.Description = limits.Description
		report.Groups = limits.Groups
	}
	if !fetchedAt.IsZero() {
		report.FetchedAt = fetchedAt.UTC().Format(time.RFC3339)
	}
	status := http.StatusOK
	if err != nil {
		report.Error = err.Error()
		if isAgyQuotaVerificationError(err) {
			report.Code = agyQuotaVerificationCode
			report.VerificationURL = agyQuotaVerificationURL(report.Error)
			report.Error = "Verify your account to continue."
			report.Groups = []agyLimitGroup{}
			report.FetchedAt = ""
			report.Description = ""
		} else if limits == nil {
			status = http.StatusBadGateway
		}
	}
	return jsonManagementResponse(status, report)
}

func firstQueryValue(query map[string][]string, key string) string {
	if values := query[key]; len(values) > 0 {
		return strings.TrimSpace(values[0])
	}
	return ""
}

func jsonManagementResponse(status int, body any) managementResponse {
	raw, _ := json.Marshal(body)
	return managementResponse{
		StatusCode: status,
		Headers:    http.Header{"Content-Type": []string{"application/json"}},
		Body:       raw,
	}
}

// Quota provider wire types (CLIProxyAPI's pluginapi.Quota* structs).
type quotaDescribeResponse struct {
	SupportedProviders []string `json:"supported_providers,omitempty"`
	DisplayName        string   `json:"display_name,omitempty"`
	SupportsReset      bool     `json:"supports_reset,omitempty"`
}

// quotaFetchRequest is the subset of pluginapi.QuotaFetchRequest needed to pick the account.
type quotaFetchRequest struct {
	Metadata map[string]any `json:"metadata,omitempty"`
}

type quotaFetchResponse struct {
	Groups []quotaGroup `json:"groups,omitempty"`
}

type quotaGroup struct {
	DisplayName string        `json:"displayName,omitempty"`
	Buckets     []quotaBucket `json:"buckets,omitempty"`
}

type quotaBucket struct {
	Window            string  `json:"window,omitempty"`
	RemainingFraction float64 `json:"remainingFraction"`
	ResetTime         string  `json:"resetTime,omitempty"`
	Description       string  `json:"description,omitempty"`
}

type quotaResetResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
}

func quotaFetchFromLimits(limits *agyLimits) quotaFetchResponse {
	var out quotaFetchResponse
	for _, g := range limits.Groups {
		group := quotaGroup{DisplayName: g.Name}
		for _, b := range g.Buckets {
			remaining := 1.0
			if b.RemainingFraction != nil && !b.Disabled {
				remaining = *b.RemainingFraction
			}
			group.Buckets = append(group.Buckets, quotaBucket{
				Window:            nonEmpty(b.Window, b.ID),
				RemainingFraction: remaining,
				ResetTime:         b.ResetTime,
				Description:       nonEmpty(b.Description, b.Name),
			})
		}
		out.Groups = append(out.Groups, group)
	}
	return out
}
