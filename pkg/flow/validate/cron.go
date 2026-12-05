package validate

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// cronField describes one field of a standard 5-field cron expression.
type cronField struct {
	name     string
	min, max int
	names    map[string]int // optional symbolic values (JAN, MON, ...)
}

var cronFields = []cronField{
	{name: "minute", min: 0, max: 59},
	{name: "hour", min: 0, max: 23},
	{name: "day of month", min: 1, max: 31},
	{name: "month", min: 1, max: 12, names: map[string]int{
		"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
		"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
	}},
	{name: "day of week", min: 0, max: 6, names: map[string]int{
		"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
	}},
}

// cronDescriptors are the predefined schedules Kubernetes accepts.
var cronDescriptors = map[string]bool{
	"@yearly": true, "@annually": true, "@monthly": true, "@weekly": true,
	"@daily": true, "@midnight": true, "@hourly": true,
}

// CronSchedule reports whether schedule is a valid Kubernetes CronJob
// schedule. It accepts what the apiserver accepts (robfig/cron's standard
// parser): five fields (minute hour day-of-month month day-of-week) of
// '*', '?', values, names, ranges, steps and comma lists; the @yearly,
// @annually, @monthly, @weekly, @daily, @midnight and @hourly descriptors;
// and "@every <duration>". TZ= / CRON_TZ= prefixes are rejected, as by the
// apiserver: use the time_zone field instead.
func CronSchedule(schedule string) error {
	s := strings.TrimSpace(schedule)
	if s == "" {
		return fmt.Errorf("cron schedule is empty")
	}
	if strings.HasPrefix(s, "TZ=") || strings.HasPrefix(s, "CRON_TZ=") {
		return fmt.Errorf("cron schedule %q must not set TZ or CRON_TZ; use time_zone", schedule)
	}
	if strings.HasPrefix(s, "@") {
		if cronDescriptors[strings.ToLower(s)] {
			return nil
		}
		if rest, ok := strings.CutPrefix(s, "@every "); ok {
			if d, err := time.ParseDuration(strings.TrimSpace(rest)); err == nil && d > 0 {
				return nil
			}
		}
		return fmt.Errorf("unknown cron descriptor %q", schedule)
	}

	fields := strings.Fields(s)
	if len(fields) != len(cronFields) {
		return fmt.Errorf("cron schedule %q must have 5 fields (minute hour day-of-month month day-of-week), got %d", schedule, len(fields))
	}
	for i, f := range fields {
		if err := cronFields[i].parse(f); err != nil {
			return fmt.Errorf("cron schedule %q: %s field: %w", schedule, cronFields[i].name, err)
		}
	}
	return nil
}

// parse validates one field: a comma-separated list of ranges.
func (f cronField) parse(field string) error {
	for _, part := range strings.Split(field, ",") {
		if err := f.parseRange(part); err != nil {
			return err
		}
	}
	return nil
}

// parseRange validates "*", "?", "v", "a-b", each optionally followed by
// "/step".
func (f cronField) parseRange(expr string) error {
	rangeAndStep := strings.Split(expr, "/")
	if len(rangeAndStep) > 2 {
		return fmt.Errorf("too many slashes in %q", expr)
	}
	lowAndHigh := strings.Split(rangeAndStep[0], "-")
	if len(lowAndHigh) > 2 {
		return fmt.Errorf("too many hyphens in %q", expr)
	}

	low, high := f.min, f.max
	if lowAndHigh[0] != "*" && lowAndHigh[0] != "?" {
		var err error
		if low, err = f.value(lowAndHigh[0]); err != nil {
			return err
		}
		high = low
		if len(lowAndHigh) == 2 {
			if high, err = f.value(lowAndHigh[1]); err != nil {
				return err
			}
		} else if len(rangeAndStep) == 2 {
			// "v/step" means v through the maximum.
			high = f.max
		}
	} else if len(lowAndHigh) == 2 {
		return fmt.Errorf("invalid range %q", expr)
	}

	if len(rangeAndStep) == 2 {
		step, err := strconv.Atoi(rangeAndStep[1])
		if err != nil || step < 1 {
			return fmt.Errorf("invalid step in %q", expr)
		}
	}
	if low < f.min || high > f.max {
		return fmt.Errorf("%q is out of range [%d, %d]", expr, f.min, f.max)
	}
	if low > high {
		return fmt.Errorf("range %q starts after it ends", expr)
	}
	return nil
}

// value parses a number or, where the field has them, a symbolic name.
func (f cronField) value(v string) (int, error) {
	if n, ok := f.names[strings.ToLower(v)]; ok {
		return n, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid value %q", v)
	}
	return n, nil
}
