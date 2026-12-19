package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"dv/internal/config"
	"dv/internal/docker"
	"dv/internal/xdg"
)

// AutoStopIdleLabel sets a per-container idle window. Containers carrying it
// are eligible for 'dv idle-stop' even without a global --idle.
const AutoStopIdleLabel = "com.dv.auto-stop-idle"

// idleContainer is a running dv container with its idle-stop inputs.
type idleContainer struct {
	name         string
	idleAfter    time.Duration // 0 means not eligible for auto-stop
	execSessions int
	cpuPct       float64
	lastRequest  time.Time // most recent non-health HTTP request in the rails log
}

// busy reports whether anything looks like active use: a live exec session
// (dv run/enter/console or docker exec), a CPU sample at or above the
// threshold (builds, specs), or an HTTP request newer than the last busy
// mark. Health-check probes (/srv/status) are filtered out before
// lastRequest is computed, so background pings do not keep a container alive.
// A quiet rails/ember stack is idle on all three.
func (c idleContainer) busy(cpuThreshold float64, since time.Time) bool {
	return c.execSessions > 0 || c.cpuPct >= cpuThreshold || c.lastRequest.After(since)
}

// idleDecision is the outcome of one sample for one eligible container.
type idleDecision struct {
	name string
	idle time.Duration // time since last busy sample
	stop bool
}

// decideIdleStops updates lastBusy from the current sample and returns the
// containers whose idle time has passed their window. lastBusy is mutated.
func decideIdleStops(now time.Time, containers []idleContainer, lastBusy map[string]time.Time, cpuThreshold float64) []idleDecision {
	seen := map[string]bool{}
	var decisions []idleDecision
	for _, c := range containers {
		if c.idleAfter <= 0 {
			continue
		}
		seen[c.name] = true
		wasBusy := c.busy(cpuThreshold, lastBusy[c.name])
		if _, ok := lastBusy[c.name]; !ok {
			lastBusy[c.name] = now
			continue
		}
		if wasBusy {
			lastBusy[c.name] = now
			continue
		}
		idle := now.Sub(lastBusy[c.name])
		if idle < c.idleAfter {
			continue
		}
		decisions = append(decisions, idleDecision{name: c.name, idle: idle, stop: true})
	}
	for name := range lastBusy {
		if !seen[name] {
			delete(lastBusy, name)
		}
	}
	sort.SliceStable(decisions, func(i, j int) bool { return decisions[i].idle > decisions[j].idle })
	return decisions
}

// Seams for tests.
var (
	idleDiscover     = dockerIdleContainers
	idleLastBusyPath = func() (string, error) {
		dataDir, err := xdg.DataDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(dataDir, "idle-stop.json"), nil
	}
	idleStop = func(ctx context.Context, name string) error { return docker.StopContext(ctx, name, nil, nil) }
	idleNow  = time.Now
)

func loadIdleState() (map[string]time.Time, error) {
	path, err := idleLastBusyPath()
	if err != nil {
		return nil, err
	}
	state := map[string]time.Time{}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return state, nil
	}
	if err != nil {
		return nil, err
	}
	var raw map[string]time.Time
	if err := json.Unmarshal(data, &raw); err != nil {
		// A corrupt file is not worth failing over; start fresh.
		return state, nil
	}
	for k, v := range raw {
		if !v.IsZero() {
			state[k] = v
		}
	}
	return state, nil
}

