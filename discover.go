package main

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// hwmon driver names -> group. Anything with temperature inputs that is not listed lands in "other"
// (except ignoredHwmon). Each sensor is judged by the headroom to its OWN limit (tempN_max/_crit).
var hwmonClasses = []struct{ group, re string }{
	{"cpu", `coretemp|k10temp|zenpower|cpu_thermal|fam15h_power`},
	{"nvme", `nvme`},
	{"disks_hwmon", `drivetemp`},
	{"gpu", `amdgpu|radeon|nouveau|i915|xe`},
	{"nic", `igb|ixgbe|i40e|ice|bnxt_en|mlx5.*|tg3|e1000e|atlantic|r8169|cxgb4|qede|sfc|txgbe|ngbe`},
	{"memory", `jc42|spd5118`},
	{"chipset", `pch_.*|intel_pch.*`},
}

// ACPI thermal zones on servers are usually fixed fake values; power meters have no temperatures.
var ignoredHwmon = regexp.MustCompile(`^(acpitz|power_meter)$`)

// Default margins (degrees C below each sensor's own limit): >= Start -> min %, <= Full -> max %,
// <= Failsafe -> hand back to iDRAC. DefaultLimit: for sensors that report none.
var defaultMargins = map[string]Margins{
	"cpu":         {Start: 35, Full: 10, Failsafe: 3},
	"nvme":        {Start: 25, Full: 6, Failsafe: 2}, // NVMe runs fine into the 70s; most warn at 70-85 C
	"disks":       {Start: 25, Full: 8, Failsafe: 3, DefaultLimit: 60},
	"disks_hwmon": {Start: 25, Full: 8, Failsafe: 3, DefaultLimit: 60},
	"gpu":         {Start: 30, Full: 8, Failsafe: 2},
	"nic":         {Start: 30, Full: 8, Failsafe: 2},
	"memory":      {Start: 30, Full: 8, Failsafe: 2},
	"chipset":     {Start: 30, Full: 8, Failsafe: 2},
	"other":       {Start: 30, Full: 8, Failsafe: 2},
	"bmc":         {Start: 20, Full: 5, Failsafe: 1}, // inlet/exhaust/CPU sensors of the BMC, their own thresholds
}

// Profile scales how much of each sensor's headroom may be used before the fans speed up. The
// fail-safe margins never change: every profile hands back to iDRAC at the same point.
type Profile struct {
	MarginScale float64 // x start/full margins: < 1 = run warmer (quieter), > 1 = keep more headroom
	MinPercent  float64 // fan floor
	Airflow     []Point // exhaust - inlet curve
}

var profiles = map[string]Profile{
	"quiet":    {MarginScale: 0.75, MinPercent: 12, Airflow: []Point{{18, 0}, {28, 50}, {33, 100}}},
	"balanced": {MarginScale: 1.0, MinPercent: 15, Airflow: []Point{{15, 0}, {25, 50}, {30, 100}}},
	"cool":     {MarginScale: 1.4, MinPercent: 25, Airflow: []Point{{12, 0}, {20, 50}, {25, 100}}},
}

func marginGroup(name string, src Group, auto Auto, prof Profile) Group {
	m := defaultMargins[name]
	m.Start *= prof.MarginScale
	m.Full *= prof.MarginScale
	if m.Full <= m.Failsafe {
		m.Full = m.Failsafe + 1
	}
	if o, ok := auto.Margins[name]; ok {
		if o.Start != 0 {
			m.Start = o.Start
		}
		if o.Full != 0 {
			m.Full = o.Full
		}
		if o.Failsafe != 0 {
			m.Failsafe = o.Failsafe
		}
		if o.DefaultLimit != 0 {
			m.DefaultLimit = o.DefaultLimit
		}
	}
	src.Mode, src.StartMargin, src.FullMargin, src.FailsafeMargin, src.DefaultLimit = "margin", m.Start, m.Full, m.Failsafe, m.DefaultLimit
	req := false
	for _, r := range auto.Required {
		if r == name {
			req = true
		}
	}
	src.Required = &req
	return src
}

