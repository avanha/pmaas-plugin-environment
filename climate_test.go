package environment

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-plugin-environment/internal/common"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"github.com/avanha/pmaas-spi"
	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

// rangeRepo is a history repo whose Range is a function; the rest of the repo is not used by a data source.
type rangeRepo struct {
	tracking.TrackableHistoryRepo

	queries []tracking.RangeQuery
	rangeFn func(ctx context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series]
}

func (r *rangeRepo) Range(ctx context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
	r.queries = append(r.queries, query)

	return r.rangeFn(ctx, query)
}

func seriesOf(times []time.Time, temperature []any, humidity []any, truncated bool) tracking.Series {
	return tracking.Series{
		Times:     times,
		Columns:   []tracking.SeriesColumn{{Name: "Temperature", Values: temperature}, {Name: "Humidity", Values: humidity}},
		Truncated: truncated,
	}
}

func climateRequest(from time.Time, to time.Time, maxPoints int) spi.DataRequest {
	return spi.DataRequest{Context: context.Background(), Source: ClimateSource, From: from, To: to, MaxPoints: maxPoints, Location: time.UTC}
}

var day = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)

func TestQueryClimate_ReturnsTheStoredRowsWhenThereAreNoMoreThanTheRequesterCanUse(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(
			[]time.Time{day.Add(time.Hour), day.Add(2*time.Hour + 500*time.Millisecond)},
			[]any{20.5, float64(21)}, []any{40.0, nil}, false)}
	}}

	response, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(24*time.Hour), 500))

	if err != nil {
		t.Fatal(err)
	}

	if len(repo.queries) != 1 || !repo.queries[0].Bucket.IsZero() || repo.queries[0].Limit != 500 {
		t.Fatalf("one raw query, limited to what the requester can use: %+v", repo.queries)
	}

	if len(response.Times) != 2 || response.Times[0] != float64(day.Add(time.Hour).Unix()) || response.Times[1] != float64(day.Add(2*time.Hour).Unix())+0.5 {
		t.Errorf("times are the rows' own, in epoch seconds: %v", response.Times)
	}

	if len(response.Columns) != 2 || response.Columns[0].Name != "temperature" || response.Columns[0].Unit != "C" ||
		response.Columns[1].Name != "humidity" || response.Columns[1].Unit != "%" {
		t.Fatalf("unexpected columns %+v", response.Columns)
	}

	humidity := response.Columns[1].Values

	if *humidity[0] != 40 || humidity[1] != nil {
		t.Errorf("a missing humidity is a gap, got %v", humidity)
	}
}

func TestQueryClimate_GroupsIntoBucketsWhenThereAreMoreRowsThanTheRequesterCanUse(t *testing.T) {
	repo := &rangeRepo{}
	repo.rangeFn = func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			return tracking.ResultOrError[tracking.Series]{Result: seriesOf(nil, nil, nil, true)}
		}

		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(
			[]time.Time{day, day.Add(time.Hour), day.Add(2 * time.Hour)},
			[]any{20.0, nil, 22.0}, []any{50.0, nil, 52.0}, false)}
	}

	// A week at 168 points is an hour a point.
	response, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(7*24*time.Hour), 168))

	if err != nil {
		t.Fatal(err)
	}

	if len(repo.queries) != 2 || repo.queries[1].Bucket.Width != time.Hour || repo.queries[1].Bucket.CalendarDay {
		t.Fatalf("the raw query, then an hourly one: %+v", repo.queries)
	}

	for _, field := range repo.queries[1].Fields {
		if field.Aggregate != tracking.AggregateAvg {
			t.Errorf("each bucket is the average of its rows: %+v", field)
		}
	}

	if len(response.Times) != 3 || response.Columns[0].Values[1] != nil || *response.Columns[0].Values[2] != 22 {
		t.Errorf("an empty bucket is a gap, and nothing is interpolated: %+v", response)
	}
}

