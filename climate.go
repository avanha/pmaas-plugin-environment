package environment

import (
	"context"
	"errors"
	"fmt"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"math"
	"reflect"
	"time"

	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/tracking"
)

// ClimateSource is the name of the data source of the temperature and humidity of a thermometer or thermostat.
const ClimateSource = "climate"

// SignalSource is the name of the data source of the battery level and signal strength (RSSI) of a wireless thermometer.
const SignalSource = "signal"

// seriesSpec describes a column of a data source's response: the field of the entity's history it reads, the column's name and unit,
// and whether the column is left out when no row has a value (a sensor that has no humidity, or no battery, stores none).
type seriesSpec struct {
	field    string
	name     string
	unit     string
	optional bool
	// last is whether the field is stored when it changes, which a bucket can only answer with its last value: an average of it is
	// not defined, and the history refuses to compute one.
	last bool
	// zeroIsGap is whether a value of zero is a gap: a setpoint of zero was never set, only not known.
	zeroIsGap bool
}

var (
	climateSpecs = []seriesSpec{
		{field: "Temperature", name: "temperature", unit: "C"},
		{field: "Humidity", name: "humidity", unit: "%", optional: true},
	}
	// Battery is stored when it changes, so a bucket or row without one carries the last (see the history repo).
	// thermostatSpecs add the setpoints to the climate. They are stored on change, so a bucket has its last value, and a mode that
	// does not use one has none.
	thermostatSpecs = []seriesSpec{
		{field: "Temperature", name: "temperature", unit: "C"},
		{field: "Humidity", name: "humidity", unit: "%", optional: true},
		{field: "HeatSetpoint", name: "heat_setpoint", unit: "C", optional: true, last: true, zeroIsGap: true},
		{field: "CoolSetpoint", name: "cool_setpoint", unit: "C", optional: true, last: true, zeroIsGap: true},
	}

	signalSpecs = []seriesSpec{
		{field: "BatteryLevel", name: "battery", unit: "%", optional: true, last: true},
		{field: "RSSI", name: "rssi", unit: "dBm", optional: true},
	}
)

// bucketSteps are the bucket widths a graph is grouped by, smallest first. A day is the largest: a range that needs more is still
// grouped by the day.
var bucketSteps = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// historyHolder is an entity that can be asked for its history repo.
type historyHolder interface {
	HistoryRepo() tracking.TrackableHistoryRepo
}

// registerDataSources registers the data sources of the pages of this plugin's entities, which are registered by their type.
func (p *plugin) registerDataSources() {
	// WirelessThermometer and Thermostat are interfaces with the same methods, so each is assignable to the other, and the core takes the
	// first registration of a name that an entity's type fits: one is as good as the other. So a source is registered under both types,
	// and finds out what the entity it is asked about really is (see kindOf), and answers for it, or says there is no such source.
	for _, entityType := range []reflect.Type{entities.WirelessThermometerType, entities.ThermostatType} {
		p.state.container.RegisterEntityDataSource(entityType, ClimateSource, p.climateDataSource)
		p.state.container.RegisterEntityDataSource(entityType, CurrentSource, p.currentDataSource)
		p.state.container.RegisterEntityDataSource(entityType, DailySource, p.dailyDataSource)
		p.state.container.RegisterEntityDataSource(entityType, PeriodSource, p.periodDataSource)
		p.state.container.RegisterEntityDataSource(entityType, SignalSource, p.signalDataSource)
		p.state.container.RegisterEntityDataSource(entityType, BatterySource, p.batteryDataSource)
		p.state.container.RegisterEntityDataSource(entityType, RuntimeSource, p.runtimeDataSource)
		p.state.container.RegisterEntityDataSource(entityType, StateSource, p.stateDataSource)
	}
}

// entityKind is what an entity this plugin hosts is, which its type as a data source is registered under cannot say.
type entityKind int

const (
	kindUnknown entityKind = iota
	kindWirelessThermometer
	kindThermostat
)

