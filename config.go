package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

type pluginConfig struct {
	BinaryPath                 string
	Workdir                    string
	PrintTimeout               string
	DangerouslySkipPermissions bool
	Sandbox                    bool
	// DenyNativeTools passes print-mode agy a --settings deny list for its
	// side-effecting native tools when permissions are not skipped.
	DenyNativeTools           bool
	DefaultReasoningEffort    string
	LimitsTracking            bool
	LimitsRefreshInterval     string
	EnforceLimits             bool
	AutoDisableTOS            bool
	AutoDisableInvalidLicense bool
	ModelAPIMaxRetries        int
	ModelAPIMaxRetriesSet     bool
	AccountsDir               string
	// MaxPromptBytes, when > 0, applies MaxPromptAction ("stage", "error" or "trim") to
	// requests larger than this many bytes. Defaults to 150000 (below agy's ~190-198 KB
	// inline prompt truncation cliff); set to 0 to disable.
	MaxPromptBytes              int
	MaxPromptAction             string
	ACPReferenceRepeatedResults bool
	ACPRepairJSXSpaces          bool
	ACPRepairParameterTags      bool
	ACPHybridStaging            bool
	StreamKeepaliveInterval     string
	ACPDeferStreamStart         bool
	Mode                        string
	ACPStreamGracePeriod        time.Duration
	ACPRecoveryTimeout          time.Duration
	ACPFirstResponseTimeout     time.Duration
	ACPSmallPromptTimeout       time.Duration
	ACPInactivityTimeout        time.Duration
	// ACPMaxWorkers caps resident processes; zero leaves the pool uncapped.
	ACPMaxWorkers               int
	ToolCallRepairAttempts      int
	ToolCallRepairMaxExtended   int
	EmptyResponseRepairAttempts int
	ConvDebugFile               string
	ACPCacheMetricsFile         string
	ACPSessionIndexFile         string
	StripClientMetadata         bool
	// ACPSessionIdleTTL keeps an idle mode: acp session of a request that declared tools
	// (an agent loop) for this long; ACPOneShotSessionTTL applies to tool-less turns, which
	// are usually single prompts. ACPSessionCacheSize caps the stored sessions.
	ACPSessionIdleTTL    time.Duration
	ACPOneShotSessionTTL time.Duration
	ACPSessionCacheSize  int
	// ImageGenerationEnabled opts in to OpenAI-compatible image generation via nano-banana.
	ImageGenerationEnabled bool
	// ImageMaxConcurrency caps concurrent image generation requests (default 2, range 1..16).
	ImageMaxConcurrency int
	// ImageCoordinatorModel optionally selects the agy model that invokes the
	// built-in image-generator subagent; empty auto-selects a lightweight model.
	ImageCoordinatorModel string
	// AccountHome is the HOME given to agy for the account selected by CLIProxyAPI.
	// It comes from the "home" field of the agy auth file, never from the plugin YAML.
	AccountHome string
}

func defaultConfig() pluginConfig {
	return pluginConfig{
		BinaryPath:                  "agy",
		ToolCallRepairAttempts:      2,
		ToolCallRepairMaxExtended:   1,
		EmptyResponseRepairAttempts: 1,
		PrintTimeout:                "30m",
		LimitsTracking:              true,
		LimitsRefreshInterval:       "1m",

		MaxPromptBytes:          defaultMaxPromptBytes,
		MaxPromptAction:         promptActionStage,
		StreamKeepaliveInterval: defaultStreamKeepalive,
		Mode:                    modePrint,
		ACPSessionIdleTTL:       defaultACPSessionIdleTTL,
		ACPOneShotSessionTTL:    defaultACPSessionIdleTTL,
		ACPSessionCacheSize:     defaultACPSessionCacheSize,
		ImageMaxConcurrency:     defaultImageMaxConcurrency,
	}
}

const (
	modeACP                = "acp"
	modePrint              = "print"
	promptActionStage      = "stage"
	promptActionError      = "error"
	promptActionTrim       = "trim"
	defaultMaxPromptBytes  = 150000
	defaultStreamKeepalive = "15s"
	minStreamKeepalive     = 2 * time.Second
	// The previous fixed ACP session reuse values, kept as defaults.
	defaultACPSessionIdleTTL   = 30 * time.Minute
	defaultACPSessionCacheSize = 256
	minACPSessionTTL           = 10 * time.Second
	maxACPSessionTTL           = 168 * time.Hour
	minACPSessionCacheSize     = 16
	maxACPSessionCacheSize     = 10000
	defaultImageMaxConcurrency = 2
	minImageMaxConcurrency     = 1
	maxImageMaxConcurrency     = 16
)