func TestQueryClimate_ARawResultThatFillsTheLimitIsBucketedEvenIfTheRepoDidNotSayItWasCutOff(t *testing.T) {
	var rows []time.Time

	for i := 0; i < 4; i++ {
		rows = append(rows, day.Add(time.Duration(i)*5*time.Minute))
	}

	repo := &rangeRepo{}
	repo.rangeFn = func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			// Four rows for a limit of four, and no truncation flag: the first four rows of a month.
			return tracking.ResultOrError[tracking.Series]{Result: seriesOf(rows, []any{1.0, 2.0, 3.0, 4.0}, []any{1.0, 2.0, 3.0, 4.0}, false)}
		}

		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(
			[]time.Time{day, day.Add(6 * time.Hour)}, []any{20.0, 21.0}, []any{50.0, 51.0}, false)}
	}

	response, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(30*24*time.Hour), 4))

	if err != nil {
		t.Fatal(err)
	}

	if len(repo.queries) != 2 || repo.queries[1].Bucket.IsZero() || len(response.Times) != 2 {
		t.Errorf("a full raw result is followed by a bucketed query: %d queries, %d times", len(repo.queries), len(response.Times))
	}

	// One row fewer than the limit is the whole range.
	repo = &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(rows[:3], []any{1.0, 2.0, 3.0}, []any{1.0, 2.0, 3.0}, false)}
	}}

	if _, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 4)); err != nil || len(repo.queries) != 1 {
		t.Errorf("below the limit stays raw: %v, %d queries", err, len(repo.queries))
	}
}

func TestBucketFor_PicksTheSmallestStepThatFitsAndADayIsACalendarDayInANamedZone(t *testing.T) {
	cases := []struct {
		name     string
		rangeFor time.Duration
		points   int
		location *time.Location
		want     tracking.Bucket
	}{
		{"a day at 500", 24 * time.Hour, 500, time.UTC, tracking.Bucket{Width: 5 * time.Minute}},
		{"a day at 96", 24 * time.Hour, 96, time.UTC, tracking.Bucket{Width: 15 * time.Minute}},
		{"a week at 168", 7 * 24 * time.Hour, 168, time.UTC, tracking.Bucket{Width: time.Hour}},
		{"a month at 500 is 1.4 hours a point, so 6", 30 * 24 * time.Hour, 500, time.UTC, tracking.Bucket{Width: 6 * time.Hour}},
		{"a month at 1000 is under an hour a point", 30 * 24 * time.Hour, 1000, time.UTC, tracking.Bucket{Width: time.Hour}},
		{"a year at 100 is days, in the zone", 365 * 24 * time.Hour, 100, time.UTC, tracking.Bucket{CalendarDay: true, TimeZone: "UTC"}},
		{"days in the server's zone have no name, so they are 24 hours", 365 * 24 * time.Hour, 100, time.Local, tracking.Bucket{Width: 24 * time.Hour}},
		{"less than a minute a point is a minute", time.Hour, 2000, time.UTC, tracking.Bucket{Width: time.Minute}},
	}

	for _, c := range cases {
		request := climateRequest(day, day.Add(c.rangeFor), c.points)
		request.Location = c.location

		if got := bucketFor(request); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestQueryClimate_ALeavesOutAHumidityColumnThatHasNoValues(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(
			[]time.Time{day, day.Add(time.Minute)}, []any{1.0, 2.0}, []any{nil, nil}, false)}
	}}

	response, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100))

	if err != nil || len(response.Columns) != 1 || response.Columns[0].Name != "temperature" {
		t.Errorf("a thermometer with no humidity sensor has only a temperature: %+v %v", response, err)
	}
}

func TestQueryClimate_NoRepoOrNoHistoryIsAnEmptyResponseNotAnError(t *testing.T) {
	response, err := queryClimate(context.Background(), nil, climateRequest(day, day.Add(time.Hour), 100))

	if err != nil || len(response.Times) != 0 {
		t.Errorf("no repo: %+v %v", response, err)
	}

	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrNoData}
	}}

	response, err = queryClimate(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100))

	if err != nil || len(response.Times) != 0 {
		t.Errorf("no data: %+v %v", response, err)
	}
}

func TestQueryClimate_ErrorsKeepTheirMeaning(t *testing.T) {
	failure := errors.New("connection reset")
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: failure}
	}}

	if _, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(err, failure) {
		t.Errorf("a failure is passed on: %v", err)
	}

	repo.rangeFn = func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrTooManyRows}
	}

	if _, err := queryClimate(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(err, spi.ErrDataBadRequest) {
		t.Errorf("too many rows is a request that asks for too much: %v", err)
	}
}

