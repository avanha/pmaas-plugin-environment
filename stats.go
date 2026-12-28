package environment

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/tracking"
)

// The data sources of the stats on a detail page. They answer in the shape of every data source, a time column and named columns,
// with one row for the numbers of a block (the time is when the answer is for) and a row for each day for the table.
const (
	// CurrentSource is the entity's live state: the reading, its dew point, the extremes of today, the battery and the signal.
	CurrentSource = "current"
	// PeriodSource is the high, low and average of the requested range, with the times of the extremes.
	PeriodSource = "period"
	// DailySource is a row for each calendar day of the requested range: the high, low and average of each day.
	DailySource = "daily"
	// RuntimeSource is how long a thermostat heated and cooled in the requested range, and for how long it was observed.
	RuntimeSource = "runtime"
	// StateSource is what a thermostat's HVAC was doing in the requested range, as a row for each stretch of one state.
	StateSource = "state"
	// EcoSource is whether eco mode was on in the requested range, as a row for each stretch, like StateSource.
	EcoSource = "eco"
	// BatterySource is the battery level, when it was last renewed, and an estimate of how fast it is draining and when it will be empty.
	BatterySource = "battery"
)

const (
	// periodBucket is how finely the range is grouped to find its extremes, which are then looked up exactly in their own bucket.
	periodBucket = time.Hour
	// longPeriod is a range so long that a day is the bucket instead, to keep the number of buckets down.
	longPeriod = 40 * 24 * time.Hour

	// batteryLookback is how far back the battery's changes are read for the estimate.
	batteryLookback = 120 * 24 * time.Hour
	// batteryMaxChanges is how many changes of the level are read, which a battery that wobbles can exceed in the lookback.
	batteryMaxChanges = 2000
	// batteryMinSpan and batteryMinChanges are what an estimate needs: a battery that has been draining long enough, and changed
	// enough, that the slope is more than a guess.
	batteryMinSpan    = 7 * 24 * time.Hour
	batteryMinChanges = 3
	// batteryRenewalRise is how far the level must rise at once to count as a new battery. A smaller rise is a battery that wobbles
	// before it settles lower, which says nothing about its drain except that it is noisy.
	batteryRenewalRise = 10
	// batteryMaxEstimate is the longest estimate worth giving, which at this point is more a statement that it is not draining.
	batteryMaxEstimate = 3650
)

// scalar is a value of a block of stats: the name of its column, its unit, and the number.
type scalar struct {
	name  string
	unit  string
	value float64
}

func epochSeconds(t time.Time) float64 {
	return float64(t.UnixNano()) / 1e9
}

// rowResponse is the response of a source that answers with one row of numbers, at the time given.
func rowResponse(at time.Time, values []scalar) spi.DataResponse {
	response := spi.DataResponse{Times: []float64{epochSeconds(at)}}

	for _, value := range values {
		number := value.value
		response.Columns = append(response.Columns, spi.DataColumn{Name: value.name, Unit: value.unit, Values: []*float64{&number}})
	}

	return response
}

func completedDataResult(response spi.DataResponse) <-chan spi.DataResult {
	resultCh := make(chan spi.DataResult, 1)
	resultCh <- spi.DataResult{Response: response}
	close(resultCh)

	return resultCh
}

// liveHolder is an entity that can say what its state is now.
type liveHolder interface {
	Live() thermometer.Live
}

// currentDataSource answers with the live state of the entity. It needs no query: it reads the entity, on the plugin goroutine
// which owns it, so it is as fresh as the entity is.
func (p *plugin) currentDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	tracked, found := p.findEntity(entityId)

	if !found || p.state.stopped {
		return failedDataResult(spi.ErrDataNotFound)
	}

	holder, ok := tracked.(liveHolder)

	if !ok {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return completedDataResult(currentResponse(holder.Live(), request.To))
}