// physicalDisks returns /dev/<name> for every real disk that has no hwmon of its own (SAS, SATA without
// drivetemp): has a device link, not removable, not NVMe (hwmon), not zvol/loop/dm/md/rbd/zram/nbd.
func physicalDisks() []string {
	virtual := regexp.MustCompile(`^(loop|zd|dm-|md|rbd|zram|nbd|sr|ram|nvme)`)
	var out []string
	blocks, _ := filepath.Glob("/sys/block/*")
	for _, b := range blocks {
		n := filepath.Base(b)
		if virtual.MatchString(n) {
			continue
		}
		if _, err := os.Stat(b + "/device"); err != nil {
			continue
		}
		if r, _ := os.ReadFile(b + "/removable"); strings.TrimSpace(string(r)) == "1" {
			continue
		}
		if hw, _ := filepath.Glob(b + "/device/hwmon*"); len(hw) > 0 { // drivetemp covers it
			continue
		}
		out = append(out, "/dev/"+n)
	}
	sort.Strings(out)
	return out
}

// Discover builds the groups for this machine. Explicit [groups] with the same name replace a
// discovered one; returns the groups and a human-readable inventory for the log.
func Discover(cfg *Config, ipmiOK bool) (map[string]Group, []string) {
	groups := map[string]Group{}
	prof := profiles[cfg.Profile]
	var inv []string
	auto := cfg.Auto
	if auto.Required == nil {
		auto.Required = []string{"cpu"}
	}
	if boolOr(auto.Enabled, true) {
		taken := map[string]bool{}
		for _, c := range hwmonClasses {
			rx := regexp.MustCompile("^(?:" + c.re + ")$")
			var names []string
			for _, h := range listHwmon() {
				if rx.MatchString(h.Name) {
					names = append(names, h.Device)
					taken[h.Path] = true
				}
			}
			if len(names) > 0 {
				groups[c.group] = marginGroup(c.group, Group{Source: "hwmon", HwmonName: c.re}, auto, prof)
				inv = append(inv, c.group+": "+strings.Join(names, ", "))
			}
		}
		var other []string
		var otherNames []string
		for _, h := range listHwmon() {
			if !taken[h.Path] && !ignoredHwmon.MatchString(h.Name) {
				other = append(other, regexp.QuoteMeta(h.Name))
				otherNames = append(otherNames, h.Name+"("+h.Device+")")
			}
		}
		if len(other) > 0 {
			groups["other"] = marginGroup("other", Group{Source: "hwmon", HwmonName: strings.Join(other, "|")}, auto, prof)
			inv = append(inv, "other: "+strings.Join(otherNames, ", "))
		}
		if boolOr(auto.Disks, true) {
			if d := physicalDisks(); len(d) > 0 {
				groups["disks"] = marginGroup("disks", Group{Source: "smartctl", Devices: d, PerCycle: 2}, auto, prof)
				inv = append(inv, "disks (smartctl): "+strings.Join(d, " "))
			}
		}
		if ipmiOK {
			groups["bmc"] = marginGroup("bmc", Group{Source: "ipmi", SdrRegex: "."}, auto, prof)
			inv = append(inv, "bmc: all IPMI temperature sensors")
			if boolOr(auto.Airflow, true) {
				no := false
				groups["airflow"] = Group{Source: "ipmi_delta", HotRegex: "(?i)exhaust", ColdRegex: "(?i)inlet",
					Mode: "curve", curve: prof.Airflow, Critical: prof.Airflow[len(prof.Airflow)-1].Temp + 5, Required: &no}
				inv = append(inv, "airflow: exhaust - inlet")
			}
		}
	}
	for name, g := range cfg.Groups {
		groups[name] = g
		inv = append(inv, name+": explicit ("+g.Source+", "+g.Mode+")")
	}
	sort.Strings(inv)
	return groups, inv
}
