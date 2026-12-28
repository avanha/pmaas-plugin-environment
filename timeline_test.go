package environment

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/timeline"
	"github.com/avanha/pmaas-spi/tracking"
)

// historyRepo is a history repo with the answers to the questions a timeline asks: the changes of the fields, and the times of the rows.
type historyRepo struct {
	tracking.TrackableHistoryRepo

	status       tracking.ResultOrError[tracking.Transitions]
	eco          tracking.ResultOrError[tracking.Transitions]
	connectivity tracking.ResultOrError[tracking.Transitions]
	// rows are the times of the rows, in order.
	rows []time.Time
	// tooManyRows says the rows are more than were asked for.
	tooManyRows bool
}

func (r *historyRepo) Transitions(_ context.Context, query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
	switch query.Field {
	case "HvacStatus":
		return r.status
	case "EcoMode":
		return r.eco
	}

	return r.connectivity
}

func (r *historyRepo) Range(_ context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
	var series tracking.Series

	for _, row := range r.rows {
		if !row.Before(query.From) && !row.After(query.To) {
			series.Times = append(series.Times, row)
		}
	}

	series.Truncated = r.tooManyRows

	return tracking.ResultOrError[tracking.Series]{Result: series}
}

func (r *historyRepo) SampleAsOf(_ context.Context, at time.Time) tracking.ResultOrError[tracking.DataSample] {
	var newest time.Time

	for _, row := range r.rows {
		if !row.After(at) && row.After(newest) {
			newest = row
		}
	}

	if newest.IsZero() {
		return tracking.ResultOrError[tracking.DataSample]{Error: tracking.ErrNoData}
	}

	return tracking.ResultOrError[tracking.DataSample]{Result: tracking.DataSample{LastUpdateTime: newest}}
}

// every is the times of rows from one time to another, a step apart, all in minutes.
func every(fromMinutes int, toMinutes int, stepMinutes int) []time.Time {
	var rows []time.Time

	for m := fromMinutes; m <= toMinutes; m += stepMinutes {
		rows = append(rows, at(m))
	}

	return rows
}

func noConnectivity() tracking.ResultOrError[tracking.Transitions] {
	return tracking.ResultOrError[tracking.Transitions]{Error: tracking.ErrNoData}
}

func status(start any, items ...tracking.Transition) tracking.ResultOrError[tracking.Transitions] {
	return tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Start: start, Items: items}}
}

func at(minutes int) time.Time { return day.Add(time.Duration(minutes) * time.Minute) }

func change(minutes int, value any) tracking.Transition {
	return tracking.Transition{Time: at(minutes), Value: value}
}

func timelineOf(t *testing.T, repo *historyRepo, fromMinutes int, toMinutes int) []timeline.Segment {
	t.Helper()

	segments, err := hvacTimeline(context.Background(), repo, climateRequest(at(fromMinutes), at(toMinutes), 100), at(10000))

	if err != nil {
		t.Fatal(err)
	}

	return segments
}

func seg(from int, to int, state int) timeline.Segment {
	return timeline.Segment{Start: at(from), End: at(to), State: state}
}

func equalSegments(a []timeline.Segment, b []timeline.Segment) bool {
	if len(a) != len(b) {
		return false
	}

	for i := range a {
		if !a[i].Start.Equal(b[i].Start) || !a[i].End.Equal(b[i].End) || a[i].State != b[i].State {
			return false
		}
	}

	return true
}