// kindOf is the kind of the entity with the PMAAS id. It runs on the plugin goroutine.
func (p *plugin) kindOf(pmaasEntityId string) entityKind {
	tracked, found := p.findEntity(pmaasEntityId)

	if !found {
		return kindUnknown
	}

	switch tracked.(type) {
	case *thermometer.Thermostat:
		return kindThermostat
	case *thermometer.WirelessThermometer:
		return kindWirelessThermometer
	default:
		return kindUnknown
	}
}

// climateDataSource starts the query for the temperature and humidity of an entity. It runs on the plugin goroutine, where it finds
// the entity and its repo, and hands the query to a goroutine of its own, which the plugin waits for when it stops (see StartDataQuery).
func (p *plugin) climateDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	switch p.kindOf(entityId) {
	case kindThermostat:
		// The climate, and the setpoints. A thermostat that reports its changes writes a row only when something changes, so the buckets
		// of a quiet stretch are empty and are filled in with the value it had (see carryAcrossQuietBuckets).
		carry := p.isPushTracked(entityId)

		return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
			if carry {
				return querySeriesCarrying(ctx, repo, request, thermostatSpecs, time.Now())
			}

			return querySeries(ctx, repo, request, thermostatSpecs)
		})
	case kindWirelessThermometer:
		return p.startSeriesQuery(entityId, request, climateSpecs)
	default:
		return failedDataResult(spi.ErrDataNotFound)
	}
}

// signalDataSource starts the query for the battery level and signal strength of an entity, as climateDataSource does for its climate.
func (p *plugin) signalDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	// A thermostat is not battery powered and has no radio signal to measure.
	if p.kindOf(entityId) != kindWirelessThermometer {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startSeriesQuery(entityId, request, signalSpecs)
}

// isPushTracked says whether the entity with the PMAAS id is tracked by its changes and not at an interval. It runs on the plugin
// goroutine.
func (p *plugin) isPushTracked(pmaasEntityId string) bool {
	tracked, found := p.findEntity(pmaasEntityId)

	if !found {
		return false
	}

	configured, ok := tracked.(interface{ TrackingConfig() tracking.Config })

	return ok && configured.TrackingConfig().TrackingMode == tracking.ModePush
}

func (p *plugin) startSeriesQuery(entityId string, request spi.DataRequest, specs []seriesSpec) <-chan spi.DataResult {
	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return querySeries(ctx, repo, request, specs)
	})
}

// startQuery finds the entity and its repo on the plugin goroutine, and runs the query on a goroutine of its own that the plugin
// waits for when it stops (see StartDataQuery).
func (p *plugin) startQuery(
	entityId string, request spi.DataRequest,
	run func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error)) <-chan spi.DataResult {
	holder, found := p.findHistoryHolder(entityId)

	// A query started after Stop began could not be waited for.
	if !found || p.state.stopped {
		return failedDataResult(spi.ErrDataNotFound)
	}

	repo := holder.HistoryRepo()

	// The query ends when the request does, and when the plugin stops.
	ctx, cancel := context.WithCancel(request.Context)
	stop := context.AfterFunc(p.state.workersCtx, cancel)

	return spi.StartDataQuery(ctx, &p.state.workers, func(ctx context.Context) (spi.DataResponse, error) {
		defer cancel()
		defer stop()

		return run(ctx, repo)
	})
}

// findHistoryHolder finds the entity with the PMAAS id among the entities this plugin hosts. It runs on the plugin goroutine.
func (p *plugin) findHistoryHolder(pmaasEntityId string) (historyHolder, bool) {
	tracked, found := p.findEntity(pmaasEntityId)

	if !found {
		return nil, false
	}

	holder, ok := tracked.(historyHolder)

	return holder, ok
}

// findEntity finds the entity with the PMAAS id among the entities this plugin hosts. It runs on the plugin goroutine.
func (p *plugin) findEntity(pmaasEntityId string) (any, bool) {
	for _, tracked := range p.state.entities {
		if tracked.GetPmaasEntityId() == pmaasEntityId {
			return tracked, true
		}
	}

	return nil, false
}

