package agent

import (
	"log"
	"time"

	"crossdesk/internal/latency"
	"crossdesk/internal/netcheck"
)

// NetIssue explains a connection that feels laggy.
type NetIssue struct {
	latency.Stats
	Peer   string           `json:"peer"`
	PeerOS string           `json:"peerOS"`
	WiFi   string           `json:"wifi"` // this machine's side: "yes", "no", "" unknown
	Causes []netcheck.Cause `json:"causes"`
}

// latenciesLocked returns measurements for every machine we talk to.
func (a *Agent) latenciesLocked() map[string]latency.Stats {
	out := a.srv.Latencies()
	host := a.cfg.Shared.Host
	if a.cli != nil && a.cli.Connected() {
		if s, ok := a.cli.Latency(); ok {
			out[host] = s
		}
	}
	if a.revCli != nil && a.revCli.Connected() {
		if s, ok := a.revCli.Latency(); ok {
			out[host] = s
		}
	}
	return out
}

// worstLocked picks the connection with the most noticeable problem.
func (a *Agent) worstLocked() (issue *NetIssue, ip string) {
	for id, s := range a.latenciesLocked() {
		p := a.peers[id]
		if p == nil || (!s.Jittery && !s.Slow) || (issue != nil && s.P95 <= issue.P95) {
			continue
		}
		issue, ip = &NetIssue{Stats: s, Peer: p.Name, PeerOS: p.OS}, p.IP.String()
	}
	return issue, ip
}

// watchNetwork looks for the cause while a connection is slow or stalling.
func (a *Agent) watchNetwork() {
	for ; ; time.Sleep(5 * time.Second) {
		a.mu.Lock()
		issue, ip := a.worstLocked()
		known := a.netIssue != nil
		a.mu.Unlock()
		if issue != nil {
			r := netcheck.Check(ip) // runs commands: not under the lock
			issue.WiFi, issue.Causes = r.WiFi, r.Causes
			if !known {
				log.Printf("network to %s: median %d ms, p95 %d ms, %d%% stalls, wifi=%q causes=%v",
					issue.Peer, issue.Median, issue.P95, issue.Stalled, issue.WiFi, issue.Causes)
			}
		}
		a.mu.Lock()
		a.netIssue = issue
		a.mu.Unlock()
	}
}
