package main

import (
	"strings"
	"testing"
)

var curve = []Point{{40, 15}, {55, 25}, {65, 40}, {75, 60}}

func TestInterpolate(t *testing.T) {
	for _, c := range []struct{ t, want float64 }{
		{20, 15}, {40, 15}, {47.5, 20}, {55, 25}, {60, 32.5}, {75, 60}, {90, 60},
	} {
		if got := Interpolate(curve, c.t); got != c.want {
			t.Errorf("Interpolate(%v) = %v, want %v", c.t, got, c.want)
		}
	}
	if got := Interpolate([]Point{{65, 40}, {40, 15}}, 52.5); got != 27.5 {
		t.Errorf("unsorted curve: got %v", got)
	}
}

func groups() map[string]Group {
	no := false
	return map[string]Group{
		"cpu":  {Mode: "curve", Critical: 85, curve: curve},
		"nvme": {Mode: "curve", Critical: 75, curve: []Point{{45, 15}, {65, 45}}},
		"hdd":  {Mode: "curve", Critical: 55, curve: []Point{{35, 15}, {50, 60}}, Required: &no},
	}
}

func TestDecideHighestWins(t *testing.T) {
	r := map[string][]Reading{
		"cpu":  {{"pkg0", 47.5, 0, 100, 0}, {"pkg1", 40, 0, 100, 0}},
		"nvme": {{"nvme0", 55, 0, 100, 0}},
	}
	pct, reason, ok, d := Decide(r, groups(), 100, 60, 15, 100)
	if !ok || pct != 30 || !strings.HasPrefix(reason, "nvme/nvme0") {
		t.Fatalf("got %v %q %v", pct, reason, ok)
	}
	if d["cpu"].Percent != 20 || d["cpu"].Sensor != "pkg0" {
		t.Errorf("cpu demand %+v", d["cpu"])
	}
	if _, has := d["hdd"]; has {
		t.Errorf("optional group without readings must be skipped")
	}
}

func TestDecideFailSafe(t *testing.T) {
	g := groups()
	if _, why, ok, _ := Decide(map[string][]Reading{"nvme": {{"n", 50, 0, 100, 0}}}, g, 100, 60, 15, 100); ok || !strings.Contains(why, `"cpu"`) {
		t.Errorf("missing required group must fail safe: %v %q", ok, why)
	}
	stale := map[string][]Reading{"cpu": {{"pkg0", 50, 0, 10, 0}}, "nvme": {{"n", 50, 0, 100, 0}}}
	if _, _, ok, _ := Decide(stale, g, 100, 60, 15, 100); ok {
		t.Errorf("stale required group must fail safe")
	}
	hot := map[string][]Reading{"cpu": {{"pkg0", 50, 0, 100, 0}}, "nvme": {{"n", 50, 0, 100, 0}}, "hdd": {{"sdc", 55, 0, 100, 0}}}
	if _, why, ok, _ := Decide(hot, g, 100, 60, 15, 100); ok || !strings.Contains(why, "critical") {
		t.Errorf("critical (even optional group) must fail safe: %v %q", ok, why)
	}
}

func TestSmoother(t *testing.T) {
	s := &Smoother{Min: 12, Max: 100, DownStep: 3, DownDelayS: 60, Current: -1}
	steps := []struct {
		target, now float64
		want        int
	}{
		{5, 0, 12},   // clamped to min
		{40, 10, 40}, // up immediately
		{20, 20, 40}, // lower target: wait
		{20, 70, 40}, // still < 60 s
		{20, 80, 37}, // now down by 3
		{20, 90, 34},
		{50, 100, 50},   // up again immediately
		{150, 110, 100}, // clamped to max
	}
	for i, st := range steps {
		if got := s.Next(st.target, st.now); got != st.want {
			t.Fatalf("step %d: Next(%v, %v) = %v, want %v", i, st.target, st.now, got, st.want)
		}
	}
	s.Reset()
	if got := s.Next(20, 200); got != 20 {
		t.Errorf("after reset: %v", got)
	}
}

