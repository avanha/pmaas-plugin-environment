package environment

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-spi/tracking"
)

// batteryRepo is a history repo that answers a range query with the levels it is given, one for each day.
type batteryRepo struct {
	tracking.TrackableHistoryRepo

	series    tracking.Series
	err       error
	sample    *data.WirelessThermometerData
	queries   []tracking.RangeQuery
	truncated bool
}

func (r *batteryRepo) Range(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
	r.queries = append(r.queries, query)

	series := r.series
	series.Truncated = r.truncated

	return tracking.ResultOrError[tracking.Series]{Result: series, Error: r.err}
}

func (r *batteryRepo) SampleAsOf(context.Context, time.Time) tracking.ResultOrError[tracking.DataSample] {
	if r.sample == nil {
		return tracking.ResultOrError[tracking.DataSample]{Error: tracking.ErrNoData}
	}

	return tracking.ResultOrError[tracking.DataSample]{Result: tracking.DataSample{Data: *r.sample}}
}

// dailyLevels is a series of the last battery level of each day, the first at start. A negative level is a day with no row.
func dailyLevels(start time.Time, levels ...int64) tracking.Series {
	series := tracking.Series{Columns: []tracking.SeriesColumn{{Name: "BatteryLevel"}}}

	for i, level := range levels {
		series.Times = append(series.Times, start.Add(time.Duration(i)*24*time.Hour))

		if level < 0 {
			series.Columns[0].Values = append(series.Columns[0].Values, nil)
		} else {
			series.Columns[0].Values = append(series.Columns[0].Values, level)
		}
	}

	return series
}

// falling is n levels, from one level to another, evenly.
func falling(from float64, to float64, n int) []int64 {
	levels := make([]int64, n)

	for i := range levels {
		levels[i] = int64(math.Round(from + (to-from)*float64(i)/float64(n-1)))
	}

	return levels
}

func queryBatteryOf(t *testing.T, repo *batteryRepo, now time.Time) map[string]float64 {
	t.Helper()

	response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100))

	if err != nil {
		t.Fatal(err)
	}

	values := map[string]float64{}

	for _, c := range response.Columns {
		if len(c.Values) > 0 && c.Values[0] != nil {
			values[c.Name] = *c.Values[0]
		}
	}

	return values
}

func TestOnCurve_IsTheCurveBetweenItsPointsAndItsNearestEndOutsideThem(t *testing.T) {
	if got := onCurve(100); got.remaining != 212 || got.elapsed != 0 {
		t.Errorf("a full battery: %+v", got)
	}

	// Halfway between the 100 and 95 points.
	if got := onCurve(97.5); math.Abs(got.remaining-194.5) > 0.001 || math.Abs(got.elapsed-16.5) > 0.001 {
		t.Errorf("between points: %+v", got)
	}

	if got := onCurve(50); got.remaining != 48 || got.elapsed != 162 {
		t.Errorf("on a point: %+v", got)
	}

	if got := onCurve(0); got.remaining != 0 {
		t.Errorf("an empty battery has nothing left: %+v", got)
	}

	if onCurve(130) != onCurve(100) || onCurve(-5) != onCurve(0) {
		t.Error("beyond the ends is the end")
	}

	for i := 1; i < len(batteryCurve); i++ {
		if batteryCurve[i].level >= batteryCurve[i-1].level || batteryCurve[i].remaining > batteryCurve[i-1].remaining ||
			batteryCurve[i].elapsed < batteryCurve[i-1].elapsed {
			t.Errorf("the curve must fall, and take longer: %+v then %+v", batteryCurve[i-1], batteryCurve[i])
		}
	}
}

func TestQueryBattery_ReadsTheLastLevelOfEachDayOfTheLookback(t *testing.T) {
	now := day.Add(300 * 24 * time.Hour)
	repo := &batteryRepo{series: dailyLevels(now.Add(-10*24*time.Hour), 80, 80, 79)}

	queryBatteryOf(t, repo, now)

	if len(repo.queries) != 1 {
		t.Fatalf("one query: %+v", repo.queries)
	}

	query := repo.queries[0]

	if !query.From.Equal(now.Add(-batteryLookback)) || !query.To.Equal(now) || query.Bucket.Width != 24*time.Hour || query.Bucket.CalendarDay {
		t.Errorf("a day for each of %v: %+v", batteryLookback, query)
	}

	if query.Limit < 401 || len(query.Fields) != 1 || query.Fields[0].Field != "BatteryLevel" || query.Fields[0].Aggregate != tracking.AggregateLast {
		t.Errorf("the last level: %+v", query)
	}
}

