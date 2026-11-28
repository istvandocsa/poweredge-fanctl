package main

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// Config is the TOML file (see fanctl.example.toml). Everything is optional: with an empty file the
// daemon discovers all sensors (see discover.go) and runs dry.
type Config struct {
	Profile string           `toml:"profile"` // quiet | balanced (default) | cool - the one knob most users need
	General General          `toml:"general"`
	Auto    Auto             `toml:"auto"`
	Groups  map[string]Group `toml:"groups"` // explicit groups; same name as a discovered group = replaces it
}

// General settings; zero values are replaced by defaults in Load.
type General struct {
	IntervalS   float64 `toml:"interval_s"`   // one control cycle
	StaleS      float64 `toml:"stale_s"`      // a reading older than this does not count
	MinPercent  float64 `toml:"min_percent"`  // never below (some fans stall at very low duty)
	MaxPercent  float64 `toml:"max_percent"`  // never above
	DownDelayS  float64 `toml:"down_delay_s"` // target must stay lower this long before slowing down
	DownStep    float64 `toml:"down_step"`    // percent per cycle when slowing down
	Deadband    float64 `toml:"deadband"`     // percent: smaller dips of the target do not slow the fans
	UpDeadband  float64 `toml:"up_deadband"`  // percent: smaller rises do not speed the fans up
	SmoothS     float64 `toml:"smooth_s"`     // seconds: exponential average of each sensor (fail-safe uses raw)
	ReassertS   float64 `toml:"reassert_s"`   // re-send manual mode + speed (a BMC reset returns to auto)
	RediscoverS float64 `toml:"rediscover_s"` // look for added/removed hardware this often
	MetricsFile string  `toml:"metrics_file"` // Prometheus textfile ("" = off)
	DryRun      *bool   `toml:"dry_run"`      // never write to the BMC (default TRUE: switch it off on purpose)
	Ipmitool    string  `toml:"ipmitool"`     // path, default "ipmitool"
	Smartctl    string  `toml:"smartctl"`     // path, default "smartctl"
}

// Auto controls discovery.
type Auto struct {
	Enabled  *bool              `toml:"enabled"`  // default true
	Exclude  []string           `toml:"exclude"`  // regexps on "<group>/<sensor>" to ignore
	Disks    *bool              `toml:"disks"`    // smartctl for physical disks without hwmon (default true)
	Airflow  *bool              `toml:"airflow"`  // exhaust - inlet group from the BMC (default true)
	Margins  map[string]Margins `toml:"margins"`  // per discovered group: override the default margins
	Required []string           `toml:"required"` // discovered groups that must report (default: cpu)
}

// Margins (degrees C below a sensor's own limit): >= Start -> min %, <= Full -> max %, <= Failsafe -> iDRAC.
type Margins struct {
	Start, Full, Failsafe, DefaultLimit float64
}

// Group is one set of sensors with one rule (curve on absolute temperatures, or margin to each sensor's limit).
type Group struct {
	Source     string   `toml:"source"`      // hwmon | ipmi | smartctl | ipmi_delta
	HwmonName  string   `toml:"hwmon_name"`  // hwmon: regexp on /sys/class/hwmon/*/name
	LabelRegex string   `toml:"label_regex"` // hwmon: only sensors whose label matches (optional)
	SdrRegex   string   `toml:"sdr_regex"`   // ipmi: regexp on the BMC sensor name
	HotRegex   string   `toml:"hot_regex"`   // ipmi_delta: e.g. "^Exhaust Temp$"
	ColdRegex  string   `toml:"cold_regex"`  // ipmi_delta: e.g. "^Inlet Temp$"
	Devices    []string `toml:"devices"`     // smartctl: device paths/globs
	PerCycle   int      `toml:"per_cycle"`   // smartctl: disks read per cycle (they are slow)

	Mode           string      `toml:"mode"`         // curve (default) | margin
	Curve          [][]float64 `toml:"curve"`        // curve: [[temp, percent], ...]
	Critical       float64     `toml:"critical"`     // curve: at or above -> iDRAC
	StartMargin    float64     `toml:"start_margin"` // margin mode, see Margins
	FullMargin     float64     `toml:"full_margin"`
	FailsafeMargin float64     `toml:"failsafe_margin"`
	DefaultLimit   float64     `toml:"default_limit"` // margin mode: for sensors that report no limit
	Required       *bool       `toml:"required"`      // default true for explicit groups

	curve []Point
}

// IsRequired defaults to true.
func (g Group) IsRequired() bool { return g.Required == nil || *g.Required }

func boolOr(p *bool, d bool) bool {
	if p == nil {
		return d
	}
	return *p
}

// Load reads and validates the configuration (a missing file = all defaults).
func Load(path string) (*Config, error) {
	var c Config
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if _, err := toml.Decode(string(b), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	g := &c.General
	def := func(v *float64, d float64) {
		if *v == 0 {
			*v = d
		}
	}
	if c.Profile == "" {
		c.Profile = "balanced"
	}
	prof, ok := profiles[c.Profile]
	if !ok {
		return nil, fmt.Errorf("%s: profile must be quiet, balanced or cool", path)
	}
	def(&g.IntervalS, 15)
	def(&g.StaleS, 180)
	def(&g.MinPercent, prof.MinPercent)
	def(&g.RediscoverS, 600)
	def(&g.MaxPercent, 100)
	def(&g.DownDelayS, 300)
	def(&g.DownStep, 2)
	def(&g.Deadband, 5)
	def(&g.UpDeadband, 2)
	def(&g.SmoothS, 90)
	def(&g.ReassertS, 300)
	if g.Ipmitool == "" {
		g.Ipmitool = "ipmitool"
	}
	if g.Smartctl == "" {
		g.Smartctl = "smartctl"
	}
	for name, grp := range c.Groups {
		if err := grp.validate(name); err != nil {
			return nil, err
		}
		c.Groups[name] = grp
	}
	return &c, nil
}

func (grp *Group) validate(name string) error {
	switch grp.Source {
	case "hwmon", "ipmi", "smartctl", "ipmi_delta":
	default:
		return fmt.Errorf("group %s: source must be hwmon, ipmi, smartctl or ipmi_delta", name)
	}
	if grp.Mode == "" {
		grp.Mode = "curve"
	}
	switch grp.Mode {
	case "curve":
		if len(grp.Curve) == 0 || grp.Critical == 0 {
			return fmt.Errorf("group %s: curve mode needs curve and critical", name)
		}
		grp.curve = nil
		for _, p := range grp.Curve {
			if len(p) != 2 || p[1] < 0 || p[1] > 100 {
				return fmt.Errorf("group %s: curve points are [temp, percent 0..100]", name)
			}
			grp.curve = append(grp.curve, Point{p[0], p[1]})
		}
	case "margin":
		if grp.StartMargin <= grp.FullMargin || grp.FullMargin <= grp.FailsafeMargin {
			return fmt.Errorf("group %s: margins must be start > full > failsafe", name)
		}
	default:
		return fmt.Errorf("group %s: mode must be curve or margin", name)
	}
	if grp.PerCycle == 0 {
		grp.PerCycle = 2
	}
	return nil
}
