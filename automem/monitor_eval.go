package automem

import (
	"math"
	"math/bits"
	"time"
)

// usageBasisPoints returns floor(used*10000/limit) without losing the
// high bits of large measurements; an unrepresentable ratio saturates.
func usageBasisPoints(used, limit uint64) uint64 {
	hi, lo := bits.Mul64(used, 10000)
	if hi >= limit {
		return math.MaxUint64
	}
	if hi == 0 {
		return lo / limit
	}
	q, _ := bits.Div64(hi, lo, limit)
	return q
}

// CheckOnce samples real OS/container memory, Go runtime memory, and optional
// bare-metal host MemAvailable once, updates the active State, triggers relief
// hooks, and writes a pre-OOM heap snapshot if needed.
// Sampling may allocate when readers open files or run user callbacks.
func (m *Monitor) CheckOnce() State {
	if !m.hasActiveGuard() {
		return StateNormal
	}

	m.mu.Lock()

	var privBytes, totalRSS uint64
	if m.readOSUsed != nil {
		privBytes, totalRSS = m.readOSUsed()
	}
	rtBytes := m.readRtUsed()
	inUse := max(privBytes, rtBytes)

	usageBp, pct, procState := m.evalProcessStateLocked(inUse)
	hostAvail, hostState := m.evalHostAvailStateLocked()

	st := max(procState, hostState)
	if m.lastState == StateDanger && st != StateDanger {
		m.dangerCh.Store(make(chan struct{}))
	}
	var now time.Time
	relieve := false
	if st != StateNormal {
		now = m.now()
		relieve = m.shouldRelieveLocked(st, now)
	}
	m.viewMu.Lock()
	m.view.State, m.view.UsagePct = st, pct
	m.view.InUseBytes, m.view.RuntimeInUseBytes = inUse, rtBytes
	m.view.PrivateRSSBytes, m.view.RSSBytes = privBytes, totalRSS
	m.view.HostAvailBytes = hostAvail
	if relieve {
		m.view.ReliefTotal++
	}
	m.state.Store(int32(st))
	m.viewMu.Unlock()
	if st == StateDanger && m.lastState != StateDanger {
		close(m.dangerCh.Load().(chan struct{}))
	}

	if st == StateNormal {
		if m.lastState == StateNormal {
			m.mu.Unlock()
			return StateNormal
		}
		m.lastState = StateNormal
		m.lastRelief = time.Time{}
		hooks := m.reliefHooks
		onEvent := m.onEvent
		ev := Event{
			HostAvailBytes:    hostAvail,
			InUseBytes:        inUse,
			LimitBytes:        m.limitBytes,
			PrivateRSSBytes:   privBytes,
			RSSBytes:          totalRSS,
			RuntimeInUseBytes: rtBytes,
			Source:            m.source,
			State:             StateNormal,
			UsagePct:          pct,
		}
		m.mu.Unlock()
		for _, hook := range hooks {
			if hook != nil {
				hook(StateNormal)
			}
		}
		if onEvent != nil {
			onEvent(ev)
		}
		return StateNormal
	}

	m.lastState = st

	doDump := m.dumpDir != "" && m.limitBytes > 0 && usageBp >= m.dumpThreshold
	if relieve {
		m.lastRelief = now
	}
	doFreeOS := false
	if st >= StateDanger && m.freeOS != nil {
		if m.lastFreeOS.IsZero() || now.Sub(m.lastFreeOS) >= m.cooldown {
			m.lastFreeOS = now
			doFreeOS = true
		}
	}

	hooks := m.reliefHooks
	freeOS := m.freeOS
	onEvent := m.onEvent
	ev := Event{
		HostAvailBytes:    hostAvail,
		InUseBytes:        inUse,
		LimitBytes:        m.limitBytes,
		PrivateRSSBytes:   privBytes,
		RSSBytes:          totalRSS,
		RuntimeInUseBytes: rtBytes,
		Source:            m.source,
		State:             st,
		UsagePct:          pct,
	}
	m.mu.Unlock()

	if doDump {
		ev.HeapDumpPath = m.maybeWriteHeapProfile(pct)
	}
	if relieve {
		for _, hook := range hooks {
			if hook != nil {
				hook(st)
			}
		}
	}
	if doFreeOS && freeOS != nil {
		freeOS()
	}
	if onEvent != nil {
		onEvent(ev)
	}
	return st
}

func (m *Monitor) evalProcessStateLocked(inUse uint64) (usageBp uint64, pct int, st State) {
	if m.limitBytes <= 0 {
		return 0, 0, StateNormal
	}
	limitU := uint64(m.limitBytes)
	usageBp = usageBasisPoints(inUse, limitU)
	// Keep process/leaf byte counters intact while honoring shared ceilings.
	for _, level := range m.parents {
		if ws, _, ok := readCgroupWorkingSetZeroAlloc(level.usageFile, level.statFile, m.inactiveKey); ok {
			usageBp = max(usageBp, usageBasisPoints(ws, uint64(level.limit)))
		}
	}
	pct = int(min(usageBp/100, uint64(math.MaxInt)))
	switch m.lastState {
	case StateDanger:
		switch {
		case usageBp > m.dangerExitBp:
			st = StateDanger
		case usageBp >= m.warningExitBp:
			st = StateWarning
		default:
			st = StateNormal
		}
	case StateWarning:
		switch {
		case usageBp > m.dangerBp:
			st = StateDanger
		case usageBp >= m.warningExitBp:
			st = StateWarning
		default:
			st = StateNormal
		}
	default:
		switch {
		case usageBp > m.dangerBp:
			st = StateDanger
		case usageBp >= m.warningBp:
			st = StateWarning
		default:
			st = StateNormal
		}
	}
	return usageBp, pct, st
}

func (m *Monitor) evalHostAvailStateLocked() (hostAvail uint64, st State) {
	if m.readHostAvail == nil || (m.hostAvailWarn == 0 && m.hostAvailDanger == 0) {
		return 0, StateNormal
	}
	avail, ok := m.readHostAvail()
	if !ok {
		return 0, StateNormal
	}
	hostAvail = avail
	warnExit := m.hostAvailWarn + m.hostAvailWarn/4
	dangExit := m.hostAvailDanger + m.hostAvailDanger/4
	switch m.lastState {
	case StateDanger:
		if m.hostAvailDanger > 0 && avail <= dangExit {
			st = StateDanger
		} else if m.hostAvailWarn > 0 && avail <= warnExit {
			st = StateWarning
		}
	case StateWarning:
		if m.hostAvailDanger > 0 && avail < m.hostAvailDanger {
			st = StateDanger
		} else if m.hostAvailWarn > 0 && avail <= warnExit {
			st = StateWarning
		}
	default:
		if m.hostAvailDanger > 0 && avail < m.hostAvailDanger {
			st = StateDanger
		} else if m.hostAvailWarn > 0 && avail < m.hostAvailWarn {
			st = StateWarning
		}
	}
	return hostAvail, st
}

// shouldRelieveLocked reports whether relief hooks should run for st at now:
// immediately on escalation or first pressure sample, and at most once per
// per-state repeat interval while staying at the same pressure level.
func (m *Monitor) shouldRelieveLocked(st State, now time.Time) bool {
	if st > m.lastState || m.lastRelief.IsZero() {
		return true
	}
	repeat := m.warningReliefRepeat
	if st >= StateDanger {
		repeat = m.dangerReliefRepeat
	}
	return now.Sub(m.lastRelief) >= repeat
}
