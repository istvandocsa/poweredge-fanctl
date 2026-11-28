// poweredge-fanctl - temperature-curve fan control for Dell PowerEdge servers (iDRAC 6/7/8: R710, R720,
// R730, ...).
//
// With any non-Dell PCIe card (HBA, NVMe adapter, GPU) iDRAC runs the fans near maximum because it cannot
// read the card's temperature. This daemon takes manual control over IPMI and sets one fan speed from
// several sensor groups (CPU, NVMe, disks, inlet/exhaust), each with its own curve; the group that needs
// the most wins. It hands control back to iDRAC whenever it cannot vouch for the result: a required group
// without a fresh reading, a sensor at its group's critical temperature, a failed IPMI write, SIGTERM, an
// error. The systemd unit adds ExecStopPost (crash, kill -9) and a watchdog (hung loop).
//
// Usage: poweredge-fanctl [-config /etc/poweredge-fanctl.toml] [-dry-run] [-once] [-version]
package main

import (
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	ipmiManual = "raw 0x30 0x30 0x01 0x00"
	ipmiAuto   = "raw 0x30 0x30 0x01 0x01"
	ipmiSpeed  = "raw 0x30 0x30 0x02 0xff 0x%02x"
)

var version = "dev" // set by the release build

func logf(format string, a ...any) { fmt.Printf(format+"\n", a...) } // journald adds the timestamp

// Fans talks to the BMC. In dry-run it only logs.
type Fans struct {
	ipmitool   string
	dryRun     bool
	mode       string // unknown | manual | automatic
	pct        int
	lastAssert time.Time
}

func (f *Fans) ipmi(args string) bool {
	if f.dryRun {
		return true
	}
	out, err := runCmd(15*time.Second, f.ipmitool, strings.Fields(args)...)
	if err != nil {
		logf("ipmitool %s failed: %v %s", args, err, strings.TrimSpace(out))
		return false
	}
	return true
}

func (f *Fans) suffix() string {
	if f.dryRun {
		return " [dry-run]"
	}
	return ""
}

// Automatic hands fan control back to iDRAC.
func (f *Fans) Automatic(reason string) {
	if f.mode != "automatic" {
		logf("-> iDRAC automatic (%s)%s", reason, f.suffix())
	}
	f.ipmi(ipmiAuto)
	f.mode, f.pct = "automatic", -1
}

// Set puts the fans into manual mode at pct; it re-sends every reassert period even if unchanged.
func (f *Fans) Set(pct int, reason string, reassert time.Duration) bool {
	if f.mode == "manual" && pct == f.pct && time.Since(f.lastAssert) < reassert {
		return true
	}
	if pct != f.pct || f.mode != "manual" {
		prev := "-"
		if f.mode == "manual" {
			prev = fmt.Sprint(f.pct)
		}
		logf("fans %s -> %d %% (%s)%s", prev, pct, reason, f.suffix())
	}
	if !f.ipmi(ipmiManual) || !f.ipmi(fmt.Sprintf(ipmiSpeed, pct)) {
		return false
	}
	f.mode, f.pct, f.lastAssert = "manual", pct, time.Now()
	return true
}

// sdNotify sends a message to systemd (Type=notify, WatchdogSec); no-op outside systemd.
func sdNotify(msg string) {
	addr := os.Getenv("NOTIFY_SOCKET")
	if addr == "" {
		return
	}
	if strings.HasPrefix(addr, "@") {
		addr = "\x00" + addr[1:]
	}
	c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: addr, Net: "unixgram"})
	if err != nil {
		return
	}
	defer c.Close()
	c.Write([]byte(msg))
}

func writeMetrics(path string, readings map[string][]Reading, demands map[string]GroupDemand, rpm map[string]int,
	target float64, auto bool, applied int, dryRun bool) {
	if path == "" {
		return
	}
	var b strings.Builder
	b.WriteString("# HELP fanctl_temperature_celsius sensor readings used by poweredge-fanctl\n# TYPE fanctl_temperature_celsius gauge\n")
	for g, rs := range readings {
		for _, r := range rs {
			fmt.Fprintf(&b, "fanctl_temperature_celsius{group=%q,sensor=%q} %.1f\n", g, r.Sensor, r.Temp)
		}
	}
	b.WriteString("# HELP fanctl_group_demand_percent fan speed each group asks for\n# TYPE fanctl_group_demand_percent gauge\n")
	for g, d := range demands {
		fmt.Fprintf(&b, "fanctl_group_demand_percent{group=%q} %.1f\n", g, d.Percent)
	}
	b.WriteString("# TYPE fanctl_fan_rpm gauge\n")
	for f, v := range rpm {
		fmt.Fprintf(&b, "fanctl_fan_rpm{fan=%q} %d\n", f, v)
	}
	boolf := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	if auto {
		target, applied = -1, -1
	}
	fmt.Fprintf(&b, "# TYPE fanctl_target_percent gauge\nfanctl_target_percent %.1f\n", target)
	fmt.Fprintf(&b, "# TYPE fanctl_applied_percent gauge\nfanctl_applied_percent %d\n", applied)
	fmt.Fprintf(&b, "# TYPE fanctl_automatic_mode gauge\nfanctl_automatic_mode %d\n", boolf(auto))
	fmt.Fprintf(&b, "# TYPE fanctl_dry_run gauge\nfanctl_dry_run %d\n", boolf(dryRun))
	fmt.Fprintf(&b, "# TYPE fanctl_last_cycle_timestamp_seconds gauge\nfanctl_last_cycle_timestamp_seconds %d\n", time.Now().Unix())
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o644); err == nil {
		os.Rename(tmp, path)
	}
}