func failedDataResult(err error) <-chan spi.DataResult {
	resultCh := make(chan spi.DataResult, 1)
	resultCh <- spi.DataResult{Err: err}
	close(resultCh)

	return resultCh
}

// queryClimate reads the temperature and humidity of an entity over the requested range. It returns the rows as they are stored if they
// are no more than the requester can use, and otherwise rows grouped into equal buckets, each the average of its rows: a bucket
// with no rows is empty, and nothing is interpolated (see 3.11 of the entity history spec). An entity with no repo, or no history in
// the range, has an empty response, and a humidity column only if some reading had humidity.
func queryClimate(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest) (spi.DataResponse, error) {
	return querySeries(ctx, repo, request, climateSpecs)
}

// querySeries is queryClimate for any list of columns: the same raw query, and the same fall back to buckets.
func querySeries(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, specs []seriesSpec) (spi.DataResponse, error) {
	return querySeriesCarrying(ctx, repo, request, specs, time.Time{})
}

// querySeriesCarrying is querySeries for an entity that writes a row only when something changes: a bucket with no rows is not
// a bucket with no data, so each is given the values the entity had (see carryAcrossQuietBuckets). now is the time to stop at, and
// the zero time says not to carry.
func querySeriesCarrying(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, specs []seriesSpec,
	now time.Time) (spi.DataResponse, error) {
	if repo == nil {
		return spi.DataResponse{}, nil
	}

	series, err := rangeOf(ctx, repo, request, specs, tracking.Bucket{}, 0)

	// A raw result that fills the limit is taken as cut off, whatever the repo says: a repo that cannot tell would otherwise show the
	// first rows of a long range as if they were all of it. Rows that happen to fill the limit exactly are bucketed, which costs one
	// more query and shows the same data.
	if err == nil && (series.Truncated || len(series.Times) >= request.MaxPoints) {
		bucket := bucketFor(request)
		series, err = rangeOf(ctx, repo, request, specs, bucket, tracking.AggregateAvg)

		if err == nil && !now.IsZero() && !bucket.CalendarDay {
			err = carryAcrossQuietBuckets(ctx, repo, &series, bucket.Width, request, now)
		}
	}

	if errors.Is(err, tracking.ErrNoData) {
		return spi.DataResponse{}, nil
	}

	if errors.Is(err, tracking.ErrTooManyRows) {
		return spi.DataResponse{}, fmt.Errorf("%w: %v", spi.ErrDataBadRequest, err)
	}

	if err != nil {
		return spi.DataResponse{}, err
	}

	return seriesResponse(series, specs), nil
}

// quietCarryLimit is how far past the last bucket with a row a value is carried. An entity that reports its changes can be quiet for
// a while, but a long silence is as likely to be a connection that was lost without being noticed, such as an expired token, and is
// left as a gap.
const quietCarryLimit = 3 * time.Hour

// carryAcrossQuietBuckets fills the buckets with no row at all with the last value of each column. An entity that is tracked by its
// changes writes nothing while nothing changes, and what it last reported still holds (see 3.13 of the entity history spec). A bucket is
// left a gap when the server was not running or the entity was offline for any of it, when it ends after now, when no value
// came before it, and when the value is further back than quietCarryLimit.
func carryAcrossQuietBuckets(
	ctx context.Context, repo tracking.TrackableHistoryRepo, series *tracking.Series, width time.Duration, request spi.DataRequest,
	now time.Time) error {
	type fill struct {
		bucket int
		values []any // by column; nil where the column has nothing to carry
	}

	last := make([]any, len(series.Columns))
	lastAt := make([]time.Time, len(series.Columns))
	var fills []fill

	for i, bucketStart := range series.Times {
		quiet := true

		for c, column := range series.Columns {
			if i < len(column.Values) && column.Values[i] != nil {
				quiet = false
				last[c], lastAt[c] = column.Values[i], bucketStart
			}
		}

		if !quiet {
			continue
		}

		values := make([]any, len(series.Columns))
		carries := false

		for c, column := range series.Columns {
			if i < len(column.Values) && last[c] != nil && bucketStart.Sub(lastAt[c]) <= quietCarryLimit {
				values[c], carries = last[c], true
			}
		}

		if carries {
			fills = append(fills, fill{i, values})
		}
	}

	if len(fills) == 0 {
		return nil
	}

	observed, err := observedSpans(ctx, repo, request.From, minTime(request.To, now))

	if err != nil {
		return err
	}

	for _, f := range fills {
		if !within(observed, series.Times[f.bucket], series.Times[f.bucket].Add(width)) {
			continue
		}

		for c, value := range f.values {
			series.Columns[c].Values[f.bucket] = value
		}
	}

	return nil
}

