package cli

import (
	"time"

	"github.com/Students-of-Local/tentmaker/internal/daemon"
)

// A snapshot for triage. Never use it as a grant or an admission decision.
type liteStatus struct {
	State    string `json:"state"`
	Free     int    `json:"free"`
	Running  int    `json:"running"`
	Kept     int    `json:"kept"`
	Problems int    `json:"problems"`
	Warnings int    `json:"warnings"`
	Observed bool   `json:"worker_observed"`
}

func summarizeStatus(st daemon.Status, now time.Time) liteStatus {
	s := liteStatus{State: "unavailable", Problems: len(st.Problems), Warnings: len(st.Warnings)}
	if st.Service != "running" {
		return s
	}
	w := st.Worker
	if w == nil {
		s.State = "no_worker"
		return s
	}
	s.Observed = true
	s.Running, s.Kept = len(w.Running), len(w.Kept)
	slots := w.Slots
	switch {
	case st.Paused || w.Paused:
		s.State = "paused"
	case w.ShuttingDown || w.Decision.Evict || st.Decision.Evict:
		s.State = "draining"
	case w.Dirty || s.Problems > 0 || s.Warnings > 0 || st.LastError != "" || len(w.LastErrors) > 0 || (st.Mesh.Enabled && !st.Mesh.Up):
		s.State = "inspect"
	case w.LastTick.IsZero() || w.LastTick.After(now) || now.Sub(w.LastTick) > time.Minute:
		s.State = "stale"
	case w.PendingReports < 0 || slots.Total < 0 || slots.Used < s.Running+s.Kept || slots.Free < 0 ||
		slots.Total != st.Decision.Slots || slots.Total != w.Decision.Slots || slots.Free > slots.Total-slots.Used:
		s.State = "inconsistent"
	case slots.Total > 0 && slots.Used == slots.Total:
		s.State = "full"
	case !st.Decision.Admit || !w.Decision.Admit || st.Decision.Full || w.Decision.Full:
		s.State = "blocked"
	case slots.Free == 0:
		s.State = "no_capacity"
	default:
		// Free can be smaller than total minus used. Executor limits and
		// temporary holds also constrain it. Never manufacture free slots.
		s.State = "inspect"
		healthy := false
		for _, source := range w.Sources {
			if source.Failures < 0 {
				return s
			}
			if source.Healthy && !source.Quarantined && source.Failures == 0 && source.LastError == "" && !source.LastOK.IsZero() && !source.LastOK.After(now) {
				healthy = true
			}
		}
		if !healthy {
			return s
		}
		room, unmatched := 0, s.Running+s.Kept
		for _, e := range w.Executors {
			if e.InUse > unmatched || e.MaxSlots < 0 || e.InUse < 0 || e.BootFailures < 0 || (e.MaxSlots > 0 && e.InUse > e.MaxSlots) || e.Closed || len(e.Stuck) > 0 || e.LastError != "" {
				return s
			}
			unmatched -= e.InUse
			if !e.Ready || e.RetryAt.After(now) {
				continue
			}
			if e.MaxSlots == 0 {
				room = slots.Free
			} else {
				room += min(slots.Free-room, e.MaxSlots-e.InUse)
			}
		}
		if unmatched == 0 && room >= slots.Free {
			s.State = "reported"
			s.Free = slots.Free
		}
	}
	return s
}
