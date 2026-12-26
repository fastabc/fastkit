package automem

import (
	"context"
	"io"
	"runtime/metrics"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// DefaultCooldown bounds how frequently FreeOSMemory can run under sustained danger.
	DefaultCooldown = 30 * time.Second

	// DefaultDangerPct (>85%) triggers entry fast-fail and cooled-down OS memory release.
	DefaultDangerPct = 85

	// DefaultHeapDumpCooldown prevents repeated heap dumps during a single spike.
	DefaultHeapDumpCooldown = 5 * time.Minute

	// DefaultHeapDumpMaxFiles bounds retained heap-*.pb.gz files on persistent storage.
	DefaultHeapDumpMaxFiles = 3

	// DefaultHeapDumpPct (80%) captures an atomic heap profile before OOM SIGKILL.
	DefaultHeapDumpPct = 80

	// DefaultHysteresisPct (5%) prevents state oscillation at threshold boundaries
	// (e.g. Danger enters >85% and exits <=80%; Warning enters >=70% and exits <65%).
	DefaultHysteresisPct = 5

	// DefaultDangerReliefRepeat bounds how frequently relief hooks re-run while staying at StateDanger.
	DefaultDangerReliefRepeat = 15 * time.Second

	// DefaultMonitorInterval is the default background watermark sampling cadence.
	DefaultMonitorInterval = 5 * time.Second

	// DefaultWarningPct (70%–85%) pauses non-core background tasks and trims caches.
	DefaultWarningPct = 70

	// DefaultWarningReliefRepeat bounds how frequently relief hooks re-run while staying at StateWarning.
	DefaultWarningReliefRepeat = 60 * time.Second
)

// State represents the three-tier memory watermark status.
type State int32

const (
	// StateNormal (< 70%) keeps regular business processing and cache sizing.
	StateNormal State = 0

	// StateWarning (70%–85%) pauses non-core background tasks and evicts caches.
	StateWarning State = 1

	// StateDanger (> 85%) activates entry fast-fail and emergency cache/OS reclamation.
	StateDanger State = 2
)

// String returns the human-readable watermark state name.
func (s State) String() string {
	switch s {
	case StateWarning:
		return "warning"
	case StateDanger:
		return "danger"
	default:
		return "normal"
	}
}

// Event describes a state transition or relief/dump action emitted by Monitor.
type Event struct {
	HeapDumpPath      string
	HostAvailBytes    uint64
	InUseBytes        uint64
	LimitBytes        int64
	PrivateRSSBytes   uint64
	RSSBytes          uint64
	RuntimeInUseBytes uint64
	Source            QuotaSource
	State             State
	UsagePct          int // highest percentage across the leaf and its limited ancestors
}

// HeapDumpConfig configures pre-OOM heap profile persistence (pprof.WriteHeapProfile).
type HeapDumpConfig struct {
	Cooldown     time.Duration
	Dir          string
	IsRAMDir     func(dir string) bool
	MaxFiles     int
	ThresholdPct int
	WriteProfile func(w io.Writer) error
}

// MonitorConfig configures the real-RSS / container watermark Monitor.
type MonitorConfig struct {
	Cooldown              time.Duration
	DangerPct             int
	DangerReliefRepeat    time.Duration
	FreeOS                func()
	HeapDump              HeapDumpConfig
	HostAvailDangerBytes  uint64
	HostAvailWarningBytes uint64
	HysteresisPct         int
	Interval              time.Duration
	LimitBytes            int64
	Now                   func() time.Time
	OnEvent               func(Event)
	Quota                 Quota
	ReadHostAvail         func() (uint64, bool)
	ReadOSUsed            func() uint64 // replaces built-in OS and cgroup ancestor sampling
	ReadRtUsed            func() uint64
	Relief                []ReliefHook
	WarningPct            int
	WarningReliefRepeat   time.Duration
}

// ReliefHook is invoked when memory pressure is active or recovers back to StateNormal.
type ReliefHook func(state State)

// Snapshot reports the latest watermark metrics observed by Monitor.
type Snapshot struct {
	HeapDumpsTotal    uint64
	HostAvailBytes    uint64
	InUseBytes        uint64
	LastHeapDumpPath  string
	LimitBytes        int64
	PrivateRSSBytes   uint64
	ReliefTotal       uint64
	RSSBytes          uint64
	RuntimeInUseBytes uint64
	Source            QuotaSource
	State             State
	UsagePct          int // highest percentage across the leaf and its limited ancestors
}

