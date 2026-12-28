package environment

import (
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/tracking"
)

func column(response spi.DataResponse, name string) *float64 {
	for _, c := range response.Columns {
		if c.Name == name {
			return c.Values[0]
		}
	}

	return nil
}

func near(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-6
}

func TestCurrentResponse_HasTheReadingTheDewPointTheExtremesTheBatteryAndTheSignal(t *testing.T) {
	at := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	live := thermometer.Live{
		HasReading: true, ReadingTime: at, Temperature: 20, HasHumidity: true, Humidity: 50,
		HasTemperatureExtremes: true, TemperatureHigh: 22, TemperatureHighTime: at.Add(time.Hour), TemperatureLow: 18, TemperatureLowTime: at.Add(-time.Hour),
		HasHumidityExtremes: true, HumidityHigh: 60, HumidityHighTime: at.Add(2 * time.Hour), HumidityLow: 40, HumidityLowTime: at.Add(-2 * time.Hour),
		HasBattery: true, Battery: 87, BatteryTime: at, HasRSSI: true, RSSI: -62, RSSITime: at,
	}

	response := currentResponse(live, at)

	for name, want := range map[string]float64{
		"temperature": 20, "humidity": 50, "dew_point": 9.26, "reading_time": float64(at.Unix()),
		"today_temperature_max": 22, "today_temperature_min": 18, "today_humidity_max": 60, "today_humidity_min": 40,
		"today_temperature_max_time": float64(at.Add(time.Hour).Unix()), "today_humidity_min_time": float64(at.Add(-2 * time.Hour).Unix()),
		"battery": 87, "rssi": -62,
	} {
		got := column(response, name)

		if got == nil || math.Abs(*got-want) > 0.01 {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}

func TestCurrentResponse_LeavesOutWhatTheEntityDoesNotHave(t *testing.T) {
	if len(currentResponse(thermometer.Live{}, day).Times) != 0 {
		t.Error("no reading is an empty response")
	}

	response := currentResponse(thermometer.Live{HasReading: true, ReadingTime: day, Temperature: 20}, day)

	for _, name := range []string{"humidity", "dew_point", "today_temperature_max", "today_humidity_max", "battery", "rssi"} {
		if column(response, name) != nil {
			t.Errorf("%s should be left out", name)
		}
	}

	if !near(column(response, "temperature"), 20) {
		t.Errorf("temperature: %+v", response.Columns)
	}
}

func TestCurrentDataSource_ReadsTheLiveEntityAndNeedsNoRepo(t *testing.T) {
	p := newPluginWithContainer(&viewContainer{views: map[string]spi.EntityViewFunc{}})
	id := hostedThermometer(t, p, "nest_1", nil)

	// No reading yet: an empty response, not an error.
	if result := <-p.currentDataSource(id, climateRequest(day, day.Add(time.Hour), 100)); result.Err != nil || len(result.Response.Times) != 0 {
		t.Errorf("before a reading: %+v", result)
	}

	if result := <-p.currentDataSource("environment_nobody", climateRequest(day, day.Add(time.Hour), 100)); !errors.Is(result.Err, spi.ErrDataNotFound) {
		t.Errorf("an entity this plugin does not host: %v", result.Err)
	}
}

// bucketSeries is the answer to the period query: four columns, for the lowest, highest, average and count, of each of three
// metrics (temperature, humidity and RSSI), for each of the buckets.
func bucketSeries(starts []time.Time, rows [][12]any) tracking.Series {
	series := tracking.Series{Times: starts}

	for column := 0; column < 12; column++ {
		var values []any

		for _, row := range rows {
			values = append(values, row[column])
		}

		series.Columns = append(series.Columns, tracking.SeriesColumn{Values: values})
	}

	return series
}

func TestQueryPeriod_TheExtremesAreThoseOfTheBucketsTheAverageIsWeightedAndTheTimesAreLookedUpInTheirBucket(t *testing.T) {
	h0, h1, h2 := day, day.Add(time.Hour), day.Add(2*time.Hour)
	repo := &rangeRepo{}
	repo.rangeFn = func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			// The rows of one bucket, to find when a value was. The lowest temperature, 18, is in the first hour at 18 minutes.
			switch query.Fields[0].Field {
			case "Temperature":
				return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
					Times:   []time.Time{query.From.Add(5 * time.Minute), query.From.Add(18 * time.Minute), query.From.Add(40 * time.Minute)},
					Columns: []tracking.SeriesColumn{{Values: []any{19.0, 18.0, 25.0}}},
				}}
			default:
				return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
					Times:   []time.Time{query.From.Add(10 * time.Minute), query.From.Add(50 * time.Minute)},
					Columns: []tracking.SeriesColumn{{Values: []any{40.0, 62.0}}},
				}}
			}
		}

		// Three hours: temperature, humidity, signal. The first hour has 10 readings, the second 30 and the third none.
		return tracking.ResultOrError[tracking.Series]{Result: bucketSeries([]time.Time{h0, h1, h2}, [][12]any{
			{18.0, 25.0, 20.0, int64(10), 40.0, 55.0, 50.0, int64(10), -70.0, -60.0, -65.0, int64(10)},
			{19.0, 24.0, 22.0, int64(30), 45.0, 62.0, 55.0, int64(30), -80.0, -55.0, -62.0, int64(30)},
			{nil, nil, nil, int64(0), nil, nil, nil, int64(0), nil, nil, nil, int64(0)},
		})}
	}

	response, err := queryPeriod(context.Background(), repo, climateRequest(day, day.Add(3*time.Hour), 100), true)

	if err != nil {
		t.Fatal(err)
	}

	if q := repo.queries[0]; q.Bucket.Width != time.Hour || len(q.Fields) != 12 || q.Fields[0].Aggregate != tracking.AggregateMin ||
		q.Fields[1].Aggregate != tracking.AggregateMax || q.Fields[2].Aggregate != tracking.AggregateAvg || q.Fields[3].Aggregate != tracking.AggregateCount {
		t.Fatalf("one grouped query for the three metrics: %+v", q)
	}

	wants := map[string]float64{
		"temperature_min": 18, "temperature_max": 25, "temperature_avg": (20*10 + 22*30) / 40.0, "readings": 40,
		"humidity_min": 40, "humidity_max": 62, "humidity_avg": (50*10 + 55*30) / 40.0,
		"rssi_min": -80, "rssi_max": -55, "rssi_avg": (-65*10 + -62*30) / 40.0,
		// The lowest temperature was in the first hour, at 18 minutes, and the highest in it too, at 40.
		"temperature_min_time": float64(h0.Add(18 * time.Minute).Unix()), "temperature_max_time": float64(h0.Add(40 * time.Minute).Unix()),
	}

	for name, want := range wants {
		if got := column(response, name); !near(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}

	if column(response, "rssi_min_time") != nil {
		t.Error("the signal has no times for its extremes")
	}

	if response.Times[0] != float64(day.Add(3*time.Hour).Unix()) {
		t.Errorf("the row is for the end of the range: %v", response.Times)
	}
}