// acpSettingsChanged reports a change that running resident agy processes cannot pick up.
func acpSettingsChanged(a, b pluginConfig) bool {
	return a.Mode != b.Mode || a.BinaryPath != b.BinaryPath || a.Workdir != b.Workdir ||
		a.Sandbox != b.Sandbox || a.DangerouslySkipPermissions != b.DangerouslySkipPermissions ||
		a.ModelAPIMaxRetries != b.ModelAPIMaxRetries || a.ModelAPIMaxRetriesSet != b.ModelAPIMaxRetriesSet
}

var configState = struct {
	sync.RWMutex
	value pluginConfig
}{value: defaultConfig()}

func setConfig(cfg pluginConfig) {
	configState.Lock()
	old := configState.value
	configState.value = cfg
	var detached []*acpClient
	if acpSettingsChanged(old, cfg) {
		detached = detachACPGeneration()
	}
	configState.Unlock()
	if len(detached) > 0 {
		closeDetachedACP(detached)
	}
	setConvCacheSize(cfg.ACPSessionCacheSize)
	setConvIndex(cfg.ACPSessionIndexFile)
	invalidateModels()
	invalidateLimits()
	// A lowered acp_max_workers applies without waiting for the next turn.
	trimACPAfterWork()
}

func currentConfig() pluginConfig {
	configState.RLock()
	defer configState.RUnlock()
	return configState.value
}

// withAccount returns cfg bound to the account described by an agy auth record's metadata.
// Records without a "home" field use the HOME of the CLIProxyAPI process.
func withAccount(cfg pluginConfig, authMetadata map[string]any) (pluginConfig, error) {
	raw, _ := authMetadata["home"].(string)
	if strings.TrimSpace(raw) == "" {
		return cfg, nil
	}
	home, err := validateWorkdir(raw)
	if err != nil {
		return cfg, pRetryableError("agy_account_home_invalid", "invalid agy account home "+strconv.Quote(raw)+": "+err.Error(), http.StatusServiceUnavailable)
	}
	if stat, err := os.Stat(home); err != nil || !stat.IsDir() {
		return cfg, pRetryableError("agy_account_home_missing", "agy account home does not exist: "+home, http.StatusServiceUnavailable)
	}
	cfg.AccountHome = home
	return cfg, nil
}

// applyAccountEnv configures the agy child process environment: the account
// home (where agy keeps its login and sessions) and the model API retry budget.
// Setting the retry budget from the plugin avoids relying on server-wide env
// configuration and lets exhausted capacity fail over to another account quickly.
func applyAccountEnv(cmd *exec.Cmd, cfg pluginConfig) {
	if cfg.AccountHome == "" && !cfg.ModelAPIMaxRetriesSet {
		return
	}
	// Later duplicates win, so these override the inherited values.
	env := os.Environ()
	if cfg.ModelAPIMaxRetriesSet {
		env = append(env, "AGY_CLI_MODEL_API_MAX_RETRIES="+strconv.Itoa(cfg.ModelAPIMaxRetries))
	}
	if cfg.AccountHome != "" {
		env = append(env, "HOME="+cfg.AccountHome, "USERPROFILE="+cfg.AccountHome)
		if runtime.GOOS == "linux" {
			// Isolate per-account homes from the user's shared D-Bus/Secret Service keyring
			// so agy stores and reads tokens from HOME/.gemini/antigravity-cli/.
			env = append(env, "DBUS_SESSION_BUS_ADDRESS=/dev/null", "SSH_CONNECTION=127.0.0.1 1 127.0.0.1 22")
		}
	}
	cmd.Env = env
}

func isExecutableFile(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || stat.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return stat.Mode().Perm()&0111 != 0
}

// binarySearchDirectories is swapped in tests so real local agy installations are never probed.
var binarySearchDirectories = getBinarySearchDirectories