func TestHvacTimeline_FollowsTheStatusFromItsStartThroughItsChanges(t *testing.T) {
	repo := &historyRepo{
		status:       status("OFF", change(60, "HEATING"), change(90, "OFF"), change(150, "COOLING")),
		connectivity: noConnectivity(), rows: every(0, 200, 30),
	}

	got := timelineOf(t, repo, 0, 200)
	want := []timeline.Segment{seg(0, 60, stateOff), seg(60, 90, stateHeating), seg(90, 150, stateOff), seg(150, 200, stateCooling)}

	if !equalSegments(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestHvacTimeline_BeforeTheFirstKnownStatusIsNoData(t *testing.T) {
	repo := &historyRepo{status: status(nil, change(60, "HEATING")), connectivity: noConnectivity(), rows: every(0, 100, 30)}

	if got, want := timelineOf(t, repo, 0, 100), []timeline.Segment{seg(0, 60, stateNoData), seg(60, 100, stateHeating)}; !equalSegments(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestHvacTimeline_ASilenceLongerThanAStatusHoldsAndTheTimeTheThermostatWasOfflineIsNoData(t *testing.T) {
	// Rows to minute 60, and then none until minute 300: nothing was heard, whether the server was not running or the connection was
	// lost. A status holds for 75 minutes after its row, so what is known runs to minute 135, and from minute 300 on.
	rows := append(every(0, 60, 30), every(300, 360, 30)...)
	repo := &historyRepo{
		// Heating from the start to 120, off after.
		status: status("HEATING", change(120, "OFF")),
		// Offline from 100 to 110.
		connectivity: status(float64(environment.ConnectivityOnline),
			change(100, int64(environment.ConnectivityOffline)), change(110, int64(environment.ConnectivityOnline))),
		rows: rows,
	}

	got := timelineOf(t, repo, 0, 400)
	want := []timeline.Segment{
		seg(0, 100, stateHeating), seg(100, 110, stateNoData), seg(110, 120, stateHeating), seg(120, 135, stateOff),
		seg(135, 300, stateNoData), seg(300, 400, stateOff),
	}

	if !equalSegments(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestHvacTimeline_ARowBeforeTheRangeStillHoldsIntoIt(t *testing.T) {
	// The newest row is 30 minutes before the range, so its status holds for 45 minutes of it.
	repo := &historyRepo{status: status("OFF"), connectivity: noConnectivity(), rows: []time.Time{at(-30)}}

	if got, want := timelineOf(t, repo, 0, 100), []timeline.Segment{seg(0, 45, stateOff), seg(45, 100, stateNoData)}; !equalSegments(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestHvacTimeline_NoRowAtAllIsNoData(t *testing.T) {
	repo := &historyRepo{status: status("OFF"), connectivity: noConnectivity()}

	if got, want := timelineOf(t, repo, 0, 100), []timeline.Segment{seg(0, 100, stateNoData)}; !equalSegments(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestHvacTimeline_EndsAtNowForARangeThatEndsLater(t *testing.T) {
	repo := &historyRepo{status: status("COOLING"), connectivity: noConnectivity(), rows: every(0, 500, 30)}
	segments, err := hvacTimeline(context.Background(), repo, climateRequest(at(0), at(500), 100), at(200))

	if err != nil || !equalSegments(segments, []timeline.Segment{seg(0, 200, stateCooling)}) {
		t.Errorf("%v %v", err, segments)
	}
}

func TestHvacTimeline_NoHistoryIsNothingAndAFailureOrTooManyChangesOrRowsIsAnError(t *testing.T) {
	none := &historyRepo{status: tracking.ResultOrError[tracking.Transitions]{Error: tracking.ErrNoData}}

	if got, err := hvacTimeline(context.Background(), none, climateRequest(at(0), at(100), 100), at(1000)); err != nil || got != nil {
		t.Errorf("%v %v", err, got)
	}

	if got, err := hvacTimeline(context.Background(), nil, climateRequest(at(0), at(100), 100), at(1000)); err != nil || got != nil {
		t.Errorf("no repo: %v %v", err, got)
	}

	failed := &historyRepo{status: tracking.ResultOrError[tracking.Transitions]{Error: errors.New("down")}}

	if _, err := hvacTimeline(context.Background(), failed, climateRequest(at(0), at(100), 100), at(1000)); err == nil {
		t.Error("a failure is an error")
	}

	truncated := &historyRepo{status: tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Truncated: true}}}

	if _, err := hvacTimeline(context.Background(), truncated, climateRequest(at(0), at(100), 100), at(1000)); !errors.Is(err, spi.ErrDataBadRequest) {
		t.Errorf("too many changes: %v", err)
	}

	manyRows := &historyRepo{status: status("OFF"), connectivity: noConnectivity(), rows: every(0, 100, 30), tooManyRows: true}

	if _, err := hvacTimeline(context.Background(), manyRows, climateRequest(at(0), at(100), 100), at(1000)); !errors.Is(err, spi.ErrDataBadRequest) {
		t.Errorf("too many rows: %v", err)
	}
}

func TestQueryRuntime_IsTheTimeInEachStateAndTheTimeObserved(t *testing.T) {
	repo := &historyRepo{
		status:       status("OFF", change(60, "HEATING"), change(90, "OFF"), change(120, "COOLING"), change(130, "OFF")),
		connectivity: status(float64(environment.ConnectivityOnline), change(150, int64(environment.ConnectivityOffline))),
		rows:         every(0, 200, 30),
	}

	response, err := queryRuntime(context.Background(), repo, climateRequest(at(0), at(200), 100), at(1000))

	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]float64{
		"heating_seconds": 30 * 60, "cooling_seconds": 10 * 60, "off_seconds": (60 + 30 + 20 + 0) * 60 * 1.0,
		"observed_seconds": 150 * 60, "range_seconds": 200 * 60,
	} {
		if got := column(response, name); !near(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
}

func TestQueryRuntime_NothingObservedIsNoDataAndAMissingRepoIsToo(t *testing.T) {
	repo := &historyRepo{status: status(nil), connectivity: noConnectivity(), rows: every(0, 200, 30)}

	if response, err := queryRuntime(context.Background(), repo, climateRequest(at(0), at(200), 100), at(1000)); err != nil || len(response.Times) != 0 {
		t.Errorf("a status that was never known: %v %+v", err, response)
	}

	if response, err := queryRuntime(context.Background(), nil, climateRequest(at(0), at(200), 100), at(1000)); err != nil || len(response.Times) != 0 {
		t.Errorf("no repo: %v %+v", err, response)
	}
}

func TestQueryState_IsARowForEachStretchWithItsEndAndAGapForNoData(t *testing.T) {
	repo := &historyRepo{status: status(nil, change(60, "HEATING"), change(90, "COOLING")), connectivity: noConnectivity(), rows: every(0, 100, 30)}

	response, err := queryState(context.Background(), repo, climateRequest(at(0), at(100), 100), at(1000))

	if err != nil || len(response.Times) != 3 || len(response.Columns) != 2 || response.Columns[0].Name != "state" || response.Columns[1].Name != "end" {
		t.Fatalf("%v %+v", err, response)
	}

	states, ends := response.Columns[0].Values, response.Columns[1].Values

	if response.Times[1] != epochSeconds(at(60)) || *ends[1] != epochSeconds(at(90)) || states[0] != nil || states[1] == nil ||
		*states[1] != stateHeating || *states[2] != stateCooling || *ends[2] != epochSeconds(at(100)) {
		t.Errorf("times %v, states %v, ends %v", response.Times, states, ends)
	}

	if math.IsNaN(response.Times[0]) {
		t.Error("a time")
	}
}

func TestEcoTimeline_IsWhenEcoModeWasOnAndOffAndNotKnown(t *testing.T) {
	repo := &historyRepo{
		// Not reported at the start, then off, eco from 60 to 90, and off after.
		eco:          status(nil, change(20, "OFF"), change(60, "MANUAL_ECO"), change(90, "OFF")),
		connectivity: noConnectivity(), rows: every(0, 200, 30),
	}

	got, err := ecoTimeline(context.Background(), repo, climateRequest(at(0), at(200), 100), at(1000))
	want := []timeline.Segment{seg(0, 20, stateNoData), seg(20, 60, stateOff), seg(60, 90, stateEco), seg(90, 200, stateOff)}

	if err != nil || !equalSegments(got, want) {
		t.Errorf("%v got %v, want %v", err, got, want)
	}

	// The answer is a row for each stretch, as the HVAC state's is.
	response, err := queryEco(context.Background(), repo, climateRequest(at(0), at(200), 100), at(1000))

	if err != nil || len(response.Times) != 4 || response.Columns[0].Name != "state" || *response.Columns[0].Values[2] != stateEco ||
		response.Columns[0].Values[0] != nil || *response.Columns[1].Values[2] != epochSeconds(at(90)) {
		t.Errorf("%v %+v", err, response)
	}
}

func TestEcoState_AnythingButOffIsEcoAndNothingReportedIsNotKnown(t *testing.T) {
	if ecoState("OFF") != stateOff || ecoState("MANUAL_ECO") != stateEco || ecoState("PEAK_SHAVING") != stateEco || ecoState("") != stateNoData {
		t.Error("states")
	}
}

func TestOfflineSpans_AnUnknownConnectivityIsNotOffline(t *testing.T) {
	if got := offlineSpans(tracking.Transitions{}, at(0), at(100)); len(got) != 0 {
		t.Errorf("unknown is not offline: %v", got)
	}

	offline := offlineSpans(status(int64(environment.ConnectivityOffline), change(30, int64(environment.ConnectivityOnline)), change(80, int64(environment.ConnectivityOffline))).Result, at(0), at(100))

	if len(offline) != 2 || offline[0] != (timeline.Span{Start: at(0), End: at(30)}) || offline[1] != (timeline.Span{Start: at(80), End: at(100)}) {
		t.Errorf("offline: %v", offline)
	}
}

func TestHvacCode_OfflineOrUnknownStatusIsOff(t *testing.T) {
	if hvacCode("HEATING") != 1 || hvacCode("COOLING") != 2 || hvacCode("OFF") != 0 || hvacCode("") != 0 {
		t.Error("codes")
	}
}

func TestAddHvacDays_IsTheTimeHeatingAndCoolingOfEachDayAndItsShareOfTheWholeDay(t *testing.T) {
	response := spi.DataResponse{Times: []float64{float64(day.Unix()), float64(day.Add(24 * time.Hour).Unix()), float64(day.Add(48 * time.Hour).Unix())}}
	segments := []timeline.Segment{
		seg(0, 6*60, stateOff), seg(6*60, 12*60, stateHeating), seg(12*60, 24*60+60, stateOff), seg(24*60+60, 24*60+120, stateCooling),
		seg(24*60+120, 24*60+180, stateNoData), seg(24*60+180, 24*60+240, stateCooling),
	}
	bucket := tracking.Bucket{Width: 24 * time.Hour, CalendarDay: true, TimeZone: "UTC"}

	got := addHvacDays(response, segments, bucket)
	values := func(name string) []*float64 {
		for _, c := range got.Columns {
			if c.Name == name {
				return c.Values
			}
		}
		t.Fatalf("no column %s", name)
		return nil
	}

	want := map[string][]float64{"heating_seconds": {6 * 3600, 0}, "cooling_seconds": {0, 2 * 3600}, "heating_pct": {25, 0}, "cooling_pct": {0, 2.0 / 24 * 100}}

	for name, expected := range want {
		v := values(name)

		for i, e := range expected {
			if v[i] == nil || math.Abs(*v[i]-e) > 1e-9 {
				t.Errorf("%s[%d]: got %v, want %v", name, i, v[i], e)
			}
		}

		if v[2] != nil {
			t.Errorf("%s: a day with nothing observed has no value", name)
		}
	}
}

func TestAddHvacDays_ADayWithAClockChangeIsAsLongAsItWas(t *testing.T) {
	zone, err := time.LoadLocation("America/Denver")

	if err != nil {
		t.Skip("no zone data")
	}

	start := time.Date(2026, 3, 8, 0, 0, 0, 0, zone)
	response := spi.DataResponse{Times: []float64{float64(start.Unix())}}
	segments := []timeline.Segment{{Start: start, End: start.Add(23 * time.Hour), State: stateHeating}}
	got := addHvacDays(response, segments, tracking.Bucket{Width: 24 * time.Hour, CalendarDay: true, TimeZone: "America/Denver"})

	if pct := *got.Columns[0].Values[0]; math.Abs(pct-100) > 1e-9 {
		t.Errorf("heating all of a 23 hour day is all of it: %v", pct)
	}
}

func TestQueryDaily_AThermostatHasHeatingAndCoolingAndTooManyChangesLeaveThemOut(t *testing.T) {
	series := tracking.ResultOrError[tracking.Series]{Result: tracking.Series{
		Times:   []time.Time{day},
		Columns: []tracking.SeriesColumn{{Values: []any{18.0}}, {Values: []any{20.0}}, {Values: []any{23.0}}, {Values: []any{nil}}, {Values: []any{nil}}, {Values: []any{nil}}},
	}}
	repo := &dailyRepo{historyRepo: historyRepo{
		status: status("OFF", change(60, "HEATING"), change(120, "OFF")), connectivity: noConnectivity(), rows: every(0, 24*60, 30),
	}, series: series}

	response, err := queryDaily(context.Background(), repo, climateRequest(day, day.Add(24*time.Hour), 100), true, day.Add(30*time.Hour))

	if err != nil || len(response.Columns) != 3+4 {
		t.Fatalf("%v %d columns", err, len(response.Columns))
	}

	if plain, _ := queryDaily(context.Background(), repo, climateRequest(day, day.Add(24*time.Hour), 100), false, day.Add(30*time.Hour)); len(plain.Columns) != 3 {
		t.Errorf("a thermometer has no HVAC: %d columns", len(plain.Columns))
	}

	repo.status = tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Truncated: true}}
	response, err = queryDaily(context.Background(), repo, climateRequest(day, day.Add(24*time.Hour), 100), true, day.Add(30*time.Hour))

	if err != nil || len(response.Columns) != 3 {
		t.Errorf("too many changes leave the times out, not fail the days: %v, %d columns", err, len(response.Columns))
	}
}

// dailyRepo is a history repo that also has the rows of a range grouped by day.
type dailyRepo struct {
	historyRepo
	series tracking.ResultOrError[tracking.Series]
}

func (r *dailyRepo) Range(ctx context.Context, query tracking.RangeQuery) tracking.ResultOrError[tracking.Series] {
	if query.Bucket.Width > 0 || query.Bucket.CalendarDay {
		return r.series
	}

	return r.historyRepo.Range(ctx, query)
}
