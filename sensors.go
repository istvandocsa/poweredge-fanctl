package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, name, args...).Output()
	return string(out), err
}

func readMilli(path string) (float64, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	v, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false
	}
	return float64(v) / 1000, true
}

// HwmonDevice is one /sys/class/hwmon/hwmonN with temperature inputs.
type HwmonDevice struct {
	Path, Name, Device string
}

// listHwmon returns every hwmon device that has at least one temperature input.
func listHwmon() []HwmonDevice {
	var out []HwmonDevice
	dirs, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	for _, h := range dirs {
		in, _ := filepath.Glob(h + "/temp*_input")
		if len(in) == 0 {
			continue
		}
		b, err := os.ReadFile(h + "/name")
		if err != nil {
			continue
		}
		name := strings.TrimSpace(string(b))
		dev := name
		if p, err := filepath.EvalSymlinks(h + "/device"); err == nil {
			dev = filepath.Base(p)
		}
		out = append(out, HwmonDevice{h, name, dev})
	}
	return out
}

// readHwmon returns the temperatures of hwmon devices whose name matches nameRe (and label labelRe),
// each with its own limit: tempN_max, else tempN_crit (0 = none). Sensor = "<device>/<label|tempN>".
func readHwmon(nameRe, labelRe string) ([]Reading, error) {
	nre, err := regexp.Compile("^(?:" + nameRe + ")$")
	if err != nil {
		return nil, err
	}
	var lre *regexp.Regexp
	if labelRe != "" {
		if lre, err = regexp.Compile(labelRe); err != nil {
			return nil, err
		}
	}
	now := float64(time.Now().Unix())
	var out []Reading
	for _, h := range listHwmon() {
		if !nre.MatchString(h.Name) {
			continue
		}
		inputs, _ := filepath.Glob(h.Path + "/temp*_input")
		for _, in := range inputs {
			base := strings.TrimSuffix(in, "_input")
			label := filepath.Base(base)
			if b, err := os.ReadFile(base + "_label"); err == nil {
				label = strings.TrimSpace(string(b))
			}
			if lre != nil && !lre.MatchString(label) {
				continue
			}
			t, ok := readMilli(in)
			if !ok { // e.g. an NVMe sub-sensor that answers EIO
				continue
			}
			limit, _ := readMilli(base + "_max")
			if limit <= 0 || limit > 150 {
				limit, _ = readMilli(base + "_crit")
			}
			if limit > 150 { // "no limit" placeholders (some drivers report 255 C or similar)
				limit = 0
			}
			out = append(out, Reading{h.Device + "/" + label, t, limit, now, t})
		}
	}
	return out, nil
}

var (
	sdrID      = regexp.MustCompile(`^Sensor ID\s*:\s*(.+?)\s*$`)
	sdrReading = regexp.MustCompile(`^\s*Sensor Reading\s*:\s*(-?\d+(?:\.\d+)?)`)
	sdrUNC     = regexp.MustCompile(`^\s*Upper non-critical\s*:\s*(-?\d+(?:\.\d+)?)`)
	sdrUC      = regexp.MustCompile(`^\s*Upper critical\s*:\s*(-?\d+(?:\.\d+)?)`)
)

// readIPMIAll returns every BMC temperature sensor (verbose SDR: reading + thresholds in one call).
// Sensor names carry the record id ("Temp (0xe)") because names repeat. Limit = upper non-critical,
// else upper critical.
func readIPMIAll(ipmitool string) ([]Reading, error) {
	out, err := runCmd(30*time.Second, ipmitool, "-v", "sdr", "type", "Temperature")
	if err != nil && out == "" {
		return nil, err
	}
	now := float64(time.Now().Unix())
	var rs []Reading
	var cur *Reading
	var unc, uc float64
	flush := func() {
		if cur != nil && cur.Temp != -999 {
			cur.Limit = unc
			if cur.Limit == 0 {
				cur.Limit = uc
			}
			rs = append(rs, *cur)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if m := sdrID.FindStringSubmatch(line); m != nil {
			flush()
			cur, unc, uc = &Reading{Sensor: m[1], Temp: -999, At: now}, 0, 0
			continue
		}
		if cur == nil {
			continue
		}
		if m := sdrReading.FindStringSubmatch(line); m != nil {
			cur.Temp, _ = strconv.ParseFloat(m[1], 64)
		} else if m := sdrUNC.FindStringSubmatch(line); m != nil {
			unc, _ = strconv.ParseFloat(m[1], 64)
		} else if m := sdrUC.FindStringSubmatch(line); m != nil {
			uc, _ = strconv.ParseFloat(m[1], 64)
		}
	}
	flush()
	return rs, nil
}

func filterReadings(rs []Reading, re string) ([]Reading, error) {
	rx, err := regexp.Compile(re)
	if err != nil {
		return nil, err
	}
	var out []Reading
	for _, r := range rs {
		if rx.MatchString(r.Sensor) {
			out = append(out, r)
		}
	}
	return out, nil
}

// delta builds "hot - cold" from two BMC sensors (exhaust - inlet = how much heat the airflow carries).
func delta(rs []Reading, hotRe, coldRe string) []Reading {
	hot, _ := filterReadings(rs, hotRe)
	cold, _ := filterReadings(rs, coldRe)
	if len(hot) == 0 || len(cold) == 0 {
		return nil
	}
	d := hot[0].Temp - cold[0].Temp
	return []Reading{{hot[0].Sensor + " - " + cold[0].Sensor, d, 0, hot[0].At, d}}
}

var (
	smartSAS   = regexp.MustCompile(`Current Drive Temperature:\s+(\d+) C`)
	smartTrip  = regexp.MustCompile(`Drive Trip Temperature:\s+(\d+) C`)
	smartSATA  = regexp.MustCompile(`(?m)^194 Temperature_Celsius.*?-\s+(\d+)`)
	smartNVMe  = regexp.MustCompile(`(?m)^Temperature:\s+(\d+) Celsius`)
	smartNWarn = regexp.MustCompile(`Warning\s+Comp\. Temp\. Threshold:\s+(\d+) Celsius`)
)

// readSmart returns a drive's temperature and its own limit (SAS trip / NVMe warning; 0 = unknown).
func readSmart(smartctl, dev string) (temp, limit float64, ok bool) {
	out, _ := runCmd(30*time.Second, smartctl, "-a", dev) // exit code is a bit mask: ignore it
	num := func(rx *regexp.Regexp) (float64, bool) {
		if m := rx.FindStringSubmatch(out); m != nil {
			v, _ := strconv.ParseFloat(m[1], 64)
			return v, true
		}
		return 0, false
	}
	if t, ok := num(smartSAS); ok {
		l, _ := num(smartTrip)
		return t, l, true
	}
	if t, ok := num(smartNVMe); ok {
		l, _ := num(smartNWarn)
		return t, l, true
	}
	if t, ok := num(smartSATA); ok {
		return t, 0, true
	}
	return 0, 0, false
}

var fanRPM = regexp.MustCompile(`^(\d+) RPM`)

// readFans returns the RPM of every fan the BMC reports.
func readFans(ipmitool string) map[string]int {
	rpm := map[string]int{}
	out, err := runCmd(20*time.Second, ipmitool, "sdr", "type", "Fan")
	if err != nil {
		return rpm
	}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Split(line, "|")
		if len(f) < 5 {
			continue
		}
		if m := fanRPM.FindStringSubmatch(strings.TrimSpace(f[4])); m != nil {
			v, _ := strconv.Atoi(m[1])
			rpm[strings.TrimSuffix(strings.TrimSpace(f[0]), " RPM")] = v
		}
	}
	return rpm
}