func getBinarySearchDirectories() []string {
	var dirs []string
	home, _ := os.UserHomeDir()

	if home != "" {
		dirs = append(dirs,
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, "bin"),
			filepath.Join(home, ".gemini", "antigravity-cli"),
			filepath.Join(home, ".gemini", "antigravity-cli", "bin"),
			filepath.Join(home, ".gemini", "bin"),
			filepath.Join(home, ".antigravity", "bin"),
			filepath.Join(home, ".antigravity"),
			filepath.Join(home, "Applications", "Antigravity.app", "Contents", "MacOS"),
			filepath.Join(home, "Library", "Application Support", "Antigravity", "bin"),
			filepath.Join(home, "Library", "Application Support", "antigravity-cli"),
			filepath.Join(home, ".cargo", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
			filepath.Join(home, ".yarn", "bin"),
			filepath.Join(home, ".nix-profile", "bin"),
			filepath.Join(home, "go", "bin"),
		)
		if runtime.GOOS == "windows" {
			dirs = append(dirs,
				filepath.Join(home, "AppData", "Local", "Programs", "Antigravity"),
				filepath.Join(home, "AppData", "Local", "Programs", "antigravity-cli"),
				filepath.Join(home, "AppData", "Local", "Microsoft", "WinGet", "Links"),
				filepath.Join(home, "scoop", "shims"),
			)
		}
	}

	// Standard system paths across macOS, Linux, and Unix
	dirs = append(dirs,
		"/opt/homebrew/bin",
		"/opt/homebrew/sbin",
		"/usr/local/bin",
		"/usr/local/sbin",
		"/usr/bin",
		"/bin",
		"/usr/sbin",
		"/sbin",
		"/opt/local/bin",
		"/opt/local/sbin",
		"/nix/var/nix/profiles/default/bin",
		"/var/lib/snapd/snap/bin",
		"/snap/bin",
		"/Applications/Antigravity.app/Contents/MacOS",
	)

	// Windows system paths
	if runtime.GOOS == "windows" {
		if pf := os.Getenv("ProgramFiles"); pf != "" {
			dirs = append(dirs, filepath.Join(pf, "Antigravity"), filepath.Join(pf, "antigravity-cli"))
		}
		if pfx86 := os.Getenv("ProgramFiles(x86)"); pfx86 != "" {
			dirs = append(dirs, filepath.Join(pfx86, "Antigravity"), filepath.Join(pfx86, "antigravity-cli"))
		}
		if pd := os.Getenv("ProgramData"); pd != "" {
			dirs = append(dirs, filepath.Join(pd, "chocolatey", "bin"))
		}
		if la := os.Getenv("LOCALAPPDATA"); la != "" {
			dirs = append(dirs,
				filepath.Join(la, "Programs", "Antigravity"),
				filepath.Join(la, "Microsoft", "WinGet", "Links"),
			)
		}
	}

	return dirs
}

func resolveBinaryPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		trimmed = "agy"
	}
	expanded := expandHome(trimmed)

	// If explicit path with directory separators was provided:
	if strings.ContainsAny(expanded, `/\`) {
		if isExecutableFile(expanded) {
			return expanded
		}
		if lp, err := exec.LookPath(expanded); err == nil {
			return lp
		}
		return expanded
	}

	// Try in current process PATH first
	if lp, err := exec.LookPath(expanded); err == nil {
		return lp
	}

	// Not in PATH, search comprehensive candidate locations
	baseNames := []string{expanded}
	if expanded == "agy" {
		baseNames = append(baseNames, "antigravity")
	} else if expanded == "antigravity" {
		baseNames = append(baseNames, "agy")
	}

	if runtime.GOOS == "windows" {
		var winNames []string
		for _, name := range baseNames {
			winNames = append(winNames, name)
			if !strings.HasSuffix(strings.ToLower(name), ".exe") {
				winNames = append(winNames, name+".exe", name+".cmd", name+".bat")
			}
		}
		baseNames = winNames
	}

	for _, dir := range binarySearchDirectories() {
		for _, name := range baseNames {
			target := filepath.Join(dir, name)
			if isExecutableFile(target) {
				return target
			}
		}
	}

	return expanded
}

func validateBinaryPath(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return fmt.Errorf("binary_path cannot be empty")
	}
	if strings.ContainsAny(trimmed, ";|&$`\n\r<>") {
		return fmt.Errorf("security violation: binary_path contains illegal shell metacharacters: %q", path)
	}

	expanded := expandHome(trimmed)
	base := strings.ToLower(filepath.Base(strings.ReplaceAll(expanded, "\\", "/")))
	base = strings.TrimSuffix(base, ".exe")
	base = strings.TrimSuffix(base, ".cmd")
	base = strings.TrimSuffix(base, ".bat")
	if base != "agy" && base != "antigravity" {
		return fmt.Errorf("security policy violation: binary_path must be an 'agy' or 'antigravity' executable, got %q", filepath.Base(trimmed))
	}
	return nil
}