// within says whether the stretch from start to end is inside one of the spans.
func within(spans []span, start time.Time, end time.Time) bool {
	for _, s := range spans {
		if !start.Before(s.start) && !end.After(s.end) {
			return true
		}
	}

	return false
}

func rangeOf(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, specs []seriesSpec, bucket tracking.Bucket,
	aggregate tracking.Aggregate) (tracking.Series, error) {
	fields := make([]tracking.SeriesField, len(specs))

	for i, spec := range specs {
		fields[i] = tracking.SeriesField{Field: spec.field, Aggregate: aggregate}

		if spec.last && !bucket.IsZero() {
			fields[i].Aggregate = tracking.AggregateLast
		}
	}

	query := tracking.RangeQuery{From: request.From, To: request.To, Fields: fields, Bucket: bucket}

	if bucket.IsZero() {
		query.Limit = request.MaxPoints
	}

	result := repo.Range(ctx, query)

	return result.Result, result.Error
}

// bucketFor is the bucket for a request: the smallest step that makes no more than MaxPoints of the range, by the calendar day
// when that is a day and the request has a time zone a database can use.
func bucketFor(request spi.DataRequest) tracking.Bucket {
	width := bucketSteps[len(bucketSteps)-1]
	needed := request.To.Sub(request.From) / time.Duration(request.MaxPoints)

	for _, step := range bucketSteps {
		if step >= needed {
			width = step

			break
		}
	}

	if width == 24*time.Hour && request.Location != nil && request.Location != time.Local && request.Location.String() != "Local" {
		return tracking.Bucket{CalendarDay: true, TimeZone: request.Location.String()}
	}

	return tracking.Bucket{Width: width}
}

func climateResponse(series tracking.Series) spi.DataResponse {
	return seriesResponse(series, climateSpecs)
}

func seriesResponse(series tracking.Series, specs []seriesSpec) spi.DataResponse {
	times := make([]float64, len(series.Times))

	for i, t := range series.Times {
		times[i] = float64(t.UnixNano()) / 1e9
	}

	response := spi.DataResponse{Times: times}

	for i, spec := range specs {
		if i >= len(series.Columns) {
			break
		}

		values, hasValue := numbers(series.Columns[i].Values)

		if spec.zeroIsGap {
			hasValue = false

			for j, value := range values {
				if value == 0 {
					values[j] = math.NaN()
				} else if !math.IsNaN(value) {
					hasValue = true
				}
			}
		}

		// A thermometer with no humidity sensor stores none, which would be a column of gaps.
		if !hasValue && spec.optional {
			continue
		}

		response.Columns = append(response.Columns, spi.DataColumn{Name: spec.name, Unit: spec.unit, Values: spi.Values(values)})
	}

	return response
}

// numbers converts a column of stored values to numbers, a gap being NaN, and says whether it had any value.
func numbers(values []any) (converted []float64, hasValue bool) {
	converted = make([]float64, len(values))

	for i, value := range values {
		number, ok := toFloat(value)

		if !ok {
			converted[i] = math.NaN()

			continue
		}

		converted[i] = number
		hasValue = true
	}

	return converted, hasValue
}

func toFloat(value any) (float64, bool) {
	switch v := value.(type) {
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int64:
		return float64(v), true
	case int32:
		return float64(v), true
	case int:
		return float64(v), true
	default:
		return 0, false
	}
}