// Sensors keeps the last reading of every sensor per group; smartctl groups are read a few disks per
// cycle, in rotation; the BMC is read once per cycle for all ipmi/ipmi_delta groups.
type Sensors struct {
	cfg     *Config
	groups  map[string]Group
	exclude []*regexp.Regexp
	cache   map[string]map[string]Reading
	next    map[string]int
	log     func(string, ...any)
}

func NewSensors(cfg *Config, groups map[string]Group, logf func(string, ...any)) *Sensors {
	s := &Sensors{cfg: cfg, groups: groups, cache: map[string]map[string]Reading{}, next: map[string]int{}, log: logf}
	for _, e := range cfg.Auto.Exclude {
		if rx, err := regexp.Compile(e); err == nil {
			s.exclude = append(s.exclude, rx)
		} else {
			logf("exclude %q: %v", e, err)
		}
	}
	return s
}

func (s *Sensors) excluded(group, sensor string) bool {
	for _, rx := range s.exclude {
		if rx.MatchString(group + "/" + sensor) {
			return true
		}
	}
	return false
}

// SetGroups switches to a new set of groups (after rediscovery); readings of removed groups are dropped.
func (s *Sensors) SetGroups(groups map[string]Group) {
	s.groups = groups
	for name := range s.cache {
		if _, ok := groups[name]; !ok {
			delete(s.cache, name)
		}
	}
}

// Poll reads every group once and returns all cached readings (callers check freshness).
func (s *Sensors) Poll() map[string][]Reading {
	var bmc []Reading
	bmcRead := false
	for name, g := range s.groups {
		var rs []Reading
		var err error
		switch g.Source {
		case "hwmon":
			rs, err = readHwmon(g.HwmonName, g.LabelRegex)
		case "ipmi", "ipmi_delta":
			if !bmcRead {
				bmc, err = readIPMIAll(s.cfg.General.Ipmitool)
				bmcRead = true
			}
			if g.Source == "ipmi" {
				rs, _ = filterReadings(bmc, g.SdrRegex)
			} else {
				rs = delta(bmc, g.HotRegex, g.ColdRegex)
			}
		case "smartctl":
			for i := 0; i < g.PerCycle && i < len(g.Devices); i++ {
				d := g.Devices[s.next[name]%len(g.Devices)]
				s.next[name]++
				if t, l, ok := readSmart(s.cfg.General.Smartctl, d); ok {
					rs = append(rs, Reading{filepath.Base(d), t, l, float64(time.Now().Unix()), t})
				}
			}
		}
		if err != nil {
			s.log("sensor group %s: %v", name, err)
		}
		c := s.cache[name]
		if c == nil {
			c = map[string]Reading{}
			s.cache[name] = c
		}
		for _, r := range rs {
			if s.excluded(name, r.Sensor) {
				continue
			}
			r.Raw = r.Temp
			// exponential average over ~smooth_s: a sensor flickering by 1 C no longer moves the fans
			if prev, ok := c[r.Sensor]; ok && s.cfg.General.SmoothS > 0 && r.At-prev.At < s.cfg.General.StaleS {
				a := (r.At - prev.At) / s.cfg.General.SmoothS
				if a > 1 {
					a = 1
				}
				r.Temp = prev.Temp + a*(r.Raw-prev.Temp)
			}
			c[r.Sensor] = r
		}
	}
	out := map[string][]Reading{}
	for name, c := range s.cache {
		for _, r := range c {
			out[name] = append(out[name], r)
		}
	}
	return out
}