func saveIdleState(state map[string]time.Time) error {
	path, err := idleLastBusyPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var idleStopCmd = &cobra.Command{
	Use:   "idle-stop",
	Short: "Stop dv containers that have been idle for a while",
	Long: `Stop running dv containers with no sign of active use for longer than
their idle window. A container is considered busy while it has an active exec
session (dv run, dv enter, dv console, docker exec), a CPU sample at or above
--cpu (builds, specs), or an HTTP request in its rails log newer than the last
sample. The /srv/status probes dv itself makes are ignored, so background
health checks do not keep a container alive; browsing the site does.

Containers are eligible when they carry the ` + AutoStopIdleLabel + ` label
(set by 'dv new --auto-stop-idle 2h') or when --idle is given, which applies
that window to every running dv container. A per-container label wins over
--idle. The selected and default agents and names given to --keep are never
stopped.

Without --watch this checks once and exits, so it can be run from cron. With
--watch it samples every --interval (default 1m) until interrupted. Without
--yes, only reports what it would stop. Idle tracking survives between runs in
the dv data directory.`,
	Args: cobra.NoArgs,
	RunE: runIdleStop,
}

func runIdleStop(cmd *cobra.Command, _ []string) error {
	idleRaw, _ := cmd.Flags().GetString("idle")
	var globalIdle time.Duration
	if strings.TrimSpace(idleRaw) != "" {
		var err error
		globalIdle, err = parseAge(idleRaw)
		if err != nil {
			return err
		}
	}
	interval, _ := cmd.Flags().GetDuration("interval")
	cpuThreshold, _ := cmd.Flags().GetFloat64("cpu")
	watch, _ := cmd.Flags().GetBool("watch")
	yes, _ := cmd.Flags().GetBool("yes")
	keep, _ := cmd.Flags().GetStringSlice("keep")

	configDir, err := xdg.ConfigDir()
	if err != nil {
		return err
	}
	cfg, err := config.LoadOrCreate(configDir)
	if err != nil {
		return err
	}
	skip := map[string]bool{}
	for _, name := range append([]string{currentAgentName(cfg), cfg.DefaultContainer}, keep...) {
		if name = strings.TrimSpace(name); name != "" {
			skip[name] = true
		}
	}

	state, err := loadIdleState()
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	sweep := func() error {
		containers, err := idleDiscover(cmd.Context())
		if err != nil {
			return err
		}
		eligible := make([]idleContainer, 0, len(containers))
		for _, c := range containers {
			if c.idleAfter == 0 && globalIdle > 0 {
				c.idleAfter = globalIdle
			}
			if c.idleAfter <= 0 || skip[c.name] {
				continue
			}
			eligible = append(eligible, c)
		}
		decisions := decideIdleStops(idleNow(), eligible, state, cpuThreshold)
		if len(decisions) == 0 {
			fmt.Fprintf(out, "No idle dv containers to stop\n")
			return saveIdleState(state)
		}
		if !yes {
			fmt.Fprintf(out, "Would stop (run with --yes):\n")
			for _, d := range decisions {
				fmt.Fprintf(out, "  %s  (idle %s)\n", d.name, humanIdle(d.idle))
			}
			return saveIdleState(state)
		}
		var failures []error
		stopped := 0
		for _, d := range decisions {
			if err := idleStop(cmd.Context(), d.name); err != nil {
				failures = append(failures, fmt.Errorf("%s: %w", d.name, err))
				continue
			}
			delete(state, d.name)
			stopped++
			fmt.Fprintf(out, "Stopped %s (idle %s)\n", d.name, humanIdle(d.idle))
		}
		if err := saveIdleState(state); err != nil {
			failures = append(failures, err)
		}
		fmt.Fprintf(out, "Stopped %d container(s)\n", stopped)
		return errors.Join(failures...)
	}

	if !watch {
		return sweep()
	}
	fmt.Fprintf(out, "Watching dv containers, sampling every %s (Ctrl-C to stop)\n", interval)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := sweep(); err != nil {
			fmt.Fprintf(cmd.ErrOrStderr(), "idle-stop: %v\n", err)
		}
		select {
		case <-cmd.Context().Done():
			return nil
		case <-ticker.C:
		}
	}
}