func TestQueryPeriod_AMetricWithNoReadingsHasNoColumnsAndNoDataIsEmpty(t *testing.T) {
	h0 := day
	repo := &rangeRepo{rangeFn: func(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		if query.Bucket.IsZero() {
			return tracking.ResultOrError[tracking.Series]{Error: errors.New("the lookup failed")}
		}

		// Temperature only: no humidity readings.
		return tracking.ResultOrError[tracking.Series]{Result: bucketSeries([]time.Time{h0}, [][12]any{
			{18.0, 25.0, 20.0, int64(5), nil, nil, nil, int64(0), nil, nil, nil, int64(0)},
		})}
	}}

	response, err := queryPeriod(context.Background(), repo, climateRequest(day, day.Add(time.Hour), 100), false)

	if err != nil || column(response, "humidity_min") != nil || column(response, "rssi_min") != nil {
		t.Fatalf("%v %+v", err, response.Columns)
	}

	// A lookup that fails costs the exact time, which is the start of the bucket, and not the numbers.
	if !near(column(response, "temperature_min"), 18) || !near(column(response, "temperature_min_time"), float64(h0.Unix())) {
		t.Errorf("%+v", response.Columns)
	}

	empty := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrNoData}
	}}

	if response, err := queryPeriod(context.Background(), empty, climateRequest(day, day.Add(time.Hour), 100), true); err != nil || len(response.Times) != 0 {
		t.Errorf("no history is no data: %v %+v", err, response)
	}

	if response, err := queryPeriod(context.Background(), nil, climateRequest(day, day.Add(time.Hour), 100), true); err != nil || len(response.Times) != 0 {
		t.Errorf("no repo is no data: %v %+v", err, response)
	}

	tooMany := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrTooManyRows}
	}}

	if _, err := queryPeriod(context.Background(), tooMany, climateRequest(day, day.Add(time.Hour), 100), true); !errors.Is(err, spi.ErrDataBadRequest) {
		t.Errorf("too many rows is a bad request: %v", err)
	}
}