func validateWorkdir(dir string) (string, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return "", nil
	}
	expanded := expandHome(trimmed)
	clean := filepath.Clean(expanded)
	abs, err := filepath.Abs(clean)
	if err != nil {
		return "", fmt.Errorf("invalid workdir path: %w", err)
	}
	if stat, err := os.Stat(abs); err == nil {
		if !stat.IsDir() {
			return "", fmt.Errorf("workdir is not a directory: %s", abs)
		}
	}
	return abs, nil
}

func parsePluginConfig(raw []byte) (pluginConfig, error) {
	cfg := defaultConfig()
	if len(raw) == 0 {
		return cfg, nil
	}

	for lineNo, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(stripYAMLComment(line))
		if line == "" || strings.HasPrefix(line, "---") {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx < 0 {
			continue
		}
		key := normalizeConfigKey(strings.TrimSpace(line[:idx]))
		value := strings.TrimSpace(line[idx+1:])
		if value == "" { // nested mapping such as store:
			continue
		}
		value = unquoteYAMLScalar(value)
		if value == "" || value == "~" || value == "null" { // management clients may save empty fields; keep the default
			continue
		}

		switch key {
		case "binary_path":
			if value != "" {
				if err := validateBinaryPath(value); err != nil {
					return pluginConfig{}, fmt.Errorf("line %d: %w", lineNo+1, err)
				}
				cfg.BinaryPath = expandHome(value)
			}
		case "workdir":
			cleaned, err := validateWorkdir(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: %w", lineNo+1, err)
			}
			cfg.Workdir = cleaned
		case "acp_recovery_timeout", "acp_stream_grace_period", "acp_first_response_timeout", "acp_inactivity_timeout", "acp_small_prompt_timeout":
			d, err := time.ParseDuration(value)
			if err != nil || d < 0 {
				return pluginConfig{}, fmt.Errorf("line %d: %s must be a non-negative duration", lineNo+1, key)
			}
			if key == "acp_recovery_timeout" {
				cfg.ACPRecoveryTimeout = d
			} else if key == "acp_stream_grace_period" {
				cfg.ACPStreamGracePeriod = d
			} else if key == "acp_small_prompt_timeout" {
				cfg.ACPSmallPromptTimeout = d
			} else if key == "acp_first_response_timeout" {
				cfg.ACPFirstResponseTimeout = d
			} else {
				cfg.ACPInactivityTimeout = d
			}
		case "print_timeout":
			if value == "" {
				continue
			}
			if _, err := time.ParseDuration(value); err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid print_timeout %q: %w", lineNo+1, value, err)
			}
			cfg.PrintTimeout = value
		case "dangerously_skip_permissions":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: dangerously_skip_permissions must be true or false", lineNo+1)
			}
			cfg.DangerouslySkipPermissions = parsed
		case "sandbox":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: sandbox must be true or false", lineNo+1)
			}
			cfg.Sandbox = parsed
		case "deny_native_tools":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: deny_native_tools must be true or false", lineNo+1)
			}
			cfg.DenyNativeTools = parsed
		case "reasoning_effort", "effort":
			effort := normalizeEffort(value)
			if effort == "" {
				return pluginConfig{}, fmt.Errorf("line %d: invalid reasoning_effort %q: must be low, medium, high, xhigh, or max", lineNo+1, value)
			}
			cfg.DefaultReasoningEffort = effort
		case "limits_tracking":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: limits_tracking must be true or false", lineNo+1)
			}
			cfg.LimitsTracking = parsed
		case "limits_refresh_interval":
			d, err := time.ParseDuration(value)
			if err != nil || d < 10*time.Second {
				return pluginConfig{}, fmt.Errorf("line %d: invalid limits_refresh_interval %q: must be a duration of at least 10s", lineNo+1, value)
			}
			cfg.LimitsRefreshInterval = value
		case "enforce_limits":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: enforce_limits must be true or false", lineNo+1)
			}
			cfg.EnforceLimits = parsed
		case "auto_disable_tos":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: auto_disable_tos must be true or false", lineNo+1)
			}
			cfg.AutoDisableTOS = parsed
		case "auto_disable_invalid_license":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: auto_disable_invalid_license must be true or false", lineNo+1)
			}
			cfg.AutoDisableInvalidLicense = parsed
		case "model_api_max_retries":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 {
				return pluginConfig{}, fmt.Errorf("line %d: model_api_max_retries must be a non-negative integer", lineNo+1)
			}
			cfg.ModelAPIMaxRetries = parsed
			cfg.ModelAPIMaxRetriesSet = true
		case "max_prompt_bytes":
			parsed, err := strconv.Atoi(value)
			if err != nil || (parsed != 0 && parsed < 16*1024) {
				return pluginConfig{}, fmt.Errorf("line %d: invalid max_prompt_bytes %q: must be 0 (disabled) or an integer >= 16384", lineNo+1, value)
			}
			cfg.MaxPromptBytes = parsed
		case "max_prompt_action":
			action := strings.ToLower(value)
			if action != promptActionStage && action != promptActionError && action != promptActionTrim {
				return pluginConfig{}, fmt.Errorf("line %d: max_prompt_action must be stage, error or trim", lineNo+1)
			}
			cfg.MaxPromptAction = action
		case "stream_keepalive_interval":
			d, err := time.ParseDuration(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: %w", lineNo+1, value, err)
			}
			if d == 0 {
				cfg.StreamKeepaliveInterval = ""
			} else if d < minStreamKeepalive {
				return pluginConfig{}, fmt.Errorf("line %d: invalid stream_keepalive_interval %q: must be at least 2s (or 0s to disable)", lineNo+1, value)
			} else {
				cfg.StreamKeepaliveInterval = value
			}
		case "mode":
			mode := strings.ToLower(value)
			if mode != modeACP && mode != modePrint {
				return pluginConfig{}, fmt.Errorf("line %d: mode must be acp or print", lineNo+1)
			}
			cfg.Mode = mode
		case "acp_defer_stream_start":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: acp_defer_stream_start must be true or false", lineNo+1)
			}
			cfg.ACPDeferStreamStart = parsed
		case "tool_call_repair_attempts", "empty_response_repair_attempts":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 || parsed > 5 {
				return pluginConfig{}, fmt.Errorf("line %d: %s must be an integer from 0 to 5", lineNo+1, key)
			}
			if key == "empty_response_repair_attempts" {
				cfg.EmptyResponseRepairAttempts = parsed
			} else {
				cfg.ToolCallRepairAttempts = parsed
			}
		case "tool_call_repair_max_extended":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 || parsed > 10 {
				return pluginConfig{}, fmt.Errorf("line %d: tool_call_repair_max_extended must be an integer from 0 to 10", lineNo+1)
			}
			cfg.ToolCallRepairMaxExtended = parsed
		case "acp_max_workers":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < 0 {
				return pluginConfig{}, fmt.Errorf("line %d: acp_max_workers must be a non-negative integer (0 = unlimited)", lineNo+1)
			}
			cfg.ACPMaxWorkers = parsed
		case "conv_debug_file":
			cfg.ConvDebugFile = expandHome(value)
		case "acp_cache_metrics_file":
			cfg.ACPCacheMetricsFile = expandHome(value)
		case "acp_session_index_file":
			cfg.ACPSessionIndexFile = expandHome(value)
		case "acp_repair_jsx_spaces":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: acp_repair_jsx_spaces must be true or false", lineNo+1)
			}
			cfg.ACPRepairJSXSpaces = parsed
		case "acp_repair_parameter_tags":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: acp_repair_parameter_tags must be true or false", lineNo+1)
			}
			cfg.ACPRepairParameterTags = parsed
		case "acp_reference_repeated_results":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: acp_reference_repeated_results must be true or false", lineNo+1)
			}
			cfg.ACPReferenceRepeatedResults = parsed
		case "acp_hybrid_staging":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: acp_hybrid_staging must be true or false", lineNo+1)
			}
			cfg.ACPHybridStaging = parsed
		case "strip_client_metadata":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: strip_client_metadata must be true or false", lineNo+1)
			}
			cfg.StripClientMetadata = parsed
		case "acp_session_idle_ttl", "acp_oneshot_session_ttl":
			d, err := time.ParseDuration(value)
			if err != nil || d < minACPSessionTTL || d > maxACPSessionTTL {
				return pluginConfig{}, fmt.Errorf("line %d: invalid %s %q: must be a duration from 10s to 168h", lineNo+1, key, value)
			}
			if key == "acp_session_idle_ttl" {
				cfg.ACPSessionIdleTTL = d
			} else {
				cfg.ACPOneShotSessionTTL = d
			}
		case "acp_session_cache_size":
			parsed, err := strconv.Atoi(value)
			if err != nil || parsed < minACPSessionCacheSize || parsed > maxACPSessionCacheSize {
				return pluginConfig{}, fmt.Errorf("line %d: invalid acp_session_cache_size %q: must be an integer from 16 to 10000", lineNo+1, value)
			}
			cfg.ACPSessionCacheSize = parsed
		case "accounts_dir":
			cleaned, err := validateWorkdir(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: invalid accounts_dir: %w", lineNo+1, err)
			}
			cfg.AccountsDir = cleaned
		case "image_generation_enabled":
			parsed, err := strconv.ParseBool(value)
			if err != nil {
				return pluginConfig{}, fmt.Errorf("line %d: image_generation_enabled must be true or false", lineNo+1)
			}
			cfg.ImageGenerationEnabled = parsed
		case "image_max_concurrency":
			parsed, err := strconv.Atoi(value)
			if err != nil || (parsed != 0 && (parsed < minImageMaxConcurrency || parsed > maxImageMaxConcurrency)) {
				return pluginConfig{}, fmt.Errorf("line %d: invalid image_max_concurrency %q: must be 0 (default %d) or an integer from %d to %d", lineNo+1, value, defaultImageMaxConcurrency, minImageMaxConcurrency, maxImageMaxConcurrency)
			}
			if parsed == 0 {
				cfg.ImageMaxConcurrency = defaultImageMaxConcurrency
			} else {
				cfg.ImageMaxConcurrency = parsed
			}
		case "image_coordinator_model":
			cfg.ImageCoordinatorModel = strings.TrimSpace(value)
		}
	}

	if err := validateBinaryPath(cfg.BinaryPath); err != nil {
		return pluginConfig{}, err
	}
	return cfg, nil
}

