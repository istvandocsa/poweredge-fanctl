package main

import (
	"fmt"
	"math"
	"sort"
)

// Point is one point of a fan curve: at Temp degrees C the group wants Percent fan speed.
type Point struct {
	Temp    float64
	Percent float64
}

// Interpolate returns the fan percentage for temperature t on a curve (linear between points,
// clamped to the first/last point outside the range).
func Interpolate(curve []Point, t float64) float64 {
	pts := append([]Point(nil), curve...)
	sort.Slice(pts, func(i, j int) bool { return pts[i].Temp < pts[j].Temp })
	if t <= pts[0].Temp {
		return pts[0].Percent
	}
	for i := 1; i < len(pts); i++ {
		if t <= pts[i].Temp {
			a, b := pts[i-1], pts[i]
			return a.Percent + (b.Percent-a.Percent)*(t-a.Temp)/(b.Temp-a.Temp)
		}
	}
	return pts[len(pts)-1].Percent
}

// Reading is one temperature of one sensor, with the sensor's own warning limit (0 = unknown) and the
// time it was read (unix seconds).
type Reading struct {
	Sensor string
	Temp   float64 // smoothed (exponential average, see Sensors): drives the fan demand
	Limit  float64
	At     float64
	Raw    float64 // latest raw value: the fail-safe checks max(Temp, Raw), never the average alone
}

// hot is the temperature the fail-safe looks at.
func (r Reading) hot() float64 { return math.Max(r.Temp, r.Raw) }

// GroupDemand is what one sensor group asks for in a cycle (its most demanding sensor).
type GroupDemand struct {
	Percent float64
	Sensor  string
	Temp    float64
	Limit   float64
}

// MarginDemand maps the headroom to a sensor's limit to a fan percentage: headroom >= start -> min,
// headroom <= full -> max, linear in between.
func MarginDemand(headroom, start, full, min, max float64) float64 {
	switch {
	case headroom >= start:
		return min
	case headroom <= full:
		return max
	}
	return min + (max-min)*(start-headroom)/(start-full)
}

// demand returns what one reading asks for, or failsafe=true with a reason.
func (g Group) demand(r Reading, minPct, maxPct float64) (pct float64, failsafe bool, why string) {
	if g.Mode == "margin" {
		limit := r.Limit
		if limit <= 0 {
			limit = g.DefaultLimit
		}
		if limit <= 0 {
			return minPct, false, "" // no limit known and no default: this sensor cannot drive the fans
		}
		if limit-r.hot() <= g.FailsafeMargin {
			return 0, true, fmt.Sprintf("%s at %.0f C, within %.0f C of its limit %.0f C", r.Sensor, r.hot(), g.FailsafeMargin, limit)
		}
		return MarginDemand(limit-r.Temp, g.StartMargin, g.FullMargin, minPct, maxPct), false, ""
	}
	if r.hot() >= g.Critical {
		return 0, true, fmt.Sprintf("%s at %.0f C >= critical %.0f C", r.Sensor, r.hot(), g.Critical)
	}
	return Interpolate(g.curve, r.Temp), false, ""
}

// Decide picks the fan percentage: every fresh reading gives a demand (curve or margin to its limit),
// the highest wins. ok=false means "hand control back to iDRAC" (a required group has no fresh reading,
// or a sensor reached its critical/fail-safe point); reason says why.
func Decide(readings map[string][]Reading, groups map[string]Group, now, staleS, minPct, maxPct float64) (pct float64, reason string, ok bool, demands map[string]GroupDemand) {
	demands = map[string]GroupDemand{}
	names := make([]string, 0, len(groups))
	for n := range groups {
		names = append(names, n)
	}
	sort.Strings(names) // deterministic reasons
	for _, name := range names {
		g := groups[name]
		var best *GroupDemand
		for _, r := range readings[name] {
			if now-r.At > staleS {
				continue
			}
			p, fs, why := g.demand(r, minPct, maxPct)
			if fs {
				return 0, name + "/" + why, false, demands
			}
			if best == nil || p > best.Percent {
				best = &GroupDemand{p, r.Sensor, r.Temp, r.Limit}
			}
		}
		if best == nil {
			if g.IsRequired() {
				return 0, fmt.Sprintf("no fresh reading for required group %q", name), false, demands
			}
			continue
		}
		demands[name] = *best
		if best.Percent > pct || reason == "" {
			pct, reason = best.Percent, fmt.Sprintf("%s/%s %.0f C", name, best.Sensor, best.Temp)
		}
	}
	return pct, reason, true, demands
}

// Smoother: up immediately, down only after the target stayed at least Deadband lower for DownDelayS, by
// at most DownStep percent per cycle. Current < 0 means "not in manual control yet".
type Smoother struct {
	Min, Max, DownStep, DownDelayS float64
	Deadband                       float64 // slow down only if the target is at least this much lower
	UpDeadband                     float64 // speed up only for a rise of at least this much (then at once)
	Current                        float64
	lowSince                       float64
}

// Next returns the percentage to apply this cycle.
func (s *Smoother) Next(target, now float64) int {
	target = math.Min(s.Max, math.Max(s.Min, target))
	if s.Current < 0 || target-s.Current >= s.UpDeadband && target > s.Current {
		s.Current, s.lowSince = math.Round(target), 0
		return int(s.Current)
	}
	if target >= s.Current { // a rise smaller than UpDeadband: hold
		s.lowSince = 0
		return int(s.Current)
	}
	if s.Current-target < s.Deadband { // small dips (a sensor toggling by 1 C) do not move the fans
		s.lowSince = 0
		return int(s.Current)
	}
	if s.lowSince == 0 {
		s.lowSince = now
	}
	if now-s.lowSince >= s.DownDelayS {
		s.Current = math.Round(math.Max(target, s.Current-s.DownStep))
	}
	return int(s.Current)
}

// Reset forgets the current speed (after iDRAC took over).
func (s *Smoother) Reset() { s.Current, s.lowSince = -1, 0 }
