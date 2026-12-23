package config

import (
	"strings"
	"testing"
	"time"
)

func scheduleConfig(t *testing.T, schedule string) (*Config, error) {
	t.Helper()
	cfg, err := Parse([]byte("pools:\n  p:\n    reserve_percent: 7\n" + schedule))
	if err != nil {
		return nil, err
	}
	return cfg, cfg.Validate()
}

// scheduleErrors returns only the schedule's own validation and parse errors;
// the minimal documents above omit settings that Validate also requires.
func scheduleErrors(t *testing.T, schedule string) (PoolConfig, string) {
	t.Helper()
	cfg, err := scheduleConfig(t, schedule)
	var found []string
	if err != nil {
		for _, line := range strings.Split(err.Error(), "\n") {
			if strings.Contains(line, "schedule") {
				found = append(found, line)
			}
		}
	}
	if cfg == nil {
		return PoolConfig{}, strings.Join(found, "\n")
	}
	return cfg.Pools["p"], strings.Join(found, "\n")
}

func oneProfile(tz, name, days, start, end, reserve string) string {
	return "    schedule:\n      timezone: " + tz + "\n      profiles:\n        - {name: " + name +
		", days: " + days + ", start: " + start + ", end: " + end + ", reserve_percent: " + reserve + "}\n"
}

func checkReserve(t *testing.T, p PoolConfig, cases map[string]string) {
	t.Helper()
	for at, want := range cases {
		now, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Fatal(err)
		}
		if _, got := p.EffectiveReserve(now); got != want {
			t.Errorf("%s: profile %q, want %q", at, got, want)
		}
	}
}

func TestScheduleBoundariesAndZones(t *testing.T) {
	p, errs := scheduleErrors(t, `    schedule:
      timezone: Asia/Tokyo
      profiles:
        - {name: day, days: [mon], start: 09:00, end: "18:00", reserve_percent: 20}
        - {name: evening, days: [mon], start: "18:00", end: "24:00", reserve_percent: 0}
        - {name: night, days: [fri], start: "23:00", end: "06:00", reserve_percent: 30}
        - {name: weekend, days: [sun], start: "23:00", end: "01:00", reserve_percent: 40}
`)
	if errs != "" {
		t.Fatal(errs)
	}
	checkReserve(t, p, map[string]string{
		// 2026-12-21 is a Monday.
		"2026-12-21T08:59:59+09:00": "none",
		"2026-12-21T09:00:00+09:00": "day",
		"2026-12-21T17:59:59+09:00": "day",
		"2026-12-21T18:00:00+09:00": "evening",
		"2026-12-21T23:59:59+09:00": "evening",
		"2026-12-22T00:00:00+09:00": "none",
		"2026-12-20T23:30:00Z":      "none", // Monday 08:30 in Tokyo
		"2026-12-21T00:00:00Z":      "day",
		"2026-12-25T23:00:00+09:00": "night",
		"2026-12-26T05:59:00+09:00": "night",
		"2026-12-26T06:00:00+09:00": "none",
		"2026-12-25T05:59:00+09:00": "none",
		"2026-12-21T00:59:00+09:00": "weekend",
		"2026-12-21T01:00:00+09:00": "none",
	})
	if v, name := p.EffectiveReserve(time.Date(2026, 12, 21, 1, 0, 0, 0, time.UTC)); v != 20 || name != "day" {
		t.Errorf("got %v %q", v, name)
	}
	if v, name := p.EffectiveReserve(time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC)); v != 7 || name != "none" {
		t.Errorf("got %v %q", v, name)
	}
}

func TestScheduleDaylightSaving(t *testing.T) {
	zone := "America/New_York"
	// Spring forward, 2026-03-08: 02:00 to 03:00 does not exist.
	p, errs := scheduleErrors(t, oneProfile(zone, "x", "[sun]", `"02:30"`, `"04:00"`, "1"))
	if errs != "" {
		t.Fatal(errs)
	}
	checkReserve(t, p, map[string]string{"2026-03-08T06:59:00Z": "none", "2026-03-08T07:00:00Z": "x", "2026-03-08T08:00:00Z": "none"})
	p, errs = scheduleErrors(t, oneProfile(zone, "x", "[sun]", `"02:00"`, `"03:00"`, "1"))
	if errs != "" {
		t.Fatal(errs)
	}
	checkReserve(t, p, map[string]string{"2026-03-08T06:59:00Z": "none", "2026-03-08T07:00:00Z": "none"})
	// Fall back, 2026-11-01: 01:00 to 02:00 happens twice.
	p, errs = scheduleErrors(t, oneProfile(zone, "x", "[sun]", `"01:30"`, `"03:00"`, "1"))
	if errs != "" {
		t.Fatal(errs)
	}
	checkReserve(t, p, map[string]string{
		"2026-11-01T05:30:00Z": "x", "2026-11-01T06:00:00Z": "none", "2026-11-01T06:29:00Z": "none", "2026-11-01T06:30:00Z": "x",
	})
}