// currentResponse is the response of the current source for a live state. A thing the entity does not have has no column.
func currentResponse(live thermometer.Live, at time.Time) spi.DataResponse {
	if !live.HasReading {
		return spi.DataResponse{}
	}

	values := []scalar{
		{"temperature", "C", live.Temperature},
		{"reading_time", "s", epochSeconds(live.ReadingTime)},
	}

	if live.HasHumidity {
		values = append(values, scalar{"humidity", "%", live.Humidity})

		if dewPoint, ok := thermometer.DewPoint(live.Temperature, live.Humidity); ok {
			values = append(values, scalar{"dew_point", "C", dewPoint})
		}
	}

	if live.HasTemperatureExtremes {
		values = append(values,
			scalar{"today_temperature_max", "C", live.TemperatureHigh}, scalar{"today_temperature_max_time", "s", epochSeconds(live.TemperatureHighTime)},
			scalar{"today_temperature_min", "C", live.TemperatureLow}, scalar{"today_temperature_min_time", "s", epochSeconds(live.TemperatureLowTime)})
	}

	if live.HasHumidity && live.HasHumidityExtremes {
		values = append(values,
			scalar{"today_humidity_max", "%", live.HumidityHigh}, scalar{"today_humidity_max_time", "s", epochSeconds(live.HumidityHighTime)},
			scalar{"today_humidity_min", "%", live.HumidityLow}, scalar{"today_humidity_min_time", "s", epochSeconds(live.HumidityLowTime)})
	}

	if live.HasBattery {
		values = append(values, scalar{"battery", "%", float64(live.Battery)}, scalar{"battery_time", "s", epochSeconds(live.BatteryTime)})
	}

	if live.HasRSSI {
		values = append(values, scalar{"rssi", "dBm", float64(live.RSSI)}, scalar{"rssi_time", "s", epochSeconds(live.RSSITime)})
	}

	if live.HasHvac {
		values = append(values, scalar{"hvac_status", "", hvacCode(live.HvacStatus)})

		if code, ok := modeCode(live.Mode); ok {
			values = append(values, scalar{"mode", "", code})
		}

		if live.EcoMode != "" {
			values = append(values, scalar{"eco", "", ecoCode(live.EcoMode)})
		}

		if !live.HvacStatusSince.IsZero() {
			values = append(values, scalar{"hvac_since", "s", epochSeconds(live.HvacStatusSince)})
		}

		if live.HasHeatSetpoint {
			values = append(values, scalar{"heat_setpoint", "C", live.HeatSetpoint})
		}

		if live.HasCoolSetpoint {
			values = append(values, scalar{"cool_setpoint", "C", live.CoolSetpoint})
		}

		values = append(values, scalar{"connectivity", "", float64(live.Connectivity)})

		if !live.ConnectivitySince.IsZero() {
			values = append(values, scalar{"connectivity_since", "s", epochSeconds(live.ConnectivitySince)})
		}
	}

	return rowResponse(at, values)
}

// periodDataSource starts the query of the stats of the requested range. Only a wireless thermometer has a signal strength.
func (p *plugin) periodDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	kind := p.kindOf(entityId)

	if kind == kindUnknown {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryPeriod(ctx, repo, request, kind == kindWirelessThermometer)
	})
}

func (p *plugin) dailyDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryDaily(ctx, repo, request)
	})
}

func (p *plugin) batteryDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	if p.kindOf(entityId) != kindWirelessThermometer {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryBattery(ctx, repo, request)
	})
}

// periodMetric is a field whose stats are read, and under what name and unit.
type periodMetric struct {
	field string
	name  string
	unit  string
	// timed is whether the times of its extremes are looked up, which costs a small query each.
	timed bool
}

// The aggregates read for each metric, in the order of its columns in the query.
var periodAggregates = []tracking.Aggregate{tracking.AggregateMin, tracking.AggregateMax, tracking.AggregateAvg, tracking.AggregateCount}

// extreme is the lowest or highest value of a metric, and the start of the bucket it was in.
type extreme struct {
	found  bool
	value  float64
	bucket time.Time
}