func TestClimateResponse_NaNAndUnknownTypesAreGapsAndIntegersAreNumbers(t *testing.T) {
	response := climateResponse(seriesOf([]time.Time{day, day, day, day},
		[]any{int64(3), float32(1.5), math.NaN(), "oops"}, []any{nil, nil, nil, nil}, false))

	values := response.Columns[0].Values

	if *values[0] != 3 || *values[1] != 1.5 || values[3] != nil {
		t.Errorf("unexpected values %v", values)
	}
}

// --- the data source on the plugin ---

// hostedThermometer hosts a thermostat for a source and gives it the repo, and returns its PMAAS id.
func hostedThermometer(t *testing.T, p *plugin, source string, repo tracking.TrackableHistoryRepo) string {
	t.Helper()

	p.processEntity(source, IThermostatType, "Hall", nil)

	entity, ok := p.state.entities[source].(*thermometer.Thermostat)

	if !ok {
		t.Fatalf("no thermostat hosted for %s", source)
	}

	if err := entity.SetHistoryRepo(repo); err != nil {
		t.Fatal(err)
	}

	return entity.GetPmaasEntityId()
}

func TestClimateDataSource_QueriesTheRepoOfTheEntityWithThePmaasIdOffThePluginGoroutine(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	release := make(chan struct{})
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		<-release

		return tracking.ResultOrError[tracking.Series]{Result: seriesOf([]time.Time{day}, []any{19.5}, []any{nil}, false)}
	}}

	id := hostedThermometer(t, p, "nest_1", repo)

	resultCh := p.climateDataSource(id, climateRequest(day, day.Add(time.Hour), 100))

	// The source has returned while the query is still running: the plugin goroutine was not held by it.
	select {
	case <-resultCh:
		t.Fatal("the query has not finished, so there is no result yet")
	default:
	}

	close(release)

	select {
	case result := <-resultCh:
		if result.Err != nil || len(result.Response.Times) != 1 || *result.Response.Columns[0].Values[0] != 19.5 {
			t.Errorf("unexpected result %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no result")
	}
}

func TestClimateDataSource_AnUnknownEntityIsNotFoundAndAnEntityWithNoRepoHasNoData(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	id := hostedThermometer(t, p, "nest_1", nil)

	if result := <-p.climateDataSource("environment_nobody", climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(result.Err, spi.ErrDataNotFound) {
		t.Errorf("an entity this plugin does not host: %v", result.Err)
	}

	if result := <-p.climateDataSource(id, climateRequest(day, day.Add(time.Hour), 100)); result.Err != nil || len(result.Response.Times) != 0 {
		t.Errorf("no repo is no data, not a failure: %+v", result)
	}
}

func TestDataSources_AreRegisteredUnderBothTypesBecauseTheTypesCannotTellTheKindsApart(t *testing.T) {
	container := &sourceRecorder{}
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	p.state.container = container

	p.registerDataSources()

	want := []string{ClimateSource, CurrentSource, DailySource, PeriodSource, SignalSource, BatterySource, RuntimeSource, StateSource}

	for _, entityType := range []reflect.Type{entities.WirelessThermometerType, entities.ThermostatType} {
		if !reflect.DeepEqual(container.sources[entityType], want) {
			t.Errorf("%v: %v", entityType, container.sources[entityType])
		}
	}

	// Which is why the two interfaces, which have the same methods, each fit the other, and the core takes the first registration.
	if !entities.ThermostatType.AssignableTo(entities.WirelessThermometerType) || !entities.WirelessThermometerType.AssignableTo(entities.ThermostatType) {
		t.Error("if the types become distinct, the sources need not look at the kind of the entity")
	}
}

func hostedWireless(t *testing.T, p *plugin, source string, repo tracking.TrackableHistoryRepo) string {
	t.Helper()

	p.processEntity(source, reflect.TypeFor[spienvironment.IWirelessThermometer](), "Patio", nil)

	entity, ok := p.state.entities[source].(*thermometer.WirelessThermometer)

	if !ok {
		t.Fatalf("no wireless thermometer hosted for %s", source)
	}

	if err := entity.SetHistoryRepo(repo); err != nil {
		t.Fatal(err)
	}

	return entity.GetPmaasEntityId()
}

func TestDataSources_AnswerByTheKindOfTheEntityAndNotForTheKindItIsNot(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	repo := &rangeRepo{rangeFn: func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrNoData}
	}}
	wirelessId := hostedWireless(t, p, "ble_1", repo)
	thermostatId := hostedThermometer(t, p, "nest_1", repo)
	request := climateRequest(day, day.Add(time.Hour), 100)

	for name, c := range map[string]struct {
		source   func(string, spi.DataRequest) <-chan spi.DataResult
		wireless bool
		thermo   bool
	}{
		"climate": {p.climateDataSource, true, true}, "signal": {p.signalDataSource, true, false}, "battery": {p.batteryDataSource, true, false},
		"period": {p.periodDataSource, true, true}, "runtime": {p.runtimeDataSource, false, true}, "state": {p.stateDataSource, false, true},
		"current": {p.currentDataSource, true, true}, "daily": {p.dailyDataSource, true, true},
	} {
		for kind, id := range map[string]string{"wireless": wirelessId, "thermostat": thermostatId} {
			result := <-c.source(id, request)
			found := !errors.Is(result.Err, spi.ErrDataNotFound)

			if found != (kind == "wireless" && c.wireless || kind == "thermostat" && c.thermo) {
				t.Errorf("%s of a %s: found %v (%v)", name, kind, found, result.Err)
			}
		}
	}
}

