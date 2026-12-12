package followup

import (
	"fmt"
	"strings"
	"time"
)

// Relative dates are anchored to the encounter, never to a retry's wall clock.
// Absolute dates without timezone are interpreted in the encounter's timezone
// (hospital local time), falling back to Asia/Shanghai.
func resolveContactTime(value, recordedAt string) (time.Time, error) {
	loc := hospitalLocalLocation()
	if anchor, err := time.Parse(time.RFC3339, recordedAt); err == nil {
		loc = anchor.Location()
	}
	if absolute, err := parseContactTime(value); err == nil {
		return time.Date(absolute.Year(), absolute.Month(), absolute.Day(), absolute.Hour(), absolute.Minute(), absolute.Second(), 0, loc), nil
	}
	offsets := map[string]int{"今天": 0, "明天": 1, "后天": 2, "三天后": 3, "一周后": 7, "7天后": 7, "两周后": 14, "14天后": 14}
	days, ok := offsets[strings.TrimSpace(value)]
	if !ok {
		if strings.TrimSpace(value) == "医院默认" || strings.TrimSpace(value) == "默认" {
			return hospitalDefaultContactTime(recordedAt)
		}
		return time.Time{}, fmt.Errorf("ambiguous contact time %q", value)
	}
	anchor, err := time.Parse(time.RFC3339, recordedAt)
	if err != nil {
		return time.Time{}, fmt.Errorf("relative date requires valid recorded_at: %w", err)
	}
	return time.Date(anchor.Year(), anchor.Month(), anchor.Day()+days, 10, 0, 0, 0, anchor.Location()), nil
}

// hospitalLocalLocation returns the hospital local timezone (Asia/Shanghai),
// used whenever the encounter does not provide its own zone.
func hospitalLocalLocation() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.Local
}

func hospitalDefaultContactTime(recordedAt string) (time.Time, error) {
	anchor, err := time.Parse(time.RFC3339, recordedAt)
	if err != nil {
		return time.Time{}, err
	}
	// 医院默认规则：下一个工作日 10:00；周末顺延至周一。
	d := anchor.AddDate(0, 0, 1)
	for d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
		d = d.AddDate(0, 0, 1)
	}
	return time.Date(d.Year(), d.Month(), d.Day(), 10, 0, 0, 0, d.Location()), nil
}