// dockerIdleContainers lists running dv containers with their idle windows,
// exec session counts and current CPU samples.
func dockerIdleContainers(ctx context.Context) ([]idleContainer, error) {
	out, err := exec.CommandContext(ctx, "docker", "ps",
		"--filter", "label=com.dv.owner=dv",
		"--format", "{{.Names}}\t{{.Label \""+AutoStopIdleLabel+"\"}}").Output()
	if err != nil {
		return nil, fmt.Errorf("docker ps: %w", err)
	}
	var names []string
	containers := []idleContainer{}
	windows := map[string]time.Duration{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line == "" {
			continue
		}
		name, raw, _ := strings.Cut(line, "\t")
		var idleAfter time.Duration
		if strings.TrimSpace(raw) != "" {
			idleAfter, err = parseAge(raw)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Ignoring %s: bad %s value %q: %v\n", name, AutoStopIdleLabel, raw, err)
				continue
			}
		}
		windows[name] = idleAfter
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, nil
	}

	cpu := idleCPUSamples(ctx, names)
	for _, name := range names {
		sessions, err := docker.ExecSessionsContext(ctx, name)
		execCount := 0
		if err == nil {
			execCount = len(sessions)
		}
		containers = append(containers, idleContainer{
			name:         name,
			idleAfter:    windows[name],
			execSessions: execCount,
			cpuPct:       cpu[name],
			lastRequest:  idleLastRequest(ctx, name),
		})
	}
	return containers, nil
}

// Rails request lines look like:
// Started GET "/srv/status" for 172.17.0.1 at 2026-12-19 20:03:40 +0000
var idleRequestLine = regexp.MustCompile(`Started (?:GET|POST|PUT|PATCH|DELETE|HEAD) "([^"]*)" for \S+ at (\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} [+-]\d{4})`)

const idleRequestTimeLayout = "2006-01-02 15:04:05 -0700"

// idleHealthPaths are requests dv infrastructure makes on its own; they say
// nothing about a human using the site. dv's own health probes hit
// /srv/status from the host, which would otherwise keep every container
// looking busy forever.
var idleHealthPaths = map[string]bool{
	"/srv/status": true,
	"/heartbeat":  true,
	"/up":         true,
}

// idleLastRequest tails the container's rails logs and returns the timestamp
// of the newest real request. rails.log captures stdout; development.log is
// the Rails logger. Log mtimes are useless (MiniScheduler writes every few
// seconds) and the logs are huge, so tail only the last chunk.
func idleLastRequest(ctx context.Context, name string) time.Time {
	var newest time.Time
	for _, path := range []string{
		"/var/www/discourse/log/rails.log",
		"/var/www/discourse/log/development.log",
	} {
		out, err := exec.CommandContext(ctx, "docker", "exec", name,
			"tail", "-c", "524288", path).Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			m := idleRequestLine.FindStringSubmatch(line)
			if m == nil || idleHealthPaths[m[1]] {
				continue
			}
			ts, err := time.Parse(idleRequestTimeLayout, m[2])
			if err != nil || !ts.After(newest) {
				continue
			}
			newest = ts
		}
	}
	return newest
}

// idleCPUSamples takes one non-streaming docker stats sample for the given
// containers. Unparseable or missing entries read as 0, which errs toward
// treating the container as idle only when stats are truly unavailable.
func idleCPUSamples(ctx context.Context, names []string) map[string]float64 {
	cpu := map[string]float64{}
	args := append([]string{"stats", "--no-stream", "--format", "{{.Name}}\t{{.CPUPerc}}"}, names...)
	out, err := exec.CommandContext(ctx, "docker", args...).Output()
	if err != nil {
		return cpu
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name, raw, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(raw), "%"), 64)
		if err != nil {
			continue
		}
		cpu[name] = v
	}
	return cpu
}

func init() {
	idleStopCmd.Flags().String("idle", "", "Idle window applied to dv containers without a "+AutoStopIdleLabel+" label (e.g. 2h, 90m, 1d)")
	idleStopCmd.Flags().Duration("interval", time.Minute, "Sampling interval for --watch")
	idleStopCmd.Flags().Float64("cpu", 5.0, "CPU percent at or above which a container counts as busy")
	idleStopCmd.Flags().Bool("watch", false, "Keep sampling until interrupted instead of checking once")
	idleStopCmd.Flags().Bool("yes", false, "Actually stop the containers (default only reports)")
	idleStopCmd.Flags().StringSlice("keep", nil, "Container names that are never auto-stopped (repeatable)")
}

// humanIdle formats an idle window with enough resolution for minute-scale
// testing; prune.go's humanAge only speaks in days and hours.
func humanIdle(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	default:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	}
}