func TestQueryPeriod_ALongRangeIsGroupedByTheDay(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Error: tracking.ErrNoData}
	}}

	if _, err := queryPeriod(context.Background(), repo, climateRequest(day, day.Add(60*24*time.Hour), 100), false); err != nil || repo.queries[0].Bucket.Width != 24*time.Hour {
		t.Errorf("%v %+v", err, repo.queries)
	}
}

func TestQueryDaily_IsARowForEachDayInTheZoneOfTheRequestAndLeavesOutHumidityThatIsNotThere(t *testing.T) {
	repo := &rangeRepo{rangeFn: func(context.Context, tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
		return tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
			Times: []time.Time{day, day.Add(24 * time.Hour)},
			Columns: []tracking.SeriesColumn{
				{Values: []any{18.0, 17.0}}, {Values: []any{20.0, 21.0}}, {Values: []any{23.0, 24.0}},
				{Values: []any{nil, nil}}, {Values: []any{nil, nil}}, {Values: []any{nil, nil}},
			},
		}}
	}}

	request := climateRequest(day, day.Add(48*time.Hour), 100)
	request.Location = time.FixedZone("Denver", -7*3600)
	response, err := queryDaily(context.Background(), repo, request)

	if err != nil {
		t.Fatal(err)
	}

	if q := repo.queries[0]; !q.Bucket.CalendarDay || q.Bucket.TimeZone != "Denver" || len(q.Fields) != 6 {
		t.Errorf("a calendar day in the zone: %+v", q)
	}

	var names []string

	for _, c := range response.Columns {
		names = append(names, c.Name)
	}

	if !reflect.DeepEqual(names, []string{"temperature_min", "temperature_avg", "temperature_max"}) || len(response.Times) != 2 {
		t.Errorf("columns %v, times %v", names, response.Times)
	}

	// With no zone a database can use, a day is 24 hours.
	repo.queries = nil
	request.Location = time.Local

	if _, err := queryDaily(context.Background(), repo, request); err != nil || repo.queries[0].Bucket.CalendarDay || repo.queries[0].Bucket.Width != 24*time.Hour {
		t.Errorf("%v %+v", err, repo.queries)
	}
}

// transitionRepo is a history repo whose Transitions is a function.
type transitionRepo struct {
	tracking.TrackableHistoryRepo

	// sample is the newest sample, and none if it is nil.
	sample *data.WirelessThermometerData

	transitions func(query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions]
}

func (r *transitionRepo) Transitions(_ context.Context, query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
	return r.transitions(query)
}

