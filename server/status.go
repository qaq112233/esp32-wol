package main

import (
	"context"
	"errors"
	"net/http"
	"time"
)

type wakeActivity struct {
	active bool
	until  time.Time
}

type probeStatus struct {
	revision    uint64
	generation  uint64
	next        time.Time
	followUntil time.Time
	checked     time.Time
	outcome     string
}

type deviceView struct {
	device
	Status    string     `json:"status"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
	Waking    bool       `json:"waking"`
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	online, generation, scan := s.gateway.snapshot()
	now := time.Now()
	views := make([]deviceView, 0)
	s.runtimeMu.Lock()
	for _, d := range s.store.devices() {
		view := deviceView{device: d, Status: "unknown", Waking: s.wakes[d.MAC].active}
		check := s.probes[d.ID]
		if online && matchesProbe(check, d, generation) && now.Sub(check.checked) < 2*time.Minute {
			view.Status, view.CheckedAt = check.outcome, &check.checked
		}
		views = append(views, view)
	}
	s.runtimeMu.Unlock()
	respond(w, http.StatusOK, struct {
		GatewayOnline bool         `json:"gateway_online"`
		Devices       []deviceView `json:"devices"`
		Scan          scanState    `json:"scan"`
		History       []wakeEvent  `json:"history"`
	}{online, views, scan, s.store.history(now)})
}

func (s *server) wake(w http.ResponseWriter, r *http.Request) {
	revision, ok := revisionOf(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	s.runtimeMu.Lock()
	d, err := s.store.find(id, revision)
	if err != nil {
		s.runtimeMu.Unlock()
		storageError(w, err)
		return
	}
	now := time.Now()
	for mac, attempt := range s.wakes {
		if !attempt.active && !now.Before(attempt.until) {
			delete(s.wakes, mac)
		}
	}
	if _, exists := s.wakes[d.MAC]; exists {
		s.runtimeMu.Unlock()
		fail(w, http.StatusTooManyRequests, "这台电脑刚收到唤醒请求，请稍候")
		return
	}
	s.wakes[d.MAC] = wakeActivity{active: true}
	s.runtimeMu.Unlock()

	outcome, generation, err := s.gateway.call(r.Context(), "wake", d, wakeDeadline)
	switch {
	case errors.Is(err, errGatewayOffline):
		outcome = "gateway_offline"
	case err != nil || (outcome != "sent" && outcome != "failed" && outcome != "rejected"):
		outcome = "unconfirmed"
	}
	now = time.Now()
	s.runtimeMu.Lock()
	if outcome == "gateway_offline" {
		delete(s.wakes, d.MAC)
	} else {
		s.wakes[d.MAC] = wakeActivity{until: now.Add(8 * time.Second)}
	}
	if outcome == "sent" || outcome == "unconfirmed" {
		if _, err := s.store.find(d.ID, d.Revision); err == nil && d.IP != "" {
			p := s.probes[d.ID]
			if !matchesProbe(p, d, generation) {
				p = probeStatus{revision: d.Revision, generation: generation}
			}
			p.next, p.followUntil = now.Add(3*time.Second), now.Add(time.Minute)
			s.probes[d.ID] = p
		}
	}
	s.runtimeMu.Unlock()
	s.store.recordWake(d.Name, outcome)
	switch outcome {
	case "sent":
		respond(w, http.StatusOK, map[string]string{"result": outcome})
	case "gateway_offline":
		fail(w, http.StatusServiceUnavailable, errGatewayOffline.Error())
	case "failed":
		fail(w, http.StatusBadGateway, "ESP32 发送唤醒包失败")
	case "rejected":
		fail(w, http.StatusBadGateway, "网关拒绝了已过期或无效的唤醒指令")
	default:
		fail(w, http.StatusGatewayTimeout, errUnconfirmed.Error())
	}
}

func matchesProbe(p probeStatus, d device, generation uint64) bool {
	return p.revision == d.Revision && p.generation == generation
}

func (s *server) nextProbe(now time.Time, generation uint64) (device, probeStatus) {
	s.runtimeMu.Lock()
	defer s.runtimeMu.Unlock()
	var selected device
	var previous probeStatus
	for _, d := range s.store.devices() {
		if d.IP == "" {
			continue
		}
		p := s.probes[d.ID]
		if !matchesProbe(p, d, generation) {
			p = probeStatus{revision: d.Revision, generation: generation}
		}
		if now.Before(p.next) {
			continue
		}
		priority := now.Before(p.followUntil)
		previousPriority := now.Before(previous.followUntil)
		if selected.ID == "" || (priority && !previousPriority) ||
			(priority == previousPriority && p.next.Before(previous.next)) {
			selected, previous = d, p
		}
	}
	return selected, previous
}

func (s *server) pollDevices(ctx context.Context) {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		online, generation, _ := s.gateway.snapshot()
		if !online {
			continue
		}
		d, previous := s.nextProbe(time.Now(), generation)
		if d.ID == "" {
			continue
		}
		outcome, servedBy, err := s.gateway.call(ctx, "probe", d, probeDeadline)
		if servedBy != generation {
			continue
		}
		if err != nil || (outcome != "online" && outcome != "no_response") {
			outcome = "unknown"
		}
		s.runtimeMu.Lock()
		if _, err := s.store.find(d.ID, d.Revision); err == nil {
			p := s.probes[d.ID]
			if !matchesProbe(p, d, generation) {
				p = previous
			}
			now := time.Now()
			p.checked, p.outcome = now, outcome
			if p.followUntil.Equal(previous.followUntil) {
				p.next = now.Add(35 * time.Second)
				if outcome == "online" {
					p.followUntil = time.Time{}
				} else if now.Before(p.followUntil) {
					p.next = now.Add(5 * time.Second)
				}
			}
			s.probes[d.ID] = p
		}
		s.runtimeMu.Unlock()
	}
}
