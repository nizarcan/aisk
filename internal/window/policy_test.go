package window

import (
	"testing"
	"time"
)

func TestActiveHoursDaytimeAndWeekdays(t *testing.T) {
	t.Parallel()
	pol := ActiveHours{
		From:     "07:00",
		To:       "22:00",
		Timezone: "UTC",
		Days:     []string{"mon", "tue", "wed", "thu", "fri"},
	}
	if err := pol.Validate(); err != nil {
		t.Fatal(err)
	}

	// Monday 06:30 UTC -> blocked until Monday 07:00 UTC.
	monEarly := time.Date(2026, 12, 7, 6, 30, 0, 0, time.UTC)
	allowed, next, err := pol.NextAllowed(monEarly)
	if err != nil || allowed || !next.Equal(time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)) {
		t.Fatalf("monEarly: allowed=%v next=%s err=%v", allowed, next, err)
	}

	// Monday 07:00 UTC -> allowed.
	monStart := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	if allowed, _, err := pol.NextAllowed(monStart); err != nil || !allowed {
		t.Fatalf("monStart: allowed=%v err=%v", allowed, err)
	}

	// Friday 22:00 UTC -> blocked until Monday 07:00 UTC.
	friLate := time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)
	allowed, next, err = pol.NextAllowed(friLate)
	wantMon := time.Date(2026, 12, 14, 7, 0, 0, 0, time.UTC)
	if err != nil || allowed || !next.Equal(wantMon) {
		t.Fatalf("friLate: allowed=%v next=%s want=%s err=%v", allowed, next, wantMon, err)
	}
}

func TestActiveHoursOvernight(t *testing.T) {
	t.Parallel()
	pol := ActiveHours{From: "22:00", To: "06:00", Timezone: "UTC"}
	if err := pol.Validate(); err != nil {
		t.Fatal(err)
	}

	// 23:00 -> allowed.
	if allowed, _, err := pol.NextAllowed(time.Date(2026, 12, 7, 23, 0, 0, 0, time.UTC)); err != nil || !allowed {
		t.Fatalf("23:00: allowed=%v err=%v", allowed, err)
	}
	// 02:30 -> allowed (continuation of overnight window).
	if allowed, _, err := pol.NextAllowed(time.Date(2026, 12, 8, 2, 30, 0, 0, time.UTC)); err != nil || !allowed {
		t.Fatalf("02:30: allowed=%v err=%v", allowed, err)
	}
	// 12:00 -> blocked until 22:00 same day.
	allowed, next, err := pol.NextAllowed(time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC))
	want := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC)
	if err != nil || allowed || !next.Equal(want) {
		t.Fatalf("12:00: allowed=%v next=%s want=%s err=%v", allowed, next, want, err)
	}
}

func TestActiveHoursValidation(t *testing.T) {
	t.Parallel()
	for _, bad := range []ActiveHours{
		{From: "07:00"},
		{From: "25:00", To: "22:00"},
		{From: "07:00", To: "07:00"},
		{From: "07:00", To: "22:00", Timezone: "No/SuchZone"},
		{From: "07:00", To: "22:00", Days: []string{"funday"}},
	} {
		if err := bad.Validate(); err == nil {
			t.Errorf("expected validation error for %+v", bad)
		}
	}
}