func (r *transitionRepo) SampleAsOf(context.Context, time.Time) tracking.ResultOrError[tracking.DataSample] {
	if r.sample == nil {
		return tracking.ResultOrError[tracking.DataSample]{Error: tracking.ErrNoData}
	}

	return tracking.ResultOrError[tracking.DataSample]{Result: tracking.DataSample{Data: *r.sample}}
}

func levels(start time.Time, step time.Duration, values ...any) tracking.Transitions {
	result := tracking.Transitions{}

	for i, value := range values {
		if i == 0 {
			result.Start = value

			continue
		}

		result.Items = append(result.Items, tracking.Transition{Time: start.Add(time.Duration(i) * step), Value: value})
	}

	return result
}

func TestQueryBattery_ADrainingBatteryHasADrainAndADaysLeftEstimate(t *testing.T) {
	now := day.Add(100 * 24 * time.Hour)
	// One percent every ten days, from 90 down to 80, over the 100 days to now (the start is 120 days back, and is the first level).
	repo := &transitionRepo{transitions: func(query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
		if query.Field != "BatteryLevel" || !query.From.Equal(now.Add(-batteryLookback)) {
			t.Errorf("unexpected query %+v", query)
		}

		result := tracking.Transitions{Start: int64(90)}

		for i := 1; i <= 10; i++ {
			result.Items = append(result.Items, tracking.Transition{Time: query.From.Add(time.Duration(i*10) * 24 * time.Hour), Value: int64(90 - i)})
		}

		return tracking.ResultOrError[tracking.Transitions]{Result: result}
	}}

	request := climateRequest(day, now, 100)
	response, err := queryBattery(context.Background(), repo, request)

	if err != nil {
		t.Fatal(err)
	}

	if !near(column(response, "battery_level"), 80) || column(response, "battery_renewed_time") != nil {
		t.Errorf("level, and it was not renewed: %+v", response.Columns)
	}

	drain := column(response, "battery_drain_per_day")

	if drain == nil || math.Abs(*drain-0.1) > 0.005 {
		t.Fatalf("about a tenth of a percent a day: %v", drain)
	}

	if left := column(response, "battery_days_left"); left == nil || math.Abs(*left-800) > 40 {
		t.Errorf("80 percent at a tenth a day is about 800 days: %v", left)
	}

	if !near(column(response, "battery_changes"), 10) {
		t.Errorf("changes: %+v", response.Columns)
	}
}

func TestQueryBattery_OnlyWhatCameAfterTheLastRenewalCountsAndSaysWhenItWas(t *testing.T) {
	now := day.Add(100 * 24 * time.Hour)
	from := now.Add(-batteryLookback)
	repo := &transitionRepo{transitions: func(tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
		// A battery that was nearly flat, replaced 40 days ago by one that has since lost three percent.
		return tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Start: int64(40), Items: []tracking.Transition{
			{Time: from.Add(30 * 24 * time.Hour), Value: int64(20)}, {Time: from.Add(60 * 24 * time.Hour), Value: int64(5)},
			{Time: now.Add(-40 * 24 * time.Hour), Value: int64(100)},
			{Time: now.Add(-30 * 24 * time.Hour), Value: int64(99)}, {Time: now.Add(-20 * 24 * time.Hour), Value: int64(98)},
			{Time: now.Add(-10 * 24 * time.Hour), Value: int64(97)},
		}}}
	}}

	response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100))

	if err != nil {
		t.Fatal(err)
	}

	if !near(column(response, "battery_level"), 97) || !near(column(response, "battery_renewed_time"), float64(now.Add(-40*24*time.Hour).Unix())) {
		t.Errorf("%+v", response.Columns)
	}

	if drain := column(response, "battery_drain_per_day"); drain == nil || math.Abs(*drain-0.1) > 0.005 {
		t.Errorf("a tenth a day since the new battery, not the fall before it: %v", drain)
	}
}