func TestMarginMode(t *testing.T) {
	g := Group{Mode: "margin", StartMargin: 30, FullMargin: 8, FailsafeMargin: 2, DefaultLimit: 60}
	groups := map[string]Group{"nvme": g}
	// Samsung 970: limit 84.85 (its own tempN_max), 62 C -> headroom 22.85 -> 15 + 85*(30-22.85)/22
	r := map[string][]Reading{"nvme": {{"nvme2", 62, 84.85, 100, 0}, {"nvme1", 33, 99.85, 100, 0}}}
	pct, reason, ok, _ := Decide(r, groups, 100, 60, 15, 100)
	if !ok || pct < 42.5 || pct > 42.7 || !strings.Contains(reason, "nvme2") {
		t.Fatalf("got %v %q %v", pct, reason, ok)
	}
	// no limit reported: DefaultLimit 60 is used
	if p, _, _ := g.demand(Reading{"sdx", 45, 0, 100, 0}, 15, 100); p < 72.9 || p > 73 { // headroom 15 -> 15 + 85*15/22
		t.Errorf("default limit: %v", p)
	}
	// within failsafe margin of its limit -> iDRAC
	if _, why, ok, _ := Decide(map[string][]Reading{"nvme": {{"nvme2", 83.5, 84.85, 100, 0}}}, groups, 100, 60, 15, 100); ok || !strings.Contains(why, "limit") {
		t.Errorf("failsafe: %v %q", ok, why)
	}
	if MarginDemand(40, 30, 8, 15, 100) != 15 || MarginDemand(5, 30, 8, 15, 100) != 100 {
		t.Errorf("clamping")
	}
}

func TestProfiles(t *testing.T) {
	for _, name := range []string{"quiet", "balanced", "cool"} {
		p := profiles[name]
		g := marginGroup("nvme", Group{Source: "hwmon"}, Auto{}, p)
		if !(g.StartMargin > g.FullMargin && g.FullMargin > g.FailsafeMargin) {
			t.Errorf("%s: margins %v/%v/%v", name, g.StartMargin, g.FullMargin, g.FailsafeMargin)
		}
		if g.FailsafeMargin != defaultMargins["nvme"].Failsafe {
			t.Errorf("%s: failsafe must not depend on the profile", name)
		}
	}
	// same NVMe at 62 C / limit 84.85: quiet < balanced < cool
	r := Reading{"nvme2", 62, 84.85, 100, 0}
	var got []float64
	for _, name := range []string{"quiet", "balanced", "cool"} {
		g := marginGroup("nvme", Group{Source: "hwmon"}, Auto{}, profiles[name])
		p, _, _ := g.demand(r, profiles[name].MinPercent, 100)
		got = append(got, p)
	}
	if !(got[0] < got[1] && got[1] < got[2]) {
		t.Errorf("profiles not ordered: %v", got)
	}
}

func TestDeadband(t *testing.T) {
	// seen on an R730xd: an NVMe toggling 65/66 C made the target alternate 37/42 % -> 104 fan changes in 4 h
	s := &Smoother{Min: 15, Max: 100, DownStep: 3, DownDelayS: 60, Deadband: 5, Current: -1}
	s.Next(42, 0)
	for i, now := 1, 10.0; i < 30; i, now = i+1, now+15 {
		tgt := 42.0
		if i%2 == 1 {
			tgt = 37.5
		}
		if got := s.Next(tgt, now); got != 42 {
			t.Fatalf("cycle %d: %v - a dip smaller than the deadband must not move the fans", i, got)
		}
	}
	// a real drop (> deadband) still slows down after the delay
	s.Next(30, 1000)
	if got := s.Next(30, 1061); got != 39 {
		t.Errorf("real drop: %v", got)
	}
}

func TestUpDeadbandAndRawFailsafe(t *testing.T) {
	s := &Smoother{Min: 15, Max: 100, DownStep: 2, DownDelayS: 300, Deadband: 5, UpDeadband: 2, Current: -1}
	s.Next(40, 0)
	if got := s.Next(41.5, 15); got != 40 {
		t.Errorf("rise < up deadband must hold: %v", got)
	}
	if got := s.Next(43, 30); got != 43 {
		t.Errorf("rise >= up deadband must apply at once: %v", got)
	}
	// smoothed value is safe, the raw one is at the limit -> fail-safe anyway
	g := Group{Mode: "margin", StartMargin: 25, FullMargin: 6, FailsafeMargin: 2}
	if _, fs, _ := g.demand(Reading{Sensor: "n", Temp: 70, Limit: 85, At: 1, Raw: 83.5}, 15, 100); !fs {
		t.Errorf("fail-safe must use the raw temperature")
	}
}