func TestQueryBattery_ABatteryNearTheEndOfItsLifeHasTheDaysLeftOfTheCurveAndTheRecentDrain(t *testing.T) {
	// A battery that ran out, and 199 days from a new one to 26 percent, the newest level being that of the sample.
	now := day.Add(400 * 24 * time.Hour)
	repo := &batteryRepo{
		series: dailyLevels(now.Add(-201*24*time.Hour), append([]int64{3, 2}, falling(100, 26, 199)...)...),
		sample: &data.WirelessThermometerData{BatteryLevel: 26},
	}

	values := queryBatteryOf(t, repo, now)

	if values["battery_level"] != 26 {
		t.Errorf("level: %v", values)
	}

	if renewed, want := values["battery_renewed_time"], float64(now.Add(-199*24*time.Hour).Unix()); renewed != want {
		t.Errorf("renewed: %v, want %v", renewed, want)
	}

	// Between 25 percent (13 days) and 30 (19 days), a fifth of the way up.
	if left := values["battery_days_left"]; math.Abs(left-14.2) > 0.05 {
		t.Errorf("days left: %v", left)
	}

	// 74 points over 198 days, in a straight line.
	if drain := values["battery_drain_per_day"]; math.Abs(drain-74.0/198) > 0.01 {
		t.Errorf("drain: %v", drain)
	}

	if _, none := values["battery_no_estimate"]; none {
		t.Error("a battery that is as old as the curve says is on it")
	}
}

func TestQueryBattery_TheDrainIsOfTheLastWeeksAndNotOfTheWholeLifeOfTheBattery(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	// A tenth of a percent a day for a hundred days, and then a percent a day for the last 40.
	levels := append(falling(100, 90, 100), falling(89, 50, 40)...)
	repo := &batteryRepo{series: dailyLevels(now.Add(-time.Duration(len(levels))*24*time.Hour), levels...)}

	values := queryBatteryOf(t, repo, now)

	if drain := values["battery_drain_per_day"]; math.Abs(drain-1) > 0.1 {
		t.Errorf("about a percent a day lately: %v", drain)
	}
}

func TestQueryBattery_OnlyWhatCameAfterTheLastRenewalCountsAndSaysWhenItWas(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	// A battery that was nearly flat, replaced 40 days ago by one that has since lost ten percent.
	levels := append(falling(80, 3, 60), falling(100, 90, 40)...)
	start := now.Add(-time.Duration(len(levels)) * 24 * time.Hour)
	repo := &batteryRepo{series: dailyLevels(start, levels...), sample: &data.WirelessThermometerData{BatteryLevel: 90}}

	values := queryBatteryOf(t, repo, now)

	if renewed, want := values["battery_renewed_time"], float64(start.Add(60*24*time.Hour).Unix()); renewed != want {
		t.Errorf("renewed: %v, want %v", renewed, want)
	}

	if drain := values["battery_drain_per_day"]; math.Abs(drain-10.0/39) > 0.02 {
		t.Errorf("about a quarter of a percent a day since the new battery, not the fall before it: %v", drain)
	}

	// 90 percent is 49 days on the curve and the battery is 40 days old.
	if left := values["battery_days_left"]; left != 160 {
		t.Errorf("days left: %v", left)
	}
}

func TestQueryBattery_ASmallRiseIsAWobbleAndNotANewBattery(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	repo := &batteryRepo{series: dailyLevels(now.Add(-8*24*time.Hour), 71, 70, 72, 69, 70, 68, 69, 67)}

	values := queryBatteryOf(t, repo, now)

	if _, renewed := values["battery_renewed_time"]; renewed {
		t.Errorf("not renewed: %v", values)
	}

	if drain := values["battery_drain_per_day"]; drain < 0.3 || drain > 0.8 {
		t.Errorf("a slow fall through the wobble: %v", drain)
	}
}

func TestQueryBattery_ABatteryThatDrainsFarMoreSlowlyThanTheCurveHasNoDaysLeft(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	// A lithium cell: 99 percent after 150 days, which the curve has for 7 days.
	repo := &batteryRepo{series: dailyLevels(now.Add(-150*24*time.Hour), falling(100, 99, 150)...), sample: &data.WirelessThermometerData{BatteryLevel: 99}}

	values := queryBatteryOf(t, repo, now)

	if values["battery_level"] != 99 || values["battery_no_estimate"] != noEstimateOffCurve {
		t.Errorf("the level, and that it is off the curve: %v", values)
	}

	if _, left := values["battery_days_left"]; left {
		t.Errorf("no days left: %v", values)
	}
}