// queryPeriod reads the high, low and average of a range, and when the high and the low were. The range is grouped into hours, a
// single query that gives each hour's lowest, highest and average and how many readings it has. The extremes are the extremes of
// those, and the average is weighted by the readings of each hour. Then each extreme is looked up in its own hour, with the raw rows
// of just that hour, to say when it was.
func queryPeriod(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, withSignal bool) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	metrics := []periodMetric{
		{"Temperature", "temperature", "C", true},
		{"Humidity", "humidity", "%", true},
	}

	if withSignal {
		metrics = append(metrics, periodMetric{"RSSI", "rssi", "dBm", false})
	}

	width := periodBucket

	if request.To.Sub(request.From) > longPeriod {
		width = 24 * time.Hour
	}

	var fields []tracking.SeriesField

	for _, metric := range metrics {
		for _, aggregate := range periodAggregates {
			fields = append(fields, tracking.SeriesField{Field: metric.field, Aggregate: aggregate})
		}
	}

	result := repo.Range(ctx, tracking.RangeQuery{From: request.From, To: request.To, Fields: fields, Bucket: tracking.Bucket{Width: width}})

	if err := periodError(result.Error); err != nil {
		return spi.DataResponse{}, err
	}

	if errors.Is(result.Error, tracking.ErrNoData) {
		return spi.DataResponse{}, nil
	}

	series := result.Result
	var values []scalar

	for i, metric := range metrics {
		base := i * len(periodAggregates)

		if base+len(periodAggregates) > len(series.Columns) {
			break
		}

		low, high, average, readings := reducePeriod(series, base)

		if readings == 0 {
			continue
		}

		if metric.name == "temperature" {
			values = append(values, scalar{"readings", "", float64(readings)})
		}

		values = append(values, scalar{metric.name + "_min", metric.unit, low.value})

		if metric.timed {
			values = append(values, scalar{metric.name + "_min_time", "s", epochSeconds(
				extremeTime(ctx, repo, request, metric.field, low, width))})
		}

		values = append(values, scalar{metric.name + "_max", metric.unit, high.value})

		if metric.timed {
			values = append(values, scalar{metric.name + "_max_time", "s", epochSeconds(
				extremeTime(ctx, repo, request, metric.field, high, width))})
		}

		values = append(values, scalar{metric.name + "_avg", metric.unit, average})
	}

	if err := ctx.Err(); err != nil {
		return spi.DataResponse{}, err
	}

	if len(values) == 0 {
		return spi.DataResponse{}, nil
	}

	return rowResponse(request.To, values), nil
}

// periodError is the error of a range query as the data endpoint should see it: no data is not an error, and too many rows is a bad request.
func periodError(err error) error {
	switch {
	case err == nil, errors.Is(err, tracking.ErrNoData):
		return nil
	case errors.Is(err, tracking.ErrTooManyRows):
		return fmt.Errorf("%w: %v", spi.ErrDataBadRequest, err)
	default:
		return err
	}
}

// reducePeriod reads the four columns of a metric, at base, as one: the lowest and highest values with the bucket each was in, and
// the average weighted by how many readings each bucket had, and how many readings there were.
func reducePeriod(series tracking.Series, base int) (low extreme, high extreme, average float64, readings int64) {
	var sum float64

	for row, start := range series.Times {
		count, hasCount := toFloat(series.Columns[base+3].Values[row])

		if !hasCount || count <= 0 {
			continue
		}

		if minimum, ok := toFloat(series.Columns[base].Values[row]); ok && (!low.found || minimum < low.value) {
			low = extreme{found: true, value: minimum, bucket: start}
		}

		if maximum, ok := toFloat(series.Columns[base+1].Values[row]); ok && (!high.found || maximum > high.value) {
			high = extreme{found: true, value: maximum, bucket: start}
		}

		if mean, ok := toFloat(series.Columns[base+2].Values[row]); ok {
			sum += mean * count
			readings += int64(count)
		}
	}

	if readings > 0 {
		average = sum / float64(readings)
	}

	return low, high, average, readings
}

// extremeTime is when a field had the value of an extreme: the first row in its bucket that has it. If that cannot be found, because
// the rows are not there any more or the query failed, it is the start of the bucket, which is no more than the bucket off.
func extremeTime(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, field string, found extreme, width time.Duration) time.Time {
	from, to := found.bucket, found.bucket.Add(width)

	if from.Before(request.From) {
		from = request.From
	}

	if to.After(request.To) {
		to = request.To
	}

	result := repo.Range(ctx, tracking.RangeQuery{From: from, To: to, Fields: []tracking.SeriesField{{Field: field}}, Limit: 5000})

	if result.Error == nil && len(result.Result.Columns) == 1 {
		for row, value := range result.Result.Columns[0].Values {
			if number, ok := toFloat(value); ok && math.Abs(number-found.value) < 1e-4 {
				return result.Result.Times[row]
			}
		}
	}

	return from
}