func TestPeriodAndClimate_AThermostatIsNotAskedForASignalAndGetsItsSetpoints(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	repo := &rangeRepo{rangeFn: func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrNoData}
	}}
	id := hostedThermometer(t, p, "nest_1", repo)
	request := climateRequest(day, day.Add(time.Hour), 100)

	<-p.periodDataSource(id, request)
	<-p.climateDataSource(id, request)

	for _, query := range repo.queries {
		for _, field := range query.Fields {
			if field.Field == "RSSI" || field.Field == "BatteryLevel" {
				t.Errorf("a thermostat has no %s: %+v", field.Field, query)
			}
		}
	}

	last := repo.queries[len(repo.queries)-1]

	if len(last.Fields) != 4 || last.Fields[2].Field != "HeatSetpoint" || last.Fields[3].Field != "CoolSetpoint" {
		t.Errorf("the climate of a thermostat has its setpoints: %+v", last.Fields)
	}
}

func TestStop_CancelsTheQueriesThatAreRunningAndWaitsForThem(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	started := make(chan struct{})
	var finished atomic.Bool
	repo := &rangeRepo{rangeFn: func(ctx context.Context, _ tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		close(started)
		<-ctx.Done()
		time.Sleep(50 * time.Millisecond) // winding down takes a moment, which Stop must wait for
		finished.Store(true)

		return tracking.ResultOrError[tracking.Series]{Error: ctx.Err()}
	}}

	id := hostedThermometer(t, p, "nest_1", repo)

	resultCh := p.climateDataSource(id, climateRequest(day, day.Add(time.Hour), 100))
	<-started

	done := p.Stop()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not finish")
	}

	if !finished.Load() {
		t.Error("Stop finished before the query did")
	}

	if result := <-resultCh; !errors.Is(result.Err, context.Canceled) {
		t.Errorf("the query was canceled by the stop: %v", result.Err)
	}

	// Nothing new starts once it has stopped.
	if result := <-p.climateDataSource(id, climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(result.Err, spi.ErrDataNotFound) {
		t.Errorf("a stopped plugin does not start queries: %v", result.Err)
	}
}

