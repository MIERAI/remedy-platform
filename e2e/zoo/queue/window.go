package main

import (
	"fmt"
	"time"
)

// Window is a daily time-of-day window (it may wrap past midnight), e.g. 22:00-08:00 in one time zone.
type Window struct {
	start, end int // minutes since midnight
	loc        *time.Location
}

func ParseWindow(start, end, tz string) (Window, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return Window{}, err
	}
	s, err := parseHM(start)
	if err != nil {
		return Window{}, err
	}
	e, err := parseHM(end)
	if err != nil {
		return Window{}, err
	}
	if s == e {
		return Window{}, fmt.Errorf("start and end are equal")
	}
	return Window{s, e, loc}, nil
}

func parseHM(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("time %q: want HH:MM", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Contains: t lies inside the window.
func (w Window) Contains(t time.Time) bool {
	l := t.In(w.loc)
	m := l.Hour()*60 + l.Minute()
	if w.start < w.end {
		return m >= w.start && m < w.end
	}
	return m >= w.start || m < w.end
}

// Overlap: how much of [a, b] lies inside the window.
func (w Window) Overlap(a, b time.Time) time.Duration {
	if !b.After(a) {
		return 0
	}
	var total time.Duration
	d := a.In(w.loc)
	day := time.Date(d.Year(), d.Month(), d.Day()-1, 0, 0, 0, 0, w.loc)
	for ; day.Before(b); day = day.AddDate(0, 0, 1) {
		ws := day.Add(time.Duration(w.start) * time.Minute)
		we := day.Add(time.Duration(w.end) * time.Minute)
		if w.end <= w.start {
			we = we.AddDate(0, 0, 1)
		}
		lo, hi := maxTime(a, ws), minTime(b, we)
		if hi.After(lo) {
			total += hi.Sub(lo)
		}
	}
	return total
}

// Class names where an interval fell: night (all inside), day (none inside), mixed.
func (w Window) Class(a, b time.Time) string {
	o := w.Overlap(a, b)
	switch {
	case !b.After(a):
		if w.Contains(a) {
			return "night"
		}
		return "day"
	case o == 0:
		return "day"
	case o >= b.Sub(a)-time.Second:
		return "night"
	}
	return "mixed"
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