// Monitor periodically samples container/process RSS alongside Go runtime metrics
// against LimitBytes (and optional bare-metal host MemAvailable floors),
// enforcing three-tier self-protection and pre-OOM heap dumps.
// 64-bit atomic fields are placed first for safe alignment across 32-bit architectures.
type Monitor struct {
	heapDumpsTotal atomic.Uint64
	lastHostAvail  atomic.Uint64
	lastInUse      atomic.Uint64
	lastUsagePct   atomic.Uint64
	lastPrivateRSS atomic.Uint64
	lastRSS        atomic.Uint64
	lastRtInUse    atomic.Uint64
	reliefTotal    atomic.Uint64

	parents             []cgroupLevel
	inactiveKey         string
	cooldown            time.Duration
	dangerCh            atomic.Value // chan struct{}, closed on entry to StateDanger
	dangerBp            uint64
	dangerExitBp        uint64
	dangerReliefRepeat  time.Duration
	dumpCooldown        time.Duration
	dumpDir             string
	dumpMaxFiles        int
	dumpMu              sync.Mutex
	dumpThreshold       uint64
	freeOS              func()
	hostAvailDanger     uint64
	hostAvailWarn       uint64
	interval            time.Duration
	isRAMDir            func(string) bool
	lastDumpPath        atomic.Value // string
	lastDumpTime        time.Time
	lastFreeOS          time.Time
	lastRelief          time.Time
	lastState           State
	limitBytes          int64
	mu                  sync.Mutex
	now                 func() time.Time
	onEvent             func(Event)
	readHostAvail       func() (uint64, bool)
	readOSUsed          func() (workingSet, totalRSS uint64)
	readRtUsed          func() uint64
	reliefHooks         []ReliefHook
	samples             [2]metrics.Sample
	source              QuotaSource
	state               atomic.Int32
	warningBp           uint64
	warningExitBp       uint64
	warningReliefRepeat time.Duration
	writeProfile        func(w io.Writer) error
}

// NewMonitor constructs a Monitor from cfg with sensible cross-platform defaults.
func NewMonitor(cfg MonitorConfig) *Monitor {
	warnPct := cfg.WarningPct
	if warnPct <= 0 || warnPct >= 100 {
		warnPct = DefaultWarningPct
	}
	dangerPct := cfg.DangerPct
	if dangerPct <= warnPct || dangerPct > 100 {
		dangerPct = max(DefaultDangerPct, warnPct+1)
	}
	dumpPct := cfg.HeapDump.ThresholdPct
	if dumpPct <= 0 {
		dumpPct = DefaultHeapDumpPct
	}
	dumpMaxFiles := cfg.HeapDump.MaxFiles
	if dumpMaxFiles <= 0 {
		dumpMaxFiles = DefaultHeapDumpMaxFiles
	}
	dumpCooldown := cfg.HeapDump.Cooldown
	if dumpCooldown <= 0 {
		dumpCooldown = DefaultHeapDumpCooldown
	}
	cooldown := cfg.Cooldown
	if cooldown <= 0 {
		cooldown = DefaultCooldown
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultMonitorInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	freeFn := cfg.FreeOS
	if freeFn == nil {
		freeFn = FreeOSMemory
	}
	writeProf := cfg.HeapDump.WriteProfile
	if writeProf == nil {
		writeProf = pprof.WriteHeapProfile
	}

	limit := cfg.LimitBytes
	if limit <= 0 && cfg.Quota.LimitBytes > 0 {
		limit = cfg.Quota.LimitBytes
	}
	source := cfg.Quota.Source
	if source == "" {
		source = SourceNone
	}

	warnRepeat := cfg.WarningReliefRepeat
	if warnRepeat <= 0 {
		warnRepeat = DefaultWarningReliefRepeat
	}
	dangerRepeat := cfg.DangerReliefRepeat
	if dangerRepeat <= 0 {
		dangerRepeat = DefaultDangerReliefRepeat
	}

	hystPct := cfg.HysteresisPct
	if hystPct == 0 {
		hystPct = DefaultHysteresisPct
	} else if hystPct < 0 {
		hystPct = 0
	}
	// A positive warning exit threshold guarantees recovery at zero usage.
	hystPct = min(hystPct, warnPct-1)
	dangerBp := uint64(dangerPct) * 100
	warningBp := uint64(warnPct) * 100
	hystBp := uint64(hystPct) * 100
	var dangerExitBp, warningExitBp uint64
	if dangerBp > hystBp {
		dangerExitBp = dangerBp - hystBp
	}
	if warningBp > hystBp {
		warningExitBp = warningBp - hystBp
	}

	isRAMDirFn := cfg.HeapDump.IsRAMDir
	if isRAMDirFn == nil {
		isRAMDirFn = isRAMBackedDir
	}

	m := &Monitor{
		cooldown:            cooldown,
		dangerBp:            dangerBp,
		dangerExitBp:        dangerExitBp,
		dangerReliefRepeat:  dangerRepeat,
		dumpCooldown:        dumpCooldown,
		dumpDir:             strings.TrimSpace(cfg.HeapDump.Dir),
		dumpMaxFiles:        dumpMaxFiles,
		dumpThreshold:       uint64(dumpPct) * 100,
		freeOS:              freeFn,
		hostAvailDanger:     cfg.HostAvailDangerBytes,
		hostAvailWarn:       cfg.HostAvailWarningBytes,
		interval:            interval,
		isRAMDir:            isRAMDirFn,
		limitBytes:          limit,
		now:                 nowFn,
		onEvent:             cfg.OnEvent,
		reliefHooks:         append([]ReliefHook(nil), cfg.Relief...),
		source:              source,
		warningBp:           warningBp,
		warningExitBp:       warningExitBp,
		warningReliefRepeat: warnRepeat,
		writeProfile:        writeProf,
	}
	m.dangerCh.Store(make(chan struct{}))
	m.samples[0].Name = "/memory/classes/total:bytes"
	m.samples[1].Name = "/memory/classes/heap/released:bytes"

	if cfg.ReadRtUsed != nil {
		m.readRtUsed = cfg.ReadRtUsed
	} else {
		m.readRtUsed = m.sampleRuntimeInUse
	}
	if cfg.ReadOSUsed != nil {
		fn := cfg.ReadOSUsed
		m.readOSUsed = func() (uint64, uint64) {
			v := fn()
			return v, v
		}
	} else if q := cfg.Quota; q.IsCgroup() && q.UsageFile != "" {
		m.inactiveKey = "inactive_file"
		if q.Source == SourceCgroupV1 {
			m.inactiveKey = "total_inactive_file"
		}
		if q.CgroupRoot != "" && q.CgroupPath != "" {
			if levels := cgroupLevels(q.CgroupRoot, q.CgroupPath, q.Source); len(levels) > 1 {
				m.parents = levels[1:]
			}
		}
		m.readOSUsed = func() (uint64, uint64) {
			ws, total, _ := readCgroupWorkingSetZeroAlloc(q.UsageFile, q.StatFile, m.inactiveKey)
			return ws, total
		}
	} else {
		m.readOSUsed = newPlatformOSUsageReader(cfg.Quota)
	}
	if cfg.ReadHostAvail != nil {
		m.readHostAvail = cfg.ReadHostAvail
	} else if m.hostAvailWarn > 0 || m.hostAvailDanger > 0 {
		m.readHostAvail = newPlatformHostAvailReader(cfg.Quota)
	}
	return m
}

func (m *Monitor) hasActiveGuard() bool {
	if m == nil {
		return false
	}
	return m.limitBytes > 0 || (m.readHostAvail != nil && (m.hostAvailWarn > 0 || m.hostAvailDanger > 0))
}

// HeapDumpsTotal returns the total number of OOM heap profiles written.
func (m *Monitor) HeapDumpsTotal() uint64 {
	if m == nil {
		return 0
	}
	return m.heapDumpsTotal.Load()
}

// dangerSignal lets blocked callers observe the next danger transition.
func (m *Monitor) dangerSignal() <-chan struct{} {
	if m == nil {
		return nil
	}
	ch, _ := m.dangerCh.Load().(chan struct{})
	return ch
}

// IsDanger reports whether current memory usage exceeds the danger threshold (>85%).
func (m *Monitor) IsDanger() bool {
	return m.State() >= StateDanger
}

// IsWarningOrAbove reports whether current memory usage is >=70% (Warning or Danger).
func (m *Monitor) IsWarningOrAbove() bool {
	return m.State() >= StateWarning
}

// LimitBytes returns the configured watermark memory ceiling in bytes.
func (m *Monitor) LimitBytes() int64 {
	if m == nil {
		return 0
	}
	return m.limitBytes
}

// ReliefTotal returns the total number of memory relief triggers executed.
func (m *Monitor) ReliefTotal() uint64 {
	if m == nil {
		return 0
	}
	return m.reliefTotal.Load()
}

// Run polls CheckOnce at the configured interval until ctx is cancelled.
func (m *Monitor) Run(ctx context.Context) {
	if !m.hasActiveGuard() {
		return
	}
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.CheckOnce()
		}
	}
}

