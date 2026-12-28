package environment

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/tracking"
)

const (
	// batteryLookback is how far back the battery's levels are read. A battery older than this has its level and drain, and no
	// renewal date.
	batteryLookback = 400 * 24 * time.Hour
	// batteryBucket is how finely the levels are read: the last level of each day. A level that wobbles between two values all day
	// is one point a day, so the number of points does not depend on how much it wobbles.
	batteryBucket = 24 * time.Hour
	// batteryMaxDays is the most points a lookback holds, with room to spare.
	batteryMaxDays = 500
	// batteryDrainWindow is how much of the time since the last renewal the drain is found from. Recent levels say how fast the battery
	// is draining now, which is faster than it did when it was new.
	batteryDrainWindow = 45 * 24 * time.Hour
	// batteryMinSpan and batteryMinPoints are what a drain needs: levels over long enough, and enough of them, that the slope is more
	// than a guess.
	batteryMinSpan   = 7 * 24 * time.Hour
	batteryMinPoints = 4
	// batteryRenewalRise is how far the level must rise from one day to the next to count as a new battery. A smaller rise is a battery
	// that wobbles before it settles lower, which says nothing about its drain except that it is noisy.
	batteryRenewalRise = 10
	// batteryNewLevel is the level a battery that has not drained yet is at least at, so a level that starts there is a battery whose
	// age is known even if its renewal is older than the history.
	batteryNewLevel = 95
	// A battery is off the curve if it is older than batteryOffCurveFactor times the age the curve gives for its level, plus
	// batteryOffCurveSlack. That is a battery that drains far more slowly than the alkaline cells the curve is of, such as lithium. One
	// that drains faster is not: cold does that to any cell, and its estimate is only pessimistic.
	batteryOffCurveFactor = 1.5
	batteryOffCurveSlack  = 30.0
)

// The reasons there is no estimate of the time left, the value of the battery_no_estimate column. The page words them.
const (
	noEstimateOffCurve  = 1
	noEstimateNoHistory = 2
)

// curvePoint is what the batteries that have been used up say about a level: how many days it takes a battery to reach it, and how
// many it has left once it does.
type curvePoint struct {
	level     float64
	elapsed   float64
	remaining float64
}

// batteryCurve is the typical discharge of the alkaline AAA cells in the thermometers, from level 100 to level 0, one point every five
// percent. A cell drains slowly until about 60 percent and then faster, so a straight line through the recent levels says far too
// long. The values are medians over seven batteries that were used from full to empty, which lasted 184 to 283 days (median 212), and
// of the days left for the levels of a few more that ran only part of the way. See the spec for how they were found, and the
// scripts/batterycurve.py that finds them again.
var batteryCurve = []curvePoint{
	{100, 0, 212}, {95, 33, 177}, {90, 49, 160}, {85, 62, 149}, {80, 78, 131}, {75, 91, 118}, {70, 105, 104}, {65, 128, 81},
	{60, 145, 66}, {55, 154, 57}, {50, 162, 48}, {45, 168, 40}, {40, 174, 34}, {35, 184, 24}, {30, 189, 19}, {25, 196, 13},
	{20, 201, 9}, {15, 204, 6}, {10, 208, 4}, {5, 209, 2}, {0, 212, 0},
}

// onCurve is the curve at a level, between its points. A level above 100 or below 0 is the nearest end.
func onCurve(level float64) curvePoint {
	level = math.Max(0, math.Min(100, level))

	for i := 1; i < len(batteryCurve); i++ {
		upper, lower := batteryCurve[i-1], batteryCurve[i]

		if level >= lower.level {
			t := (upper.level - level) / (upper.level - lower.level)

			return curvePoint{
				level:     level,
				elapsed:   upper.elapsed + t*(lower.elapsed-upper.elapsed),
				remaining: upper.remaining + t*(lower.remaining-upper.remaining),
			}
		}
	}

	return batteryCurve[len(batteryCurve)-1]
}

// batteryPoint is the battery level at a time.
type batteryPoint struct {
	at    time.Time
	level float64
}

