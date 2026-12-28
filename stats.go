package environment

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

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
	thermostat := p.kindOf(entityId) == kindThermostat

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryDaily(ctx, repo, request, thermostat, time.Now())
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
	{Field: "Temperature", Name: "temperature_min", Unit: "C"},
	{Field: "Temperature", Name: "temperature_avg", Unit: "C"},
	{Field: "Temperature", Name: "temperature_max", Unit: "C"},
	{Field: "Humidity", Name: "humidity_min", Unit: "%", Optional: true},
	{Field: "Humidity", Name: "humidity_avg", Unit: "%", Optional: true},
	{Field: "Humidity", Name: "humidity_max", Unit: "%", Optional: true},
}

var dailyAggregates = []tracking.Aggregate{
	tracking.AggregateMin, tracking.AggregateAvg, tracking.AggregateMax,
	tracking.AggregateMin, tracking.AggregateAvg, tracking.AggregateMax,
}

// queryDaily reads a row for each calendar day of the range, in the zone of the request, or each 24 hours if the zone has no name a
// database can use. For a thermostat each day also has the time its HVAC heated and cooled (see addHvacDays).
func queryDaily(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, thermostat bool, now time.Time) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	fields := make([]tracking.SeriesField, len(dailySpecs))

	for i, spec := range dailySpecs {
		fields[i] = tracking.SeriesField{Field: spec.Field, Aggregate: dailyAggregates[i]}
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

	response := seriesResponse(result.Result, dailySpecs)

	if !thermostat || len(response.Times) == 0 {
		return response, nil
	}

	segments, err := hvacTimeline(ctx, repo, request, now)

	switch {
	case ctx.Err() != nil:
		return spi.DataResponse{}, ctx.Err()
	case errors.Is(err, spi.ErrDataBadRequest):
		// A range with more changes than can be added up has its days without the times, and not as an error: the rest of them are
		// still what it was asked for.
		return response, nil
	case err != nil:
		return spi.DataResponse{}, err
	}

	return addHvacDays(response, segments, bucket), nil
}
