package history

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/OctopusDeploy/cost-intelligence-argocd/pkg/models"
)

func day(date string, cost float64) models.DailyCost {
	return models.DailyCost{Date: date, TotalCost: cost}
}

func TestSummariseMonth_ProjectsTheRestOfTheMonthAtTheRunRate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	var days []models.DailyCost
	for d := 1; d <= 17; d++ {
		days = append(days, day(time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC).Format(time.DateOnly), 2))
	}
	days = append(days, day("2026-11-18", 0.5))

	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.Equal(t, "2026-11", m.Month)
	assert.InDelta(t, 34.5, m.ToDate, 1e-9)
	assert.InDelta(t, 2.0, m.DailyRunRate, 1e-9)
	assert.Equal(t, 7, m.RunRateDays)
	// 17 complete days at 2, today at the run rate (2 > 0.5 so far), 12 days left at 2.
	assert.InDelta(t, 34+2+24, m.Projected, 1e-9)
	assert.Equal(t, 30, m.DaysInMonth)
}

// A job that ran once is not a job that runs every day: one run over seven days is a seventh of it.
func TestSummariseMonth_AJobThatRanOnceIsNotMultipliedByTheMonth(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	days := []models.DailyCost{day("2026-11-01", 0), day("2026-11-12", 7)}

	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.InDelta(t, 7, m.ToDate, 1e-9)
	assert.InDelta(t, 1.0, m.DailyRunRate, 1e-9)
	assert.InDelta(t, 7+1+12, m.Projected, 1e-9)
}

func TestSummariseMonth_ANewApplicationIsNotDilutedByDaysBeforeIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	m, ok := SummariseMonth([]models.DailyCost{day("2026-11-16", 3), day("2026-11-17", 3), day("2026-11-18", 1)}, now)
	require.True(t, ok)

	assert.Equal(t, 2, m.RunRateDays)
	assert.InDelta(t, 3.0, m.DailyRunRate, 1e-9)
}

func TestSummariseMonth_AnApplicationWhoseHistoryStartsTodayProjectsFromTodaysRate(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC)
	m, ok := SummariseMonth([]models.DailyCost{day("2026-11-18", 1)}, now)
	require.True(t, ok)

	assert.Equal(t, 0, m.RunRateDays, "no complete day yet")
	assert.True(t, m.Estimated)
	assert.InDelta(t, 4.0, m.DailyRunRate, 1e-9, "1 in 6 hours is 4 a day")
	// Today at the run rate, 12 days left at it: not just the 1 it cost so far.
	assert.InDelta(t, 4+12*4, m.Projected, 1e-9)
	assert.InDelta(t, 1, m.ToDate, 1e-9)
}

func TestSummariseMonth_ANewApplicationsFirstHourIsNotBlownUp(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 0, 5, 0, 0, time.UTC)
	m, ok := SummariseMonth([]models.DailyCost{day("2026-11-18", 0.01)}, now)
	require.True(t, ok)

	assert.InDelta(t, 0.04, m.DailyRunRate, 1e-9, "at least six hours are assumed")
}

func TestSummariseMonth_AnApplicationWithoutCostYetHasNoRunRate(t *testing.T) {
	t.Parallel()

	m, ok := SummariseMonth([]models.DailyCost{day("2026-11-18", 0)}, time.Date(2026, 11, 18, 6, 0, 0, 0, time.UTC))
	require.True(t, ok)

	assert.False(t, m.Estimated)
	assert.Zero(t, m.DailyRunRate)
	assert.Zero(t, m.Projected)
}

func TestSummariseMonth_EarlyInTheMonthUsesTheDaysBeforeIt(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)
	days := []models.DailyCost{day("2026-10-27", 4), day("2026-10-31", 4), day("2026-11-01", 4), day("2026-11-02", 1)}

	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.InDelta(t, 5, m.ToDate, 1e-9, "October is not in November's cost")
	assert.Equal(t, time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC), MonthFrom(now))
	assert.Equal(t, 6, m.RunRateDays, "from the first day recorded, 27 October")
}

func TestSummariseMonth_NoDays(t *testing.T) {
	t.Parallel()

	_, ok := SummariseMonth(nil, time.Now())
	assert.False(t, ok)
}

// covering is a day that covers only hours of it, as the day an application was created.
func covering(date string, cost, hours float64) models.DailyCost {
	return models.DailyCost{Date: date, TotalCost: cost, CoverageHours: hours}
}

// Created this afternoon: three hours of data at 15:00 are a day's run rate of eight times that, not of
// 24/15 times it, which counted the fifteen hours before the application existed. Under six hours the
// cost is spread over six: a few hours of data are not multiplied by 24.
func TestSummariseMonth_ANewApplicationIsExtrapolatedFromTheHoursItHas(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	m, ok := SummariseMonth([]models.DailyCost{covering("2026-11-18", 2, 1)}, now)
	require.True(t, ok)

	assert.True(t, m.Estimated)
	assert.Zero(t, m.RunRateDays)
	assert.InDelta(t, 8, m.DailyRunRate, 1e-9, "one hour is spread over at least six, not multiplied by 24")
	// Today at the run rate (8 is more than the 2 so far), and 12 days left at 8.
	assert.InDelta(t, 8+8*12, m.Projected, 1e-9)
}

// A day recorded before coverage was kept has none: today's hours are those since midnight, as they were.
func TestSummariseMonth_WithoutCoverageTodayCountsFromMidnight(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 15, 0, 0, 0, time.UTC)
	m, ok := SummariseMonth([]models.DailyCost{day("2026-11-18", 3)}, now)
	require.True(t, ok)

	assert.True(t, m.Estimated)
	assert.InDelta(t, 3*24.0/15, m.DailyRunRate, 1e-9)
}