func TestQueryBattery_ABatteryThatDrainsFasterThanTheCurveIsStillOnIt(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	// A cell in the cold: 58 percent in 91 days, which the curve takes about 148 days for.
	repo := &batteryRepo{series: dailyLevels(now.Add(-91*24*time.Hour), falling(100, 58, 91)...), sample: &data.WirelessThermometerData{BatteryLevel: 58}}

	values := queryBatteryOf(t, repo, now)

	if _, none := values["battery_no_estimate"]; none {
		t.Errorf("faster is not off the curve: %v", values)
	}

	if left := values["battery_days_left"]; math.Abs(left-onCurve(58).remaining) > 0.001 {
		t.Errorf("days left: %v", left)
	}
}

func TestQueryBattery_ABatteryOlderThanTheHistoryHasNoRenewalAndIsNotCheckedAgainstTheCurve(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	// The history starts when the battery is already at 60 percent: its age is not known.
	repo := &batteryRepo{series: dailyLevels(now.Add(-60*24*time.Hour), falling(60, 40, 60)...), sample: &data.WirelessThermometerData{BatteryLevel: 40}}

	values := queryBatteryOf(t, repo, now)

	if _, renewed := values["battery_renewed_time"]; renewed {
		t.Errorf("no renewal in the history: %v", values)
	}

	if _, none := values["battery_no_estimate"]; none || values["battery_days_left"] != 34 {
		t.Errorf("days left by the curve: %v", values)
	}
}

func TestQueryBattery_ADayWithNoRowIsSkippedAndTooLittleHistoryHasNoDrain(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	repo := &batteryRepo{series: dailyLevels(now.Add(-4*24*time.Hour), 90, -1, 89, -1, 88), sample: &data.WirelessThermometerData{BatteryLevel: 88}}

	values := queryBatteryOf(t, repo, now)

	if values["battery_level"] != 88 {
		t.Errorf("%v", values)
	}

	if _, drain := values["battery_drain_per_day"]; drain {
		t.Errorf("four days is too little for a drain: %v", values)
	}

	if _, left := values["battery_days_left"]; !left {
		t.Errorf("the curve does not need a drain: %v", values)
	}

	// A level that is not falling has no drain.
	repo = &batteryRepo{series: dailyLevels(now.Add(-20*24*time.Hour), 80, 81, 80, 79, 80, 81, 80, 81, 80, 80)}

	if _, drain := queryBatteryOf(t, repo, now)["battery_drain_per_day"]; drain {
		t.Error("no drain for a level that holds")
	}
}

func TestQueryBattery_TheLevelIsThatOfTheNewestSampleAndNoHistoryOrATruncatedAnswerGivesTheLevelOnly(t *testing.T) {
	now := day.Add(400 * 24 * time.Hour)
	sample := &data.WirelessThermometerData{BatteryLevel: 96}

	for name, repo := range map[string]*batteryRepo{
		"no history": {err: tracking.ErrNoData, sample: sample},
		"truncated":  {series: dailyLevels(now.Add(-3*24*time.Hour), 30, 29, 28), truncated: true, sample: sample},
		"no column":  {series: tracking.Series{}, sample: sample},
	} {
		values := queryBatteryOf(t, repo, now)

		if len(values) != 2 || values["battery_level"] != 96 || values["battery_no_estimate"] != noEstimateNoHistory {
			t.Errorf("%s: the level, and that there is no history to estimate from: %v", name, values)
		}
	}

	// With no sample there is nothing to say.
	repo := &batteryRepo{err: tracking.ErrNoData}

	if response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100)); err != nil || len(response.Times) != 0 {
		t.Errorf("%v %+v", err, response)
	}

	// A history of no levels is the same.
	repo = &batteryRepo{series: dailyLevels(now.Add(-3*24*time.Hour), -1, -1, -1)}

	if response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100)); err != nil || len(response.Times) != 0 {
		t.Errorf("%v %+v", err, response)
	}

	if queryBatteryOfNil(now) {
		t.Error("no repo is an empty response")
	}
}

func queryBatteryOfNil(now time.Time) bool {
	response, err := queryBattery(context.Background(), nil, climateRequest(day, now, 100))

	return err != nil || len(response.Times) != 0
}

func TestBatteryResponse_NoLevelsIsAnEmptyResponse(t *testing.T) {
	if len(batteryResponse(nil, day).Times) != 0 {
		t.Error("an empty response")
	}
}