func TestQueryBattery_NoEstimateWithoutEnoughHistoryOrWithoutADrain(t *testing.T) {
	now := day.Add(100 * 24 * time.Hour)
	days := func(n int) time.Time { return now.Add(-time.Duration(n) * 24 * time.Hour) }

	// A level that is known from the start of the lookback counts as a point, as old as that.
	for name, c := range map[string]struct {
		transitions tracking.Transitions
		level       float64
	}{
		"too few changes": {tracking.Transitions{Start: int64(90), Items: []tracking.Transition{{Time: days(20), Value: int64(89)}}}, 89},
		"too short a span": {tracking.Transitions{Items: []tracking.Transition{
			{Time: days(3), Value: int64(89)}, {Time: days(2), Value: int64(88)}, {Time: days(1), Value: int64(87)}, {Time: days(0), Value: int64(86)}}}, 86},
		"a level that holds": {tracking.Transitions{Start: int64(90)}, 90},
	} {
		c := c
		repo := &transitionRepo{transitions: func(tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
			return tracking.ResultOrError[tracking.Transitions]{Result: c.transitions}
		}}

		response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100))

		if err != nil || !near(column(response, "battery_level"), c.level) {
			t.Errorf("%s: %v %+v", name, err, response.Columns)
		}

		if column(response, "battery_drain_per_day") != nil || column(response, "battery_days_left") != nil {
			t.Errorf("%s: no estimate: %+v", name, response.Columns)
		}
	}
}

func TestBatteryResponse_ALevelThatIsNotFallingAndAnEstimateBeyondTenYearsHaveNoDaysLeft(t *testing.T) {
	start := day

	// Up and down evenly: no slope.
	flat := []batteryPoint{{start, 90}, {start.Add(5 * 24 * time.Hour), 89}, {start.Add(10 * 24 * time.Hour), 91}, {start.Add(15 * 24 * time.Hour), 90}}

	if response := batteryResponse(flat, start.Add(20*24*time.Hour)); column(response, "battery_days_left") != nil {
		t.Errorf("%+v", response.Columns)
	}

	// A hundredth of a percent a day is a thousand years.
	slow := []batteryPoint{{start, 100}, {start.Add(30 * 24 * time.Hour), 99.7}, {start.Add(60 * 24 * time.Hour), 99.4}, {start.Add(90 * 24 * time.Hour), 99.1}}

	if response := batteryResponse(slow, start.Add(100*24*time.Hour)); column(response, "battery_days_left") != nil || column(response, "battery_drain_per_day") == nil {
		t.Errorf("%+v", response.Columns)
	}

	if len(batteryResponse(nil, start).Times) != 0 {
		t.Error("no levels is an empty response")
	}
}