func TestClimateDataSource_TheRequestsContextEndsTheQuery(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	started := make(chan struct{})
	repo := &rangeRepo{rangeFn: func(ctx context.Context, _ tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		close(started)
		<-ctx.Done()

		return tracking.ResultOrError[tracking.Series]{Error: ctx.Err()}
	}}

	id := hostedThermometer(t, p, "nest_1", repo)

	ctx, cancel := context.WithCancel(context.Background())
	request := climateRequest(day, day.Add(time.Hour), 100)
	request.Context = ctx

	resultCh := p.climateDataSource(id, request)
	<-started
	cancel()

	select {
	case result := <-resultCh:
		if !errors.Is(result.Err, context.Canceled) {
			t.Errorf("%v", result.Err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a canceled request must end its query")
	}
}

func TestEntityCards_LinkToTheirPageOnlyWhenTheyHaveOne(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	id := hostedThermometer(t, p, "nest_1", nil)

	local, ok := p.state.entities["nest_1"].(common.IStateTracker)

	if !ok {
		t.Fatal("no entity")
	}

	state := local.GetState().(thermometer.Thermostat)

	if state.DetailPath() != "/entity/"+id {
		t.Errorf("a local entity's card links to its page: %q", state.DetailPath())
	}

	remote := thermometer.CreateThermostat(9, "far_away", "Far Away", entities.ThermostatType, tracking.Config{})
	remote.PmaasEntityId = "environment_remote_9"

	if remote.DetailPath() != "" || strings.Contains(remote.DetailPath(), "entity") {
		t.Errorf("a mirrored copy has no page: %q", remote.DetailPath())
	}
}

func TestQuerySeries_SignalAsksForTheBatteryAndRSSIFieldsAndNamesTheColumns(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
			Times: []time.Time{day, day.Add(5 * time.Minute)},
			Columns: []tracking.SeriesColumn{
				{Name: "BatteryLevel", Values: []any{int64(87), int64(87)}},
				{Name: "RSSI", Values: []any{int64(-62), nil}},
			},
		}}
	}}

	response, err := querySeries(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100), signalSpecs)

	if err != nil {
		t.Fatal(err)
	}

	if len(repo.queries) != 1 || len(repo.queries[0].Fields) != 2 ||
		repo.queries[0].Fields[0].Field != "BatteryLevel" || repo.queries[0].Fields[1].Field != "RSSI" {
		t.Fatalf("the fields of the history: %+v", repo.queries)
	}

	if len(response.Columns) != 2 || response.Columns[0].Name != "battery" || response.Columns[0].Unit != "%" ||
		response.Columns[1].Name != "rssi" || response.Columns[1].Unit != "dBm" {
		t.Fatalf("unexpected columns %+v", response.Columns)
	}

	if *response.Columns[0].Values[1] != 87 || *response.Columns[1].Values[0] != -62 || response.Columns[1].Values[1] != nil {
		t.Errorf("values and a gap: %+v", response.Columns)
	}
}

func TestQuerySeries_AColumnThatNoRowHasAValueForIsLeftOut(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
			Times: []time.Time{day},
			Columns: []tracking.SeriesColumn{
				{Name: "BatteryLevel", Values: []any{nil}},
				{Name: "RSSI", Values: []any{int64(-70)}},
			},
		}}
	}}

	response, err := querySeries(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100), signalSpecs)

	if err != nil || len(response.Columns) != 1 || response.Columns[0].Name != "rssi" {
		t.Errorf("a sensor with no battery reading has no battery column: %v %+v", err, response.Columns)
	}
}

func TestQuerySeries_SignalFallsBackToBucketsLikeClimate(t *testing.T) {
	repo := &rangeRepo{}
	repo.rangeFn = func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{Truncated: true}}
		}

		return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
			Times:   []time.Time{day},
			Columns: []tracking.SeriesColumn{{Name: "BatteryLevel", Values: []any{86.5}}, {Name: "RSSI", Values: []any{-65.2}}},
		}}
	}

	if _, err := querySeries(context.Background(), repo, climateRequest(day, day.Add(30*24*time.Hour), 100), signalSpecs); err != nil ||
		len(repo.queries) != 2 || repo.queries[1].Fields[0].Aggregate != tracking.AggregateLast || repo.queries[1].Fields[1].Aggregate != tracking.AggregateAvg ||
		repo.queries[1].Bucket.IsZero() {
		t.Errorf("%v %+v", err, repo.queries)
	}
}