// Created yesterday afternoon: yesterday cost nine hours, which is not a complete day. Averaging it as one
// made the run rate nine for as long as it stayed in the window.
func TestSummariseMonth_ThePartialFirstDayIsNotACompleteDay(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	days := []models.DailyCost{covering("2026-11-17", 9, 9), covering("2026-11-18", 10, 10)}
	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.True(t, m.Estimated, "no whole day yet")
	assert.Zero(t, m.RunRateDays)
	assert.InDelta(t, 24, m.DailyRunRate, 1e-9, "19 cost over the 19 hours recorded, per day")
	assert.InDelta(t, 19, m.ToDate, 1e-9, "the partial day still counts in what it has cost")
}

// The next day, the first whole day is the run rate and the partial one stays out of it.
func TestSummariseMonth_TheRunRateStartsAtTheFirstWholeDay(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	days := []models.DailyCost{covering("2026-11-17", 9, 9), covering("2026-11-18", 24, 24), covering("2026-11-19", 10, 10)}
	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.False(t, m.Estimated)
	assert.Equal(t, 1, m.RunRateDays)
	assert.InDelta(t, 24, m.DailyRunRate, 1e-9)
}

// An old application's first recorded day is not its first day: a day that covers the day is a whole one,
// and so is one with a gap in the activity (a workload that stops and starts), since coverage runs from
// the first activity.
func TestSummariseMonth_AFirstDayCoveringTheWholeDayCounts(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	days := []models.DailyCost{covering("2026-11-16", 24, 24), covering("2026-11-17", 24, 23.9), covering("2026-11-18", 10, 10)}
	m, ok := SummariseMonth(days, now)
	require.True(t, ok)

	assert.False(t, m.Estimated)
	assert.Equal(t, 2, m.RunRateDays)
}

// The cases a new application's month has to get right, and the ones it is known to get wrong. Each row
// is the days as the source stores them: a CronJob or ephemeral pods have no coverage (0, a whole day),
// an application with an always-on workload has the hours from its first activity to the end of the day.
// perDay is the daily run rate to expect; tolerance is how far off it may be, for the rows that are
// approximations by design.
func TestSummariseMonth_NewApplicationCases(t *testing.T) {
	t.Parallel()

	at := func(h, m int) time.Time { return time.Date(2026, 11, 18, h, m, 0, 0, time.UTC) }
	cases := []struct {
		name      string
		now       time.Time
		days      []models.DailyCost
		perDay    float64
		tolerance float64
		estimated bool
	}{
		{
			// Created at 15:00 and still running: yesterday cost 9 hours of 24 a day.
			name: "Deployment created yesterday at 15:00, now 10:00",
			now:  at(10, 0), perDay: 24, tolerance: 0.01, estimated: true,
			days: []models.DailyCost{covering("2026-11-17", 9, 9), covering("2026-11-18", 10, 10)},
		},
		{
			// Created at 23:30 at 1 an hour: 0.75 hours of data are spread over the six-hour minimum, so
			// the rate is 3 a day, not 24. Low by design, and estimated: a few minutes are no basis.
			name: "Deployment created yesterday at 23:30, now 00:15 (low by design)",
			now:  at(0, 15), perDay: 3, tolerance: 0.01, estimated: true,
			days: []models.DailyCost{covering("2026-11-17", 0.5, 0.5), covering("2026-11-18", 0.25, 0.25)},
		},
		{
			// The reviewer's case: no coverage, so the first day is a whole one and the job costs 1 a day.
			name: "daily CronJob at 23:30, now 00:15 on its second day",
			now:  at(0, 15), perDay: 1, tolerance: 0.01, estimated: false,
			days: []models.DailyCost{day("2026-11-17", 1)},
		},
		{
			name: "a job that spans midnight, now 00:15 on its second day",
			now:  at(0, 15), perDay: 1.5, tolerance: 0.01, estimated: false,
			days: []models.DailyCost{day("2026-11-17", 1.5), day("2026-11-18", 0.5)},
		},
		{
			// Ephemeral pods (CI runners) with no always-on workload: each day is a whole day.
			name: "ephemeral pods only, second day",
			now:  at(10, 0), perDay: 8, tolerance: 0.01, estimated: false,
			days: []models.DailyCost{day("2026-11-17", 8), day("2026-11-18", 4)},
		},
		{
			// An old Deployment adopted by a new Application: its pods began before the day, so the
			// allocation covers the whole of it.
			name: "a Deployment older than its Application",
			now:  at(10, 0), perDay: 24, tolerance: 0.01, estimated: false,
			days: []models.DailyCost{covering("2026-11-17", 24, 24), covering("2026-11-18", 10, 10)},
		},
		{
			// Known limit: an hourly job created at 15:00 has no coverage, so yesterday's nine runs
			// are taken for a whole day. It is the same as before coverage was kept.
			name: "hourly CronJob created yesterday at 15:00 (known limit: 2.7 times too low)",
			now:  at(10, 0), perDay: 9, tolerance: 0.01, estimated: false,
			days: []models.DailyCost{day("2026-11-17", 9)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m, ok := SummariseMonth(tc.days, tc.now)
			require.True(t, ok)

			assert.InDelta(t, tc.perDay, m.DailyRunRate, tc.tolerance)
			assert.Equal(t, tc.estimated, m.Estimated)
		})
	}
}