func TestScheduleValidation(t *testing.T) {
	good := oneProfile("UTC", "a", "[mon]", "09:00", "18:00", "0")
	second := func(name, days, start, end string) string {
		return good + "        - {name: " + name + ", days: " + days + ", start: \"" + start + "\", end: \"" + end + "\", reserve_percent: 1}\n"
	}
	for name, tc := range map[string]struct{ yaml, want string }{
		"unquoted times":   {good, ""},
		"adjacent":         {second("b", "[mon]", "18:00", "20:00"), ""},
		"whole day":        {oneProfile("UTC", "a", "[mon]", `"00:00"`, `"24:00"`, "100"), ""},
		"empty value":      {"    schedule:\n", ""},
		"empty mapping":    {"    schedule: {}\n", "timezone is required"},
		"local":            {oneProfile("Local", "a", "[mon]", "09:00", "18:00", "0"), "IANA"},
		"unknown zone":     {oneProfile("Mars/Base", "a", "[mon]", "09:00", "18:00", "0"), "timezone"},
		"no profiles":      {"    schedule: {timezone: UTC, profiles: []}\n", "profiles must not be empty"},
		"bad name":         {oneProfile("UTC", "A", "[mon]", "09:00", "18:00", "0"), "name must match"},
		"reserved name":    {oneProfile("UTC", "none", "[mon]", "09:00", "18:00", "0"), "reserved"},
		"duplicate name":   {second("a", "[tue]", "09:00", "10:00"), "duplicated"},
		"no days":          {oneProfile("UTC", "a", "[]", "09:00", "18:00", "0"), "days must not be empty"},
		"bad day":          {oneProfile("UTC", "a", "[monday]", "09:00", "18:00", "0"), "unknown day"},
		"duplicate day":    {oneProfile("UTC", "a", "[mon, mon]", "09:00", "18:00", "0"), "duplicate day"},
		"short time":       {oneProfile("UTC", "a", "[mon]", `"9:00"`, "18:00", "0"), "start must be"},
		"start 24":         {oneProfile("UTC", "a", "[mon]", `"24:00"`, "18:00", "0"), "start must be"},
		"bad end":          {oneProfile("UTC", "a", "[mon]", "09:00", `"24:01"`, "0"), "end must be"},
		"start equals end": {oneProfile("UTC", "a", "[mon]", "09:00", "09:00", "0"), "must differ"},
		"no reserve":       {oneProfile("UTC", "a", "[mon]", "09:00", "18:00", "null"), "reserve_percent is required"},
		"nan":              {oneProfile("UTC", "a", "[mon]", "09:00", "18:00", ".nan"), "between 0 and 100"},
		"over":             {oneProfile("UTC", "a", "[mon]", "09:00", "18:00", "101"), "between 0 and 100"},
		"overlap":          {second("b", "[mon]", "17:59", "20:00"), `"a" and "b" overlap`},
		"week wrap overlap": {"    schedule:\n      timezone: UTC\n      profiles:\n" +
			"        - {name: s, days: [sun], start: \"23:00\", end: \"02:00\", reserve_percent: 1}\n" +
			"        - {name: m, days: [mon], start: \"01:00\", end: \"03:00\", reserve_percent: 1}\n", `"s" and "m" overlap`},
		"unknown schedule key": {good + "      priority: 1\n", "unknown key"},
		"unknown profile key":  {"    schedule: {timezone: UTC, profiles: [{short_floor_percent: 1}]}\n", "unknown key"},
		"merge in schedule":    {"    schedule: {<<: {timezone: UTC}}\n", "unknown key"},
		"merge in profile":     {"    schedule: {timezone: UTC, profiles: [{<<: {name: a}}]}\n", "unknown key"},
		"scalar schedule":      {"    schedule: daytime\n", "must be a mapping"},
	} {
		t.Run(name, func(t *testing.T) {
			_, got := scheduleErrors(t, tc.yaml)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("errors %q, want %q", got, tc.want)
			}
		})
	}
}

func TestScheduleValidateAggregatesAndRepeats(t *testing.T) {
	cfg, first := scheduleConfig(t, "    weekly_hours: -1\n"+oneProfile("Mars/Base", "a", "[mon]", "09:00", "18:00", "0"))
	if first == nil || !strings.Contains(first.Error(), "Mars/Base") || !strings.Contains(first.Error(), "weekly_hours") {
		t.Fatalf("errors = %v", first)
	}
	if second := cfg.Validate(); second == nil || len(second.Error()) != len(first.Error()) {
		t.Fatalf("second = %v", second)
	}
}

func TestScheduleUnresolvedIsStatic(t *testing.T) {
	v := 50.0
	p := PoolConfig{ReservePercent: 7, Schedule: &PoolSchedule{Timezone: "UTC", Profiles: []ScheduleProfile{
		{Name: "a", Days: []string{"mon"}, Start: "00:00", End: "24:00", ReservePercent: &v},
	}}}
	if got, name := p.EffectiveReserve(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)); got != 7 || name != "" {
		t.Fatalf("got %v %q", got, name)
	}
}