// queryBattery reads how the battery level has changed in the lookback, a level for each day, for its level, for when it was last
// renewed (the last rise of ten points or more from one day to the next), for the drain over the last weeks, and for how long it has
// left by where its level is on the curve of the batteries that have been used up.
func queryBattery(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	now := request.To

	if now.IsZero() {
		now = time.Now()
	}

	// The level is what the newest sample says, and not the last of the days below, which can be a few hours old.
	current, hasCurrent := currentBatteryLevel(ctx, repo, now)
	result := repo.Range(ctx, tracking.RangeQuery{
		From: now.Add(-batteryLookback), To: now, Bucket: tracking.Bucket{Width: batteryBucket}, Limit: batteryMaxDays,
		Fields: []tracking.SeriesField{{Field: "BatteryLevel", Aggregate: tracking.AggregateLast}},
	})

	if err := periodError(result.Error); err != nil {
		return spi.DataResponse{}, err
	}

	levelOnly := func() spi.DataResponse {
		if !hasCurrent {
			return spi.DataResponse{}
		}

		return rowResponse(now, []scalar{{"battery_level", "%", current}, {"battery_no_estimate", "", noEstimateNoHistory}})
	}

	series := result.Result

	if errors.Is(result.Error, tracking.ErrNoData) || series.Truncated || len(series.Columns) == 0 {
		return levelOnly(), nil
	}

	var points []batteryPoint

	for i, value := range series.Columns[0].Values {
		if level, ok := toFloat(value); ok && i < len(series.Times) {
			points = append(points, batteryPoint{at: series.Times[i], level: level})
		}
	}

	if len(points) == 0 {
		return levelOnly(), nil
	}

	if hasCurrent {
		points = append(points, batteryPoint{at: now, level: current})
	}

	return batteryResponse(points, now), nil
}

// currentBatteryLevel is the battery level of the newest sample, if it has one.
func currentBatteryLevel(ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) (float64, bool) {
	sample := repo.SampleAsOf(ctx, now)

	if sample.Error != nil {
		return 0, false
	}

	row, ok := sample.Result.Data.(data.WirelessThermometerData)

	if !ok || row.BatteryLevel <= 0 {
		return 0, false
	}

	return float64(row.BatteryLevel), true
}

// batteryResponse is the response of the battery source for the levels the battery has had, oldest first.
func batteryResponse(points []batteryPoint, now time.Time) spi.DataResponse {
	if len(points) == 0 {
		return spi.DataResponse{}
	}

	latest := points[len(points)-1]
	values := []scalar{{"battery_level", "%", latest.level}}

	// The level jumps up when the battery is renewed, and what came before says nothing about this battery. A small rise is a wobble,
	// and stays in the line the drain is found from.
	segment := 0

	for i := 1; i < len(points); i++ {
		if points[i].level-points[i-1].level >= batteryRenewalRise {
			segment = i
		}
	}

	if segment > 0 {
		values = append(values, scalar{"battery_renewed_time", "s", epochSeconds(points[segment].at)})
	}

	if drain, span, ok := batteryDrain(recentPoints(points[segment:])); ok {
		values = append(values, scalar{"battery_drain_per_day", "%/day", drain}, scalar{"battery_span_days", "days", span.Hours() / 24})
	}

	// How old the battery is is known if its renewal is in the history, or it started at a level only a new battery has. Otherwise
	// the history starts in the middle of its life, and it is not known how it compares to the curve.
	here := onCurve(latest.level)

	if segment > 0 || points[0].level >= batteryNewLevel {
		age := latest.at.Sub(points[segment].at).Hours() / 24

		if age > here.elapsed*batteryOffCurveFactor+batteryOffCurveSlack {
			return rowResponse(now, append(values, scalar{"battery_no_estimate", "", noEstimateOffCurve}))
		}
	}

	return rowResponse(now, append(values, scalar{"battery_days_left", "days", here.remaining}))
}

// recentPoints is the levels of the drain window before the last of them.
func recentPoints(points []batteryPoint) []batteryPoint {
	from := points[len(points)-1].at.Add(-batteryDrainWindow)

	for i, point := range points {
		if !point.at.Before(from) {
			return points[i:]
		}
	}

	return points
}

// batteryDrain is how many percent a day the levels fall, by least squares through them, and the time they cover. It reports false if
// there are too few levels or they cover too little time, or if the line does not fall.
func batteryDrain(points []batteryPoint) (perDay float64, span time.Duration, ok bool) {
	if len(points) < batteryMinPoints {
		return 0, 0, false
	}

	span = points[len(points)-1].at.Sub(points[0].at)

	if span < batteryMinSpan {
		return 0, 0, false
	}

	origin := points[0].at
	var sumX, sumY, sumXY, sumXX float64
	n := float64(len(points))

	for _, point := range points {
		x := point.at.Sub(origin).Hours() / 24

		sumX += x
		sumY += point.level
		sumXY += x * point.level
		sumXX += x * x
	}

	denominator := n*sumXX - sumX*sumX

	if denominator == 0 {
		return 0, 0, false
	}

	slope := (n*sumXY - sumX*sumY) / denominator

	if slope >= 0 {
		return 0, 0, false
	}

	return -slope, span, true
}