// dailySpecs are the columns of the daily table, in the order they are asked for.
var dailySpecs = []seriesSpec{
	{field: "Temperature", name: "temperature_min", unit: "C"},
	{field: "Temperature", name: "temperature_avg", unit: "C"},
	{field: "Temperature", name: "temperature_max", unit: "C"},
	{field: "Humidity", name: "humidity_min", unit: "%", optional: true},
	{field: "Humidity", name: "humidity_avg", unit: "%", optional: true},
	{field: "Humidity", name: "humidity_max", unit: "%", optional: true},
}

var dailyAggregates = []tracking.Aggregate{
	tracking.AggregateMin, tracking.AggregateAvg, tracking.AggregateMax,
	tracking.AggregateMin, tracking.AggregateAvg, tracking.AggregateMax,
}

// queryDaily reads a row for each calendar day of the range, in the zone of the request, or each 24 hours if the zone has no name a
// database can use.
func queryDaily(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	fields := make([]tracking.SeriesField, len(dailySpecs))

	for i, spec := range dailySpecs {
		fields[i] = tracking.SeriesField{Field: spec.field, Aggregate: dailyAggregates[i]}
	}

	bucket := tracking.Bucket{Width: 24 * time.Hour}

	if request.Location != nil && request.Location != time.Local && request.Location.String() != "Local" {
		bucket = tracking.Bucket{CalendarDay: true, TimeZone: request.Location.String()}
	}

	result := repo.Range(ctx, tracking.RangeQuery{From: request.From, To: request.To, Fields: fields, Bucket: bucket})

	if err := periodError(result.Error); err != nil {
		return spi.DataResponse{}, err
	}

	if errors.Is(result.Error, tracking.ErrNoData) {
		return spi.DataResponse{}, nil
	}

	return seriesResponse(result.Result, dailySpecs), nil
}

// batteryPoint is the battery level at a time.
type batteryPoint struct {
	at    time.Time
	level float64
}

// queryBattery reads how the battery level has changed lately, for its level, for when it was last renewed, and for an estimate of its
// drain: the slope of a straight line through the levels since the last time the level rose by ten points or more (a new battery, or a recharge). An
// estimate needs a week of that and three changes, and none is made for a level that is not falling.
func queryBattery(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	now := request.To

	if now.IsZero() {
		now = time.Now()
	}

	// The level is what the newest sample says, and not the last change in the list below, which is the newest only if the list is whole.
	current, hasCurrent := currentBatteryLevel(ctx, repo, now)
	from := now.Add(-batteryLookback)
	result := repo.Transitions(ctx, tracking.TransitionsQuery{From: from, To: now, Field: "BatteryLevel", Limit: batteryMaxChanges})

	if err := periodError(result.Error); err != nil {
		return spi.DataResponse{}, err
	}

	levelOnly := func() spi.DataResponse {
		if !hasCurrent {
			return spi.DataResponse{}
		}

		return rowResponse(now, []scalar{{"battery_level", "%", current}})
	}

	// A level that wobbles can change more often than the list holds, and what comes back is then the oldest changes, which are of
	// another battery. That is not history to estimate from.
	if errors.Is(result.Error, tracking.ErrNoData) || result.Result.Truncated {
		return levelOnly(), nil
	}

	var points []batteryPoint

	if level, ok := toFloat(result.Result.Start); ok {
		points = append(points, batteryPoint{at: from, level: level})
	}

	for _, item := range result.Result.Items {
		if level, ok := toFloat(item.Value); ok {
			points = append(points, batteryPoint{at: item.Time, level: level})
		}
	}

	if len(points) == 0 {
		return levelOnly(), nil
	}

	if hasCurrent {
		points[len(points)-1].level = current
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

	if drain, span, ok := batteryDrain(points[segment:]); ok {
		values = append(values, scalar{"battery_drain_per_day", "%/day", drain}, scalar{"battery_span_days", "days", span.Hours() / 24},
			scalar{"battery_changes", "", float64(len(points[segment:]) - 1)})

		if days := latest.level / drain; days <= batteryMaxEstimate {
			values = append(values, scalar{"battery_days_left", "days", days})
		}
	}

	return rowResponse(now, values)
}

// batteryDrain is how many percent a day the levels fall, by least squares through them, and the time they cover. It reports false if
// there are too few levels or they cover too little time, or if the line does not fall.
func batteryDrain(points []batteryPoint) (perDay float64, span time.Duration, ok bool) {
	if len(points) < batteryMinChanges+1 {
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
