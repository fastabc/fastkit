package automem

import (
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

const (
	// DefaultContainerGOGC balances CPU overhead and GC responsiveness when a
	// soft GOMEMLIMIT is active inside a container or sandbox.
	DefaultContainerGOGC = 100

	// DefaultContainerRatio sets GOMEMLIMIT to 82% of the container limit
	// (within the recommended 80%–85% window), reserving 18% for OS thread
	// stacks, mmap regions, kernel buffers, and non-Go allocations.
	DefaultContainerRatio = 0.82

	// MinMemoryLimitBytes prevents degenerate GOMEMLIMIT values after reserves.
	MinMemoryLimitBytes int64 = 24 << 20

	// is32BitArch is true when uintptr is 32 bits (e.g. armv5, armv7, mipsle, 386).
	is32BitArch = ^uint(0)>>63 == 0

	// max32BitSoftLimit caps GOMEMLIMIT on 32-bit userland binaries running on
	// 64-bit kernels with >2 GiB physical RAM so the Go heap never exhausts the
	// 32-bit virtual address space.
	max32BitSoftLimit int64 = 1792 << 20
)

// Option customizes AutoTune behavior.
type Option func(*tuneConfig)

// PolicyFunc computes a custom (limitBytes, gogc, reason) from the detected
// Quota, effective container ratio, and off-heap reserve deduction.
type PolicyFunc func(quota Quota, containerRatio float64, offHeapReserveBytes int64) (limitBytes int64, gogc int, reason string)

// ProviderFunc discovers the current process memory Quota.
type ProviderFunc func() Quota

// TuneResult reports the outcome of AutoTune.
type TuneResult struct {
	Applied             bool
	AvailBytes          int64
	EffectiveLimitBytes int64
	GOGC                int
	LimitBytes          int64
	OffHeapReserveBytes int64
	Quota               Quota
	Ratio               float64
	Reason              string
	Source              QuotaSource
	TotalBytes          int64
}

type tuneConfig struct {
	applyRuntime   bool
	containerRatio float64
	defaultGOGC    int
	envPrefix      string
	offHeapReserve int64
	policy         PolicyFunc
	provider       ProviderFunc
	systemRatio    float64
}

// ActiveGOMemLimit returns the currently configured Go runtime soft memory
// limit in bytes, or 0 when unlimited (math.MaxInt64).
func ActiveGOMemLimit() int64 {
	if limit := debug.SetMemoryLimit(-1); limit > 0 && limit < math.MaxInt64 {
		return limit
	}
	return 0
}

// AutoTune detects container (cgroups v1/v2, Windows Job Object) or host RAM
// quotas and configures GOMEMLIMIT and GOGC accordingly unless overridden by
// operator environment variables.
//
// Supported environment overrides:
//   - GOMEMLIMIT: respected as-is when set by operator
//   - GOGC: respected as-is when set by operator
//   - AUTOMEMLIMIT: "off" disables auto-tuning; float (0, 1] overrides ratio
//   - <envPrefix>MEMLIMIT_RATIO: float (0, 1] overrides ratio (default prefix "FASTKIT_")
//   - <envPrefix>OFFHEAP_RESERVE_MB: integer MiB deducted from GOMEMLIMIT
func AutoTune(opts ...Option) TuneResult {
	cfg := tuneConfig{
		applyRuntime:   true,
		containerRatio: DefaultContainerRatio,
		defaultGOGC:    DefaultContainerGOGC,
		envPrefix:      "FASTKIT_",
		provider:       DetectQuota,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	ratio := clampRatio(cfg.containerRatio)
	if envAuto := strings.TrimSpace(os.Getenv("AUTOMEMLIMIT")); envAuto != "" {
		if strings.EqualFold(envAuto, "off") {
			q := cfg.provider()
			return TuneResult{
				AvailBytes:          q.AvailBytes,
				EffectiveLimitBytes: q.LimitBytes,
				Quota:               q,
				Ratio:               ratio,
				Reason:              "disabled via AUTOMEMLIMIT=off",
				Source:              q.Source,
				TotalBytes:          totalFromQuota(q),
			}
		}
		if parsed, ok := parseRatioString(envAuto); ok {
			ratio = parsed
		}
	}
	if cfg.envPrefix != "" {
		if envRatio := strings.TrimSpace(os.Getenv(cfg.envPrefix + "MEMLIMIT_RATIO")); envRatio != "" {
			if parsed, ok := parseRatioString(envRatio); ok {
				ratio = parsed
			}
		}
	}

	reserve := cfg.offHeapReserve
	if cfg.envPrefix != "" {
		if envReserve := strings.TrimSpace(os.Getenv(cfg.envPrefix + "OFFHEAP_RESERVE_MB")); envReserve != "" {
			if mb, err := strconv.ParseInt(envReserve, 10, 64); err == nil && mb >= 0 && mb <= math.MaxInt64>>20 {
				reserve = mb << 20
			}
		}
	}
	if reserve < 0 {
		reserve = 0
	}

	q := cfg.provider()
	totalBytes := totalFromQuota(q)

	var (
		limitBytes int64
		gogc       int
		reason     string
	)
	if cfg.policy != nil {
		limitBytes, gogc, reason = cfg.policy(q, ratio, reserve)
	} else {
		limitBytes, gogc, reason = defaultPolicy(q, ratio, cfg.systemRatio, reserve, cfg.defaultGOGC)
	}

	effectiveQuota := q.LimitBytes
	if effectiveQuota <= 0 && limitBytes > 0 {
		effectiveQuota = limitBytes
	}

	res := TuneResult{
		AvailBytes:          q.AvailBytes,
		EffectiveLimitBytes: effectiveQuota,
		GOGC:                gogc,
		LimitBytes:          limitBytes,
		OffHeapReserveBytes: reserve,
		Quota:               q,
		Ratio:               ratio,
		Reason:              reason,
		Source:              q.Source,
		TotalBytes:          totalBytes,
	}

	if os.Getenv("GOMEMLIMIT") != "" {
		if active := ActiveGOMemLimit(); active > 0 {
			res.LimitBytes = active
			if res.EffectiveLimitBytes <= 0 {
				res.EffectiveLimitBytes = active
			}
		}
		res.Reason = "operator GOMEMLIMIT env set"
		if res.Source == SourceNone {
			res.Source = SourceEnv
		}
		return res
	}

	if cfg.applyRuntime {
		if limitBytes > 0 {
			debug.SetMemoryLimit(limitBytes)
		}
		if gogc > 0 {
			if env := strings.TrimSpace(os.Getenv("GOGC")); env == "" {
				debug.SetGCPercent(gogc)
			} else if n, err := strconv.Atoi(env); err == nil {
				// Operator GOGC wins; report what is actually in effect.
				res.GOGC = n
			}
		}
	}
	res.Applied = cfg.applyRuntime && (limitBytes > 0 || gogc > 0)
	return res
}

// ComputeSoftLimit calculates int64(hardLimit * ratio) - offHeapReserveBytes,
// clamped to [MinMemoryLimitBytes, hardLimit] and respecting 32-bit address-space bounds.
func ComputeSoftLimit(hardLimit int64, ratio float64, offHeapReserveBytes int64) int64 {
	return computeSoftLimitForArch(hardLimit, ratio, offHeapReserveBytes, is32BitArch)
}

// FreeOSMemory forces a garbage collection cycle followed by returning unused
// heap spans back to the OS kernel (MADV_DONTNEED on Linux).
func FreeOSMemory() {
	runtime.GC()
	debug.FreeOSMemory()
}

// WithApplyRuntime controls whether AutoTune mutates process-global GOMEMLIMIT
// and GOGC (defaults to true; set false in dry-run tests).
func WithApplyRuntime(apply bool) Option {
	return func(c *tuneConfig) {
		c.applyRuntime = apply
	}
}

// WithContainerRatio sets the GOMEMLIMIT-to-container-limit ratio (clamped to [0.1, 0.98]).
func WithContainerRatio(ratio float64) Option {
	return func(c *tuneConfig) {
		c.containerRatio = ratio
	}
}

// WithDefaultGOGC sets the default GOGC value applied when GOGC env is unset.
func WithDefaultGOGC(gogc int) Option {
	return func(c *tuneConfig) {
		c.defaultGOGC = gogc
	}
}

// WithEnvPrefix overrides the prefix used for <prefix>MEMLIMIT_RATIO and
// <prefix>OFFHEAP_RESERVE_MB (default "FASTKIT_"; e.g. "APP_" for custom deployments).
func WithEnvPrefix(prefix string) Option {
	return func(c *tuneConfig) {
		c.envPrefix = prefix
	}
}

// WithOffHeapReserve deducts non-Go memory (CGO, mmap, external child processes)
// from the computed GOMEMLIMIT.
func WithOffHeapReserve(bytes int64) Option {
	return func(c *tuneConfig) {
		c.offHeapReserve = bytes
	}
}

// WithPolicy installs a custom PolicyFunc for computing GOMEMLIMIT and GOGC.
func WithPolicy(fn PolicyFunc) Option {
	return func(c *tuneConfig) {
		c.policy = fn
	}
}

// WithProvider overrides how AutoTune detects container/system memory quotas.
func WithProvider(fn ProviderFunc) Option {
	return func(c *tuneConfig) {
		if fn != nil {
			c.provider = fn
		}
	}
}

// WithSystemRatio enables automatic GOMEMLIMIT sizing against bare-host physical
// RAM when no container limit is active (0 disables bare-host fallback in defaultPolicy).
func WithSystemRatio(ratio float64) Option {
	return func(c *tuneConfig) {
		c.systemRatio = ratio
	}
}

func clampRatio(r float64) float64 {
	if r <= 0 || math.IsNaN(r) || math.IsInf(r, 0) {
		return DefaultContainerRatio
	}
	if r < 0.10 {
		return 0.10
	}
	if r > 0.98 {
		return 0.98
	}
	return r
}

func computeSoftLimitForArch(hardLimit int64, ratio float64, offHeapReserveBytes int64, arch32 bool) int64 {
	if hardLimit <= 0 {
		return 0
	}
	r := clampRatio(ratio)
	scaled := int64(float64(hardLimit) * r)
	if offHeapReserveBytes > 0 {
		scaled -= offHeapReserveBytes
	}
	floor := MinMemoryLimitBytes
	if hardLimit < floor {
		floor = hardLimit
	}
	if scaled < floor {
		scaled = floor
	}
	if scaled > hardLimit {
		scaled = hardLimit
	}
	if arch32 && scaled > max32BitSoftLimit {
		scaled = max32BitSoftLimit
	}
	return scaled
}

func defaultPolicy(q Quota, containerRatio, systemRatio float64, reserve int64, defaultGOGC int) (int64, int, string) {
	if q.IsContainer() && q.LimitBytes > 0 {
		limit := ComputeSoftLimit(q.LimitBytes, containerRatio, reserve)
		return limit, defaultGOGC, "auto-tuned from " + string(q.Source)
	}
	if q.Source == SourceSystem && q.LimitBytes > 0 && systemRatio > 0 {
		limit := ComputeSoftLimit(q.LimitBytes, systemRatio, reserve)
		return limit, defaultGOGC, "auto-tuned from system memory"
	}
	if q.LimitBytes <= 0 {
		return 0, defaultGOGC, "quota unavailable on platform"
	}
	return 0, defaultGOGC, "no container limit active"
}

func parseRatioString(s string) (float64, bool) {
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || v <= 0 || v > 1.0 || math.IsNaN(v) {
		return 0, false
	}
	return clampRatio(v), true
}

func totalFromQuota(q Quota) int64 {
	if q.IsContainer() && q.LimitBytes > 0 {
		return q.LimitBytes
	}
	if q.SystemTotalBytes > 0 {
		return q.SystemTotalBytes
	}
	return q.LimitBytes
}
