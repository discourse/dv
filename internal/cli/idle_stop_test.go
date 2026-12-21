package cli

import (
	"testing"
	"time"
)

func TestDecideIdleStops(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	twoHoursAgo := now.Add(-2 * time.Hour)
	thirtyMinAgo := now.Add(-30 * time.Minute)

	containers := []idleContainer{
		{name: "quiet", idleAfter: time.Hour, execSessions: 0, cpuPct: 0.1},
		{name: "browsing", idleAfter: time.Hour, execSessions: 0, cpuPct: 12},
		{name: "shell-open", idleAfter: time.Hour, execSessions: 1, cpuPct: 0},
		{name: "no-window", idleAfter: 0, execSessions: 0, cpuPct: 0},
		{name: "recent", idleAfter: time.Hour, execSessions: 0, cpuPct: 0.2},
	}
	lastBusy := map[string]time.Time{
		"quiet":      twoHoursAgo,
		"browsing":   twoHoursAgo,
		"shell-open": twoHoursAgo,
		"recent":     thirtyMinAgo,
		"vanished":   twoHoursAgo,
	}

	decisions := decideIdleStops(now, containers, lastBusy, 2.0)

	if len(decisions) != 1 || decisions[0].name != "quiet" {
		t.Fatalf("expected only 'quiet' to stop, got %+v", decisions)
	}
	if !lastBusy["browsing"].Equal(now) {
		t.Errorf("busy container should refresh lastBusy")
	}
	if !lastBusy["shell-open"].Equal(now) {
		t.Errorf("container with exec session should refresh lastBusy")
	}
	if !lastBusy["recent"].Equal(thirtyMinAgo) {
		t.Errorf("recently-active idle container should keep its lastBusy")
	}
	if _, ok := lastBusy["vanished"]; ok {
		t.Errorf("containers no longer listed should be dropped from state")
	}
	if _, ok := lastBusy["no-window"]; ok {
		t.Errorf("ineligible containers should not gain state")
	}
}

func TestDecideIdleStopsFirstSighting(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	containers := []idleContainer{{name: "new", idleAfter: time.Hour, cpuPct: 0}}
	lastBusy := map[string]time.Time{}

	decisions := decideIdleStops(now, containers, lastBusy, 2.0)

	if len(decisions) != 0 {
		t.Fatalf("a container seen for the first time should not stop, got %+v", decisions)
	}
	if !lastBusy["new"].Equal(now) {
		t.Errorf("first sighting should seed lastBusy with now")
	}
}

func TestIdleContainerBusy(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	if (idleContainer{execSessions: 1}).busy(5.0, now) != true {
		t.Errorf("exec session means busy")
	}
	if (idleContainer{cpuPct: 5.0}).busy(5.0, now) != true {
		t.Errorf("cpu at threshold means busy")
	}
	if (idleContainer{cpuPct: 4.9}).busy(5.0, now) != false {
		t.Errorf("cpu below threshold means idle")
	}
	if (idleContainer{lastRequest: now.Add(time.Second)}).busy(5.0, now) != true {
		t.Errorf("request after the last busy mark means busy")
	}
	if (idleContainer{lastRequest: now.Add(-time.Second)}).busy(5.0, now) != false {
		t.Errorf("old request means idle")
	}
}

func TestDecideIdleStopsRequestKeepsBusy(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	lastBusy := map[string]time.Time{"quiet": now.Add(-30 * time.Minute)}
	containers := []idleContainer{
		{name: "quiet", idleAfter: time.Hour, cpuPct: 0.5, lastRequest: now.Add(-time.Minute)},
	}

	decisions := decideIdleStops(now, containers, lastBusy, 5.0)

	if len(decisions) != 0 {
		t.Fatalf("a recent request should keep the container busy, got %+v", decisions)
	}
	if !lastBusy["quiet"].Equal(now) {
		t.Errorf("recent request should refresh lastBusy")
	}
}

func TestIdleRequestLineParsing(t *testing.T) {
	m := idleRequestLine.FindStringSubmatch(`INFO   Started GET "/u/ducks/activity" for 172.17.0.1 at 2026-12-19 20:03:40 +0000`)
	if m == nil {
		t.Fatal("request line should parse")
	}
	if m[1] != "/u/ducks/activity" {
		t.Errorf("path = %q", m[1])
	}
	ts, err := time.Parse(idleRequestTimeLayout, m[2])
	if err != nil {
		t.Fatalf("timestamp %q: %v", m[2], err)
	}
	if ts.Hour() != 20 {
		t.Errorf("hour = %d", ts.Hour())
	}
	if !idleHealthPaths["/srv/status"] {
		t.Errorf("/srv/status should be treated as a health probe")
	}
}