func TestSignalDataSource_QueriesTheRepoOfTheWirelessThermometer(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
			Times: []time.Time{day}, Columns: []tracking.SeriesColumn{{Name: "BatteryLevel", Values: []any{int64(90)}}, {Name: "RSSI", Values: []any{int64(-55)}}},
		}}
	}}
	id := hostedWireless(t, p, "ble_1", repo)

	select {
	case result := <-p.signalDataSource(id, climateRequest(day, day.Add(time.Hour), 100)):
		if result.Err != nil || len(result.Response.Columns) != 2 || result.Response.Columns[0].Name != "battery" {
			t.Errorf("unexpected result %+v", result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no result")
	}

	if result := <-p.signalDataSource("environment_nobody", climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(result.Err, spi.ErrDataNotFound) {
		t.Errorf("an entity this plugin does not host: %v", result.Err)
	}
}

// quietRepo is a repo with the rows of a range, and the run record and connectivity that say when the entity was observed.
type quietRepo struct {
	rangeRepo

	history historyRepo
}

func (r *quietRepo) Runs(ctx context.Context, from time.Time, to time.Time) tracking.ResultOrError[[]tracking.Run] {
	return r.history.Runs(ctx, from, to)
}

func (r *quietRepo) Transitions(ctx context.Context, query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
	return r.history.Transitions(ctx, query)
}

func (r *quietRepo) SampleAsOf(ctx context.Context, at time.Time) tracking.ResultOrError[tracking.DataSample] {
	return r.history.SampleAsOf(ctx, at)
}

// quietSeries is a bucketed result, a bucket every 15 minutes from the start of the day, with the values given for the temperature
// and humidity. A day at 100 points is 15 minutes a point.
func quietClimate(t *testing.T, temperature []any, humidity []any, history historyRepo, now time.Time) spi.DataResponse {
	t.Helper()

	times := make([]time.Time, len(temperature))

	for i := range times {
		times[i] = at(15 * i)
	}

	repo := &quietRepo{history: history}
	repo.rangeFn = func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			return tracking.ResultOrError[tracking.Series]{Result: seriesOf(nil, nil, nil, true)}
		}

		return tracking.ResultOrError[tracking.Series]{Result: seriesOf(times, temperature, humidity, false)}
	}

	response, err := querySeriesCarrying(context.Background(), repo, climateRequest(at(0), at(24*60), 100), climateSpecs, now)

	if err != nil {
		t.Fatal(err)
	}

	if len(repo.queries) != 2 || repo.queries[1].Bucket.Width != 15*time.Minute {
		t.Fatalf("the raw query, then one by 15 minutes: %+v", repo.queries)
	}

	return response
}

func valuesOf(column spi.DataColumn) []any {
	values := make([]any, len(column.Values))

	for i, v := range column.Values {
		if v != nil {
			values[i] = *v
		}
	}

	return values
}

func quietHistory() historyRepo {
	return historyRepo{connectivity: noConnectivity(), runs: noRuns()}
}

func TestQuerySeriesCarrying_ABucketWithNoRowKeepsTheValueTheEntityLastHad(t *testing.T) {
	response := quietClimate(t,
		[]any{nil, 20.0, nil, nil, 21.0, nil},
		[]any{nil, 50.0, nil, nil, nil, nil},
		quietHistory(), at(10000))

	if got, want := valuesOf(response.Columns[0]), []any{nil, 20.0, 20.0, 20.0, 21.0, 21.0}; !reflect.DeepEqual(got, want) {
		t.Errorf("temperature: nothing before the first row, then the last value: %v", got)
	}

	if got, want := valuesOf(response.Columns[1]), []any{nil, 50.0, 50.0, 50.0, nil, 50.0}; !reflect.DeepEqual(got, want) {
		t.Errorf("humidity: carried, except in the bucket that has a row with no humidity in it: %v", got)
	}
}

func TestQuerySeriesCarrying_ABucketWithARowIsLeftAsItIsEvenWhereAColumnHasNoValue(t *testing.T) {
	response := quietClimate(t,
		[]any{20.0, 21.0, nil},
		[]any{50.0, nil, nil},
		quietHistory(), at(10000))

	if got, want := valuesOf(response.Columns[1]), []any{50.0, nil, 50.0}; !reflect.DeepEqual(got, want) {
		t.Errorf("a row without humidity is a gap in humidity, and only a bucket with no row at all is carried: %v", got)
	}
}

