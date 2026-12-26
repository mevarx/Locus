package autonomy

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

const minEveryDuration = 10 * time.Millisecond

// ValidateSchedule checks whether expr is a supported Locus schedule:
//   - @every <Go duration> (>= 10ms)
//   - @hourly
//   - @daily
//   - standard 5-field cron: "min hour dom month dow" (*, */step, a-b, a,b)
func ValidateSchedule(expr string) error {
	e := strings.TrimSpace(expr)
	if e == "" {
		return fmt.Errorf("empty schedule expression")
	}
	switch {
	case e == "@hourly" || e == "@daily":
		return nil
	case strings.HasPrefix(e, "@every "):
		durStr := strings.TrimSpace(strings.TrimPrefix(e, "@every "))
		d, err := time.ParseDuration(durStr)
		if err != nil {
			return fmt.Errorf("invalid @every duration %q: %w", durStr, err)
		}
		if d < minEveryDuration {
			return fmt.Errorf("@every duration %s is below minimum %s", d, minEveryDuration)
		}
		return nil
	default:
		_, err := parseCron(e)
		return err
	}
}

// ShouldRun reports whether a routine with expr should execute at now given lastRun.
func ShouldRun(expr string, lastRun, now time.Time) (bool, error) {
	e := strings.TrimSpace(expr)
	now = now.UTC()
	lastRun = lastRun.UTC()

	switch {
	case e == "@hourly":
		if lastRun.IsZero() {
			return now.Minute() == 0, nil
		}
		return now.Minute() == 0 && !sameMinute(lastRun, now), nil

	case e == "@daily":
		if lastRun.IsZero() {
			return now.Hour() == 0 && now.Minute() == 0, nil
		}
		return now.Hour() == 0 && now.Minute() == 0 && !sameMinute(lastRun, now), nil

	case strings.HasPrefix(e, "@every "):
		durStr := strings.TrimSpace(strings.TrimPrefix(e, "@every "))
		d, err := time.ParseDuration(durStr)
		if err != nil {
			return false, fmt.Errorf("invalid @every duration %q: %w", durStr, err)
		}
		if d < minEveryDuration {
			return false, fmt.Errorf("@every duration %s is below minimum %s", d, minEveryDuration)
		}
		if lastRun.IsZero() {
			return true, nil
		}
		return now.Sub(lastRun) >= d, nil

	default:
		cs, err := parseCron(e)
		if err != nil {
			return false, err
		}
		if !lastRun.IsZero() && sameMinute(lastRun, now) {
			return false, nil
		}
		return cs.matches(now), nil
	}
}

func sameMinute(a, b time.Time) bool {
	return a.Year() == b.Year() && a.Month() == b.Month() && a.Day() == b.Day() &&
		a.Hour() == b.Hour() && a.Minute() == b.Minute()
}

type cronSpec struct {
	min   map[int]bool
	hour  map[int]bool
	dom   map[int]bool
	month map[int]bool
	dow   map[int]bool
}

func (c cronSpec) matches(t time.Time) bool {
	return c.min[t.Minute()] &&
		c.hour[t.Hour()] &&
		c.dom[t.Day()] &&
		c.month[int(t.Month())] &&
		c.dow[int(t.Weekday())]
}

func parseCron(expr string) (cronSpec, error) {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return cronSpec{}, fmt.Errorf("cron expression %q must have 5 fields (min hour dom month dow)", expr)
	}
	var err error
	var cs cronSpec
	if cs.min, err = parseCronField(fields[0], 0, 59); err != nil {
		return cronSpec{}, fmt.Errorf("minute field %q: %w", fields[0], err)
	}
	if cs.hour, err = parseCronField(fields[1], 0, 23); err != nil {
		return cronSpec{}, fmt.Errorf("hour field %q: %w", fields[1], err)
	}
	if cs.dom, err = parseCronField(fields[2], 1, 31); err != nil {
		return cronSpec{}, fmt.Errorf("dom field %q: %w", fields[2], err)
	}
	if cs.month, err = parseCronField(fields[3], 1, 12); err != nil {
		return cronSpec{}, fmt.Errorf("month field %q: %w", fields[3], err)
	}
	if cs.dow, err = parseCronField(fields[4], 0, 6); err != nil {
		return cronSpec{}, fmt.Errorf("dow field %q: %w", fields[4], err)
	}
	return cs, nil
}

func parseCronField(field string, minVal, maxVal int) (map[int]bool, error) {
	set := make(map[int]bool)
	parts := strings.Split(field, ",")
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty list element")
		}
		step := 1
		rangeExpr := part
		if strings.Contains(part, "/") {
			halves := strings.SplitN(part, "/", 2)
			rangeExpr = halves[0]
			s, err := strconv.Atoi(halves[1])
			if err != nil || s <= 0 {
				return nil, fmt.Errorf("invalid step %q", halves[1])
			}
			step = s
		}
		var start, end int
		switch {
		case rangeExpr == "*":
			start, end = minVal, maxVal
		case strings.Contains(rangeExpr, "-"):
			bounds := strings.SplitN(rangeExpr, "-", 2)
			var err error
			start, err = strconv.Atoi(bounds[0])
			if err != nil {
				return nil, fmt.Errorf("invalid range start %q", bounds[0])
			}
			end, err = strconv.Atoi(bounds[1])
			if err != nil {
				return nil, fmt.Errorf("invalid range end %q", bounds[1])
			}
		default:
			val, err := strconv.Atoi(rangeExpr)
			if err != nil {
				return nil, fmt.Errorf("invalid value %q", rangeExpr)
			}
			start, end = val, val
			if step > 1 {
				end = maxVal
			}
		}
		if start < minVal || end > maxVal || start > end {
			return nil, fmt.Errorf("range %d-%d out of bounds [%d,%d]", start, end, minVal, maxVal)
		}
		for v := start; v <= end; v += step {
			set[v] = true
		}
	}
	if len(set) == 0 {
		return nil, fmt.Errorf("no values matched")
	}
	return set, nil
}
