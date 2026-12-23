package config

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // resolve profile timezones on hosts without tzdata

	"gopkg.in/yaml.v3"
)

// NoScheduleProfile is the profile name recorded when a schedule matches nothing.
const NoScheduleProfile = "none"

// PoolSchedule replaces a pool's reserve_percent by weekday and local time.
// It only affects the pace shadow calculation.
type PoolSchedule struct {
	Timezone string            `yaml:"timezone"`
	Profiles []ScheduleProfile `yaml:"profiles"`

	loc *time.Location // set by Config.Validate
}

// ScheduleProfile is one [start, end) interval on the listed start weekdays.
type ScheduleProfile struct {
	Name           string   `yaml:"name"`
	Days           []string `yaml:"days"`
	Start          string   `yaml:"start"`
	End            string   `yaml:"end"`
	ReservePercent *float64 `yaml:"reserve_percent"`
}

// UnmarshalYAML rejects unknown keys so that a setting is never silently ineffective.
func (s *PoolSchedule) UnmarshalYAML(value *yaml.Node) error {
	if err := checkScheduleKeys(value, "schedule", "timezone", "profiles"); err != nil {
		return err
	}
	type plain PoolSchedule
	return value.Decode((*plain)(s))
}

// UnmarshalYAML rejects unknown keys.
func (p *ScheduleProfile) UnmarshalYAML(value *yaml.Node) error {
	if err := checkScheduleKeys(value, "schedule profile", "name", "days", "start", "end", "reserve_percent"); err != nil {
		return err
	}
	type plain ScheduleProfile
	return value.Decode((*plain)(p))
}

func checkScheduleKeys(value *yaml.Node, what string, allowed ...string) error {
	if value.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: %s must be a mapping", value.Line, what)
	}
	for i := 0; i < len(value.Content); i += 2 {
		if key := value.Content[i]; !slices.Contains(allowed, key.Value) {
			return fmt.Errorf("line %d: unknown key %q in %s (allowed: %s)", key.Line, key.Value, what, strings.Join(allowed, ", "))
		}
	}
	return nil
}

var (
	scheduleName  = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	scheduleClock = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)
	// scheduleDays is indexed by time.Weekday.
	scheduleDays = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}
)

const dayMinutes = 24 * 60

// clockMinute parses HH:MM. Only an end time may be 24:00.
func clockMinute(s string, end bool) (int, bool) {
	if end && s == "24:00" {
		return dayMinutes, true
	}
	m := scheduleClock.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	hour, _ := strconv.Atoi(m[1])
	minute, _ := strconv.Atoi(m[2])
	return hour*60 + minute, true
}

// validate checks the schedule and resolves its timezone.
func (s *PoolSchedule) validate(path string) []error {
	var errs []error
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(path+"."+format, args...))
	}

	s.loc = nil
	switch s.Timezone {
	case "":
		fail("timezone is required")
	case "Local":
		fail("timezone must be an IANA name, not %q", s.Timezone)
	default:
		loc, err := time.LoadLocation(s.Timezone)
		if err != nil {
			fail("timezone %q: %w", s.Timezone, err)
		} else {
			s.loc = loc
		}
	}
	if len(s.Profiles) == 0 {
		fail("profiles must not be empty")
	}

	var week [7 * dayMinutes]int // 1-based index of the profile covering each minute
	names := map[string]bool{}
	for i, p := range s.Profiles {
		at := fmt.Sprintf("profiles[%d]", i)
		switch {
		case !scheduleName.MatchString(p.Name):
			fail("%s.name must match [a-z0-9_-]{1,32} (got %q)", at, p.Name)
		case p.Name == NoScheduleProfile:
			fail("%s.name %q is reserved", at, p.Name)
		case names[p.Name]:
			fail("%s.name %q is duplicated", at, p.Name)
		}
		names[p.Name] = true

		if len(p.Days) == 0 {
			fail("%s.days must not be empty", at)
		}
		var days []int
		for _, d := range p.Days {
			day := slices.Index(scheduleDays, d)
			switch {
			case day < 0:
				fail("%s.days has unknown day %q (allowed: mon-sun)", at, d)
			case slices.Contains(days, day):
				fail("%s.days has duplicate day %q", at, d)
			default:
				days = append(days, day)
			}
		}

		start, startOK := clockMinute(p.Start, false)
		if !startOK {
			fail("%s.start must be HH:MM (got %q)", at, p.Start)
		}
		end, endOK := clockMinute(p.End, true)
		if !endOK {
			fail("%s.end must be HH:MM or 24:00 (got %q)", at, p.End)
		}
		if startOK && endOK && start == end {
			fail("%s.start and end must differ (use 00:00 to 24:00 for a whole day)", at)
		}

		if v := p.ReservePercent; v == nil {
			fail("%s.reserve_percent is required", at)
		} else if math.IsNaN(*v) || *v < 0 || *v > 100 {
			fail("%s.reserve_percent must be between 0 and 100 (got %v)", at, *v)
		}

		if !startOK || !endOK || start == end {
			continue
		}
		if end < start {
			end += dayMinutes
		}
		reported := map[int]bool{}
		for _, day := range days {
			for minute := day*dayMinutes + start; minute < day*dayMinutes+end; minute++ {
				slot := &week[minute%len(week)]
				if other := *slot; other != 0 && !reported[other] {
					reported[other] = true
					fail("profiles %q and %q overlap", s.Profiles[other-1].Name, p.Name)
				}
				*slot = i + 1
			}
		}
	}
	return errs
}

func (p ScheduleProfile) covers(day time.Weekday, minute int) bool {
	start, startOK := clockMinute(p.Start, false)
	end, endOK := clockMinute(p.End, true)
	if !startOK || !endOK {
		return false
	}
	today := slices.Contains(p.Days, scheduleDays[day])
	if start < end {
		return today && start <= minute && minute < end
	}
	// The interval crosses midnight; take the previous weekday, not now minus 24h.
	return today && minute >= start || slices.Contains(p.Days, scheduleDays[(day+6)%7]) && minute < end
}

// EffectiveReserve returns the reserve in force at now and the matched profile name
// ("" when the pool has no schedule or it was not resolved by Validate,
// "none" when no profile matches). It performs no I/O.
func (p PoolConfig) EffectiveReserve(now time.Time) (percent float64, profile string) {
	s := p.Schedule
	if s == nil || s.loc == nil {
		return p.ReservePercent, ""
	}
	local := now.In(s.loc)
	for _, pr := range s.Profiles {
		if pr.ReservePercent != nil && pr.covers(local.Weekday(), local.Hour()*60+local.Minute()) {
			return *pr.ReservePercent, pr.Name
		}
	}
	return p.ReservePercent, NoScheduleProfile
}