// streamKeepaliveOverride lets unit tests exercise keepalive ticks quickly.
var streamKeepaliveOverride time.Duration

func streamKeepaliveInterval(cfg pluginConfig) time.Duration {
	if streamKeepaliveOverride > 0 {
		return streamKeepaliveOverride
	}
	if strings.TrimSpace(cfg.StreamKeepaliveInterval) == "" {
		return 0
	}
	d, err := time.ParseDuration(cfg.StreamKeepaliveInterval)
	if err != nil || d < minStreamKeepalive {
		return 0
	}
	return d
}

func normalizeConfigKey(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.ReplaceAll(s, "-", "_")
	return s
}

func stripYAMLComment(line string) string {
	var quote rune
	escaped := false
	for i, r := range line {
		if escaped {
			escaped = false
			continue
		}
		if quote == '"' && r == '\\' {
			escaped = true
			continue
		}
		if r == '\'' || r == '"' {
			if quote == 0 {
				quote = r
			} else if quote == r {
				quote = 0
			}
			continue
		}
		if r == '#' && quote == 0 {
			return line[:i]
		}
	}
	return line
}

func unquoteYAMLScalar(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 {
		if v[0] == '\'' && v[len(v)-1] == '\'' {
			return strings.ReplaceAll(v[1:len(v)-1], "''", "'")
		}
		if v[0] == '"' && v[len(v)-1] == '"' {
			if unquoted, err := strconv.Unquote(v); err == nil {
				return unquoted
			}
		}
	}
	return v
}
