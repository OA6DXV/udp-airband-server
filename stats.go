package main

import (
	"fmt"
	"time"
)

func heard(at, now int64) (string, any) {
	if at == 0 {
		return "never", nil
	}
	seconds := max(int64(0), (now-at)/1000)
	switch {
	case seconds < 3:
		return "Now", seconds
	case seconds <= 20:
		return fmt.Sprintf("%ds ago", seconds), seconds
	case seconds > 48*3600:
		return fmt.Sprintf("%dd ago", seconds/86400), seconds
	case seconds > 24*3600:
		return fmt.Sprintf("%dh ago", seconds/3600), seconds
	default:
		return time.UnixMilli(at).Format("15:04:05"), seconds
	}
}

func (t *stream) stats(now int64) object {
	t.metrics.Lock()
	last, received, peak := t.last, t.received, t.peak
	t.metrics.Unlock()
	if now-received > 400 {
		peak = 0
	}
	label, seconds := heard(last, now)
	return object{"lastHeardAt": last, "lastHeardLabel": label, "secondsSinceLastHeard": seconds,
		"levelPeak": peak, "hasUdp": received != 0 && now-received < 3000, "activeListeners": len(t.listeners)}
}

func (s *server) listeners() int {
	ids := map[string]bool{}
	for _, t := range s.streams {
		for id := range t.listeners {
			ids[id] = true
		}
	}
	return len(ids)
}
func (s *server) listStatus(now int64) object {
	entries := make([]object, len(s.streams))
	for i, t := range s.streams {
		st := t.stats(now)
		delete(st, "levelPeak")
		for k, v := range t.public() {
			st[k] = v
		}
		entries[i] = st
	}
	return object{"type": "listStatus", "streams": entries, "activeUsers": s.listeners()}
}
func (s *server) tick(now time.Time, n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return
	}
	total := s.listeners()
	elapsed := max(.001, now.Sub(s.lastStats).Seconds())
	s.lastStats = now
	for _, t := range s.streams {
		for _, l := range t.listeners {
			l.bps = float64(l.bytes.Swap(0)) * 8 / elapsed
		}
		var st object
		for p := range t.clients {
			if p.mode != "control" {
				continue
			}
			if st == nil {
				st = t.stats(now.UnixMilli())
				st["type"] = "stats"
				st["totalListeners"] = total
				st["softwareVersion"] = version
				st["serverInstanceId"] = s.id
			}
			st["listenerBitsPerSecond"] = 0
			if l := t.listeners[p.id]; l != nil {
				st["listenerBitsPerSecond"] = l.bps
			}
			p.json(st)
		}
		if n%40 == 0 && s.cfg.Level == "debug" {
			if fields := t.input.Diagnostics(); fields != nil {
				fields["stream"] = t.Name
				logFields("debug", "opus_audio_diagnostics", fields)
			}
		}
	}
	if n%4 == 0 && len(s.status) > 0 {
		state := s.listStatus(now.UnixMilli())
		for p := range s.status {
			p.json(state)
		}
	}
	if n%240 == 0 {
		s.db.RecordUsers(len(s.visitors))
	}
}

func (s *server) adminStreams(live bool) []object {
	entries := make([]object, len(s.streams))
	now := time.Now().UnixMilli()
	for i, t := range s.streams {
		item := t.public()
		item["udpHost"] = t.Host
		item["udpPort"] = t.Port
		if live {
			st := t.stats(now)
			item["activeListeners"] = st["activeListeners"]
			item["hasUdp"] = st["hasUdp"]
			item["lastUdpAt"] = st["lastHeardAt"]
		}
		entries[i] = item
	}
	return entries
}
func (s *server) state() any {
	s.mu.Lock()
	state := object{"version": version, "serverInstanceId": s.id, "uptimeSeconds": int(time.Since(s.started).Seconds()), "activeUsers": len(s.visitors),
		"activeListeners": s.listeners(), "configPath": s.cfg.Streams, "runtimeMode": runtimeMode(),
		"streams": s.adminStreams(true), "sections": s.sections}
	s.mu.Unlock()
	state["userHistory"] = s.db.History()
	return state
}
func (s *server) snapshot() any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return object{"streams": s.adminStreams(false), "sections": s.sections}
}
func (s *server) geo(mode string) any {
	var addresses []string
	s.mu.Lock()
	for _, v := range s.visitors {
		if v.sockets > 0 {
			addresses = append(addresses, v.remote)
		}
	}
	s.mu.Unlock()
	return s.db.GeoStats(mode, addresses)
}