// Snapshot returns an atomic read-only view of the latest Monitor measurements.
func (m *Monitor) Snapshot() Snapshot {
	if m == nil {
		return Snapshot{}
	}
	inUse := m.lastInUse.Load()
	pct := int(m.lastUsagePct.Load())
	var lastDump string
	if v := m.lastDumpPath.Load(); v != nil {
		lastDump, _ = v.(string)
	}
	return Snapshot{
		HeapDumpsTotal:    m.heapDumpsTotal.Load(),
		HostAvailBytes:    m.lastHostAvail.Load(),
		InUseBytes:        inUse,
		LastHeapDumpPath:  lastDump,
		LimitBytes:        m.limitBytes,
		PrivateRSSBytes:   m.lastPrivateRSS.Load(),
		ReliefTotal:       m.reliefTotal.Load(),
		RSSBytes:          m.lastRSS.Load(),
		RuntimeInUseBytes: m.lastRtInUse.Load(),
		Source:            m.source,
		State:             State(m.state.Load()),
		UsagePct:          pct,
	}
}

// State returns the latest watermark State lock-free.
func (m *Monitor) State() State {
	if m == nil {
		return StateNormal
	}
	return State(m.state.Load())
}

func (m *Monitor) sampleRuntimeInUse() uint64 {
	metrics.Read(m.samples[:])
	var total, released uint64
	if m.samples[0].Value.Kind() == metrics.KindUint64 {
		total = m.samples[0].Value.Uint64()
	}
	if m.samples[1].Value.Kind() == metrics.KindUint64 {
		released = m.samples[1].Value.Uint64()
	}
	if total > released {
		return total - released
	}
	return 0
}