func TestQuerySeriesCarrying_ALongSilenceIsAGapAndNotAFlatLine(t *testing.T) {
	// A row in the first bucket and then nothing for five hours, as when the token that the data comes in on has expired.
	temperature := make([]any, 20)
	temperature[0] = 20.0

	response := quietClimate(t, temperature, make([]any, 20), quietHistory(), at(10000))
	values := valuesOf(response.Columns[0])
	limit := int(quietCarryLimit / (15 * time.Minute))

	for i, value := range values {
		if (i <= limit) != (value != nil) {
			t.Fatalf("carried up to the limit and no further, bucket %d of %d: %v", i, limit, values)
		}
	}
}

func TestQuerySeriesCarrying_ABucketWhereTheServerWasNotRunningIsAGap(t *testing.T) {
	history := quietHistory()
	history.runs = tracking.ResultOrError[[]tracking.Run]{Result: []tracking.Run{
		{Start: at(0), Stop: at(30)},
		{Start: at(200), Stop: at(10000)},
	}}

	response := quietClimate(t, []any{20.0, nil, nil, nil, nil, nil}, make([]any, 6), history, at(10000))

	if got, want := valuesOf(response.Columns[0]), []any{20.0, 20.0, nil, nil, nil, nil}; !reflect.DeepEqual(got, want) {
		t.Errorf("carried while the server ran, and not after it stopped at minute 30: %v", got)
	}
}

func TestQuerySeriesCarrying_TheBucketThatIsNotOverYetIsNotCarried(t *testing.T) {
	// It is minute 40, so the bucket from 30 to 45 is not complete, and nor is the one after it.
	response := quietClimate(t, []any{20.0, nil, nil, nil}, make([]any, 4), quietHistory(), at(40))

	if got, want := valuesOf(response.Columns[0]), []any{20.0, 20.0, nil, nil}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
}

func TestQuerySeriesCarrying_WithoutANowItLeavesTheGapsAsTheyAre(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			return tracking.ResultOrError[tracking.Series]{Result: seriesOf(nil, nil, nil, true)}
		}

		return tracking.ResultOrError[tracking.Series]{Result: seriesOf([]time.Time{at(0), at(15), at(30)}, []any{20.0, nil, nil}, make([]any, 3), false)}
	}}

	response, err := querySeries(context.Background(), repo, climateRequest(at(0), at(24*60), 100), climateSpecs)

	if err != nil {
		t.Fatal(err)
	}

	if got, want := valuesOf(response.Columns[0]), []any{20.0, nil, nil}; !reflect.DeepEqual(got, want) {
		t.Errorf("an entity that is polled has a gap where nothing was recorded: %v", got)
	}
}

// pushConfigured is an entity with the tracking mode given.
type pushConfigured struct{ mode int }

func (p pushConfigured) TrackingConfig() tracking.Config {
	return tracking.Config{TrackingMode: p.mode}
}
func (p pushConfigured) GetPmaasEntityId() string { return "environment_push" }
func (p pushConfigured) GetState() any            { return nil }
func (p pushConfigured) CloseStubIfPresent()      {}

func (p pushConfigured) ProcessNewState(any, func(string, any)) error { return nil }

func (p pushConfigured) PortableState() (kind string, name string, state any) { return "", "", nil }

func TestIsPushTracked_OnlyAnEntityTrackedByItsChangesCarriesItsQuietBuckets(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	p.state.entities = map[string]common.IStateTracker{"push": pushConfigured{tracking.ModePush}}

	if !p.isPushTracked("environment_push") {
		t.Error("an entity tracked by its changes")
	}

	p.state.entities = map[string]common.IStateTracker{"poll": pushConfigured{tracking.ModePoll}}

	if p.isPushTracked("environment_push") {
		t.Error("an entity that is polled has rows at an interval, and a gap is a gap")
	}

	if p.isPushTracked("environment_nobody") {
		t.Error("an entity that is not hosted")
	}
}