func main() {
	cfgPath := flag.String("config", "/etc/poweredge-fanctl.toml", "configuration file")
	dryFlag := flag.Bool("dry-run", false, "never write to the BMC, only log decisions")
	once := flag.Bool("once", false, "one cycle: print the decision and exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("poweredge-fanctl", version)
		return
	}

	cfg, err := Load(*cfgPath)
	if err != nil {
		logf("config: %v", err)
		os.Exit(2)
	}
	g := cfg.General
	// dry-run unless the config says dry_run = false on purpose; -once is a look, never a change
	fans := &Fans{ipmitool: g.Ipmitool, dryRun: boolOr(g.DryRun, true) || *dryFlag || *once, mode: "unknown", pct: -1}
	_, ipmiErr := runCmd(20*time.Second, g.Ipmitool, "sdr", "type", "Temperature")
	groups, inventory := Discover(cfg, ipmiErr == nil)
	if len(groups) == 0 {
		logf("no sensors found (and no [groups] configured)")
		os.Exit(2)
	}
	for _, l := range inventory {
		logf("found %s", l)
	}
	if ipmiErr != nil {
		logf("IPMI not usable (%v): no BMC sensors, and fan writes will fail -> iDRAC keeps control", ipmiErr)
	}
	sensors := NewSensors(cfg, groups, logf)
	sm := &Smoother{Min: g.MinPercent, Max: g.MaxPercent, DownStep: g.DownStep, DownDelayS: g.DownDelayS, Deadband: g.Deadband, UpDeadband: g.UpDeadband, Current: -1}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	defer func() { // any panic: hand back to iDRAC, then let systemd restart us
		if r := recover(); r != nil {
			logf("panic: %v", r)
			fans.Automatic("panic")
			os.Exit(1)
		}
	}()

	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names)
	mode := ""
	if fans.dryRun {
		mode = ", DRY-RUN (no BMC writes)"
	}
	logf("poweredge-fanctl %s: profile %s, groups %s, every %.0f s%s", version, cfg.Profile, strings.Join(names, ", "), g.IntervalS, mode)
	lastDiscover := time.Now()
	sdNotify("READY=1")

	ticker := time.NewTicker(time.Duration(g.IntervalS * float64(time.Second)))
	defer ticker.Stop()
	for {
		if time.Since(lastDiscover) >= time.Duration(g.RediscoverS*float64(time.Second)) {
			lastDiscover = time.Now()
			_, ipmiErr := runCmd(20*time.Second, g.Ipmitool, "sdr", "type", "Temperature")
			if ng, ninv := Discover(cfg, ipmiErr == nil); len(ng) > 0 && strings.Join(ninv, "\n") != strings.Join(inventory, "\n") {
				old := map[string]bool{}
				for _, l := range inventory {
					old[l] = true
				}
				for _, l := range ninv {
					if !old[l] {
						logf("hardware change: now %s", l)
					}
					delete(old, l)
				}
				for l := range old {
					logf("hardware change: gone %s", l)
				}
				groups, inventory = ng, ninv
				sensors.SetGroups(groups)
			}
		}
		now := float64(time.Now().Unix())
		readings := sensors.Poll()
		target, reason, ok, demands := Decide(readings, groups, now, g.StaleS, g.MinPercent, g.MaxPercent)
		applied := -1
		if !ok {
			fans.Automatic(reason)
			sm.Reset()
		} else {
			applied = sm.Next(target, now)
			if !fans.Set(applied, reason, time.Duration(g.ReassertS*float64(time.Second))) {
				fans.Automatic("IPMI write failed")
				sm.Reset()
				applied = -1
			}
		}
		writeMetrics(g.MetricsFile, readings, demands, readFans(g.Ipmitool), target, !ok, applied, fans.dryRun)
		if *once {
			var parts []string
			for _, n := range names {
				if d, has := demands[n]; has {
					lim := "no limit"
					if d.Limit > 0 {
						lim = fmt.Sprintf("limit %.0f C", d.Limit)
					}
					parts = append(parts, fmt.Sprintf("%-11s %5.1f%%  %s %.0f C (%s)", n, d.Percent, d.Sensor, d.Temp, lim))
				}
			}
			fmt.Printf("decision: ok=%v target %.1f %% applied %d %% (%s)\n  %s\n", ok, target, applied, reason, strings.Join(parts, "\n  "))
			return
		}
		sdNotify("WATCHDOG=1")
		select {
		case s := <-sig:
			fans.Automatic("signal " + s.String())
			return
		case <-ticker.C:
		}
	}
}
