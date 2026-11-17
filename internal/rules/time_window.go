package rules

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type timeWindowConfig struct {
	Windows []struct {
		Days  []string `json:"days"`
		Start string   `json:"start"`
		End   string   `json:"end"`
	} `json:"windows"`
	Timezone string `json:"timezone"`
	Action   string `json:"action"`
}

var weekdayMap = map[time.Weekday]string{
	time.Sunday:    "sun",
	time.Monday:    "mon",
	time.Tuesday:   "tue",
	time.Wednesday: "wed",
	time.Thursday:  "thu",
	time.Friday:    "fri",
	time.Saturday:  "sat",
}

// evalTimeWindow evaluates a time_window rule.
func evalTimeWindow(raw []byte, now time.Time) (hit bool, action string, err error) {
	var cfg timeWindowConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false, "", fmt.Errorf("decode time_window config: %w", err)
	}

	tzName := cfg.Timezone
	if tzName == "" {
		tzName = "Asia/Shanghai"
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return false, "", fmt.Errorf("load location %s: %w", tzName, err)
	}

	nowInLoc := now.In(loc)
	curMinute := nowInLoc.Hour()*60 + nowInLoc.Minute()

	for _, w := range cfg.Windows {
		startMin, err := parseClockMinutes(w.Start)
		if err != nil {
			continue
		}
		endMin, err := parseClockMinutes(w.End)
		if err != nil {
			continue
		}

		if !inWindow(curMinute, startMin, endMin) {
			continue
		}

		// An overnight window (start > end) that is currently in its after-midnight
		// tail belongs to the previous day, so `days` must match that day.
		dayRef := nowInLoc
		if startMin > endMin && curMinute < endMin {
			dayRef = nowInLoc.AddDate(0, 0, -1)
		}

		if len(w.Days) > 0 && !dayMatches(w.Days, weekdayMap[dayRef.Weekday()]) {
			continue
		}

		act := cfg.Action
		if act == "" {
			act = "skip"
		}
		return true, act, nil
	}

	return false, "", nil
}

func dayMatches(days []string, day string) bool {
	for _, d := range days {
		if strings.EqualFold(d, day) {
			return true
		}
	}
	return false
}

func inWindow(cur, start, end int) bool {
	if start <= end {
		// Same-day half-open window: [start, end)
		return cur >= start && cur < end
	}
	// Overnight window: e.g. 23:00 - 02:00
	return cur >= start || cur < end
}

func parseClockMinutes(s string) (int, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, fmt.Errorf("invalid time format %q", s)
	}
	h, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, err
	}
	m, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, err
	}
	return h*60 + m, nil
}