func TestCurrentResponse_AThermostatHasWhatItIsDoingItsSetpointsAndItsConnection(t *testing.T) {
	since := day.Add(-time.Hour)
	live := thermometer.Live{
		HasReading: true, ReadingTime: day, Temperature: 20, HasHvac: true, HvacStatus: "HEATING", HvacStatusSince: since,
		HasHeatSetpoint: true, HeatSetpoint: 21, Connectivity: 1, ConnectivitySince: since.Add(-time.Hour),
	}

	response := currentResponse(live, day)

	for name, want := range map[string]float64{
		"hvac_status": 1, "hvac_since": float64(since.Unix()), "heat_setpoint": 21, "connectivity": 1, "connectivity_since": float64(since.Add(-time.Hour).Unix()),
	} {
		if got := column(response, name); !near(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}

	if column(response, "cool_setpoint") != nil {
		t.Error("a setpoint the mode does not use has no column")
	}

	// A thermometer is not a thermostat.
	if column(currentResponse(thermometer.Live{HasReading: true, Temperature: 20}, day), "hvac_status") != nil {
		t.Error("no HVAC")
	}
}

func TestSeriesResponse_ASetpointOfZeroIsAGapAndASetpointNeverKnownHasNoColumn(t *testing.T) {
	series := tracking.Series{Times: []time.Time{day, day.Add(time.Minute)}, Columns: []tracking.SeriesColumn{
		{Values: []any{20.0, 21.0}}, {Values: []any{nil, nil}}, {Values: []any{0.0, 22.0}}, {Values: []any{0.0, 0.0}}}}

	response := seriesResponse(series, thermostatSpecs)

	var names []string

	for _, c := range response.Columns {
		names = append(names, c.Name)
	}

	if !reflect.DeepEqual(names, []string{"temperature", "heat_setpoint"}) {
		t.Fatalf("columns %v", names)
	}

	heat := response.Columns[1].Values

	if heat[0] != nil || heat[1] == nil || *heat[1] != 22 {
		t.Errorf("the heat setpoint: %v", heat)
	}
}

func TestQueryBattery_TheLevelIsThatOfTheNewestSampleAndATruncatedListGivesNoEstimate(t *testing.T) {
	now := day.Add(100 * 24 * time.Hour)
	sample := &data.WirelessThermometerData{BatteryLevel: 96}

	// What came back is the oldest of the changes: a dying battery, which was replaced after them.
	repo := &transitionRepo{sample: sample, transitions: func(query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
		if query.Limit != batteryMaxChanges {
			t.Errorf("limit %d", query.Limit)
		}

		return tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{
			Start: int64(30), Truncated: true, Items: []tracking.Transition{{Time: query.From.Add(24 * time.Hour), Value: int64(15)},
				{Time: query.From.Add(48 * time.Hour), Value: int64(14)}, {Time: query.From.Add(72 * time.Hour), Value: int64(13)}}}}
	}}

	response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100))

	if err != nil || !near(column(response, "battery_level"), 96) || len(response.Columns) != 1 {
		t.Errorf("the level and nothing else: %v %+v", err, response.Columns)
	}

	// With no sample there is nothing to say.
	repo.sample = nil

	if response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100)); err != nil || len(response.Times) != 0 {
		t.Errorf("%v %+v", err, response)
	}
}

func TestQueryBattery_AWholeListUsesTheNewestSamplesLevelForTheLastPoint(t *testing.T) {
	now := day.Add(100 * 24 * time.Hour)
	repo := &transitionRepo{sample: &data.WirelessThermometerData{BatteryLevel: 71}, transitions: func(query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
		return tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Start: int64(80), Items: []tracking.Transition{{Time: query.From.Add(60 * 24 * time.Hour), Value: int64(70)}}}}
	}}

	response, err := queryBattery(context.Background(), repo, climateRequest(day, now, 100))

	if err != nil || !near(column(response, "battery_level"), 71) {
		t.Errorf("%v %+v", err, response.Columns)
	}
}

func TestCurrentResponse_ThermostatModeAndEcoAreCodesAndAnUnknownModeHasNone(t *testing.T) {
	for mode, want := range map[string]float64{"OFF": 0, "HEAT": 1, "COOL": 2, "HEATCOOL": 3} {
		response := currentResponse(thermometer.Live{HasReading: true, HasHvac: true, Mode: mode, EcoMode: "MANUAL_ECO"}, day)

		if !near(column(response, "mode"), want) || !near(column(response, "eco"), 1) {
			t.Errorf("%s: %+v", mode, response.Columns)
		}
	}

	response := currentResponse(thermometer.Live{HasReading: true, HasHvac: true, Mode: "", EcoMode: "OFF"}, day)

	if column(response, "mode") != nil || !near(column(response, "eco"), 0) {
		t.Errorf("no mode, and eco off: %+v", response.Columns)
	}

	if column(currentResponse(thermometer.Live{HasReading: true, HasHvac: true}, day), "eco") != nil {
		t.Error("no eco mode reported is no column")
	}
}
