package environment

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

// What a thermostat's HVAC is doing, as a number: how the sources send it and the page reads it.
const (
	stateNoData  = -1
	stateOff     = 0
	stateHeating = 1
	stateCooling = 2
)

// stateEco is the state of the eco timeline when eco mode is on; it is off, as for the HVAC, when it is not.
const stateEco = 1

// maxObservedRows is how many rows a range may have for working out when the status was known.
const maxObservedRows = 20000

// maxStatusChanges is how many changes of the HVAC status a range may have, which a month of a thermostat that cycles every quarter
// of an hour is well under.
const maxStatusChanges = 5000

func hvacCode(status string) float64 {
	return float64(hvacState(status))
}

// modeCode is the configured mode as a number the page reads: 0 off, 1 heat, 2 cool, 3 heat and cool. A mode that is not known has
// none.
func modeCode(mode string) (float64, bool) {
	switch mode {
	case "OFF":
		return 0, true
	case "HEAT":
		return 1, true
	case "COOL":
		return 2, true
	case "HEATCOOL":
		return 3, true
	default:
		return 0, false
	}
}

// ecoCode is whether eco mode is on, 1, or off, 0: anything but OFF is a kind of eco.
func ecoCode(eco string) float64 {
	if eco == "OFF" {
		return 0
	}

	return 1
}

// hvacState is the state of a status as the thermostat reports it. A status that is not known is off, which is the one thing that
// is certain about it: nothing was heating or cooling that this knows of.
func hvacState(status string) int {
	switch status {
	case "HEATING":
		return stateHeating
	case "COOLING":
		return stateCooling
	default:
		return stateOff
	}
}

// ecoState is the state of an eco mode as the thermostat reports it: off when it is OFF, and on when it is any other mode, since that
// is a kind of eco. Not reported at all is not known.
func ecoState(eco string) int {
	switch eco {
	case "":
		return stateNoData
	case "OFF":
		return stateOff
	default:
		return stateEco
	}
}

// span is a stretch of time, from start up to end.
type span struct {
	start time.Time
	end   time.Time
}

// segment is a stretch of time in which the HVAC was in one state, or it is not known what it was (stateNoData).
type segment struct {
	start time.Time
	end   time.Time
	state int
}

func (p *plugin) runtimeDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	if p.kindOf(entityId) != kindThermostat {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryRuntime(ctx, repo, request, time.Now())
	})
}

func (p *plugin) stateDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	if p.kindOf(entityId) != kindThermostat {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryState(ctx, repo, request, time.Now())
	})
}

// queryRuntime is how long the HVAC heated, cooled and was off in the range, and how long that is out of: the time it was observed,
// which leaves out what the history cannot say (see hvacTimeline). The totals are as good as the status was recorded, which is as
// often as it changed if the thermostat pushes its updates, and no better than the poll interval if not.
func queryRuntime(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) (spi.DataResponse, error) {
	segments, err := hvacTimeline(ctx, repo, request, now)

	if err != nil || len(segments) == 0 {
		return spi.DataResponse{}, err
	}

	var heating, cooling, off time.Duration

	for _, s := range segments {
		length := s.end.Sub(s.start)

		switch s.state {
		case stateHeating:
			heating += length
		case stateCooling:
			cooling += length
		case stateOff:
			off += length
		}
	}

	observed := heating + cooling + off

	if observed == 0 {
		return spi.DataResponse{}, nil
	}

	return rowResponse(request.To, []scalar{
		{"heating_seconds", "s", heating.Seconds()}, {"cooling_seconds", "s", cooling.Seconds()},
		{"off_seconds", "s", off.Seconds()}, {"observed_seconds", "s", observed.Seconds()},
		{"range_seconds", "s", segments[len(segments)-1].end.Sub(segments[0].start).Seconds()},
	}), nil
}

func (p *plugin) ecoDataSource(entityId string, request spi.DataRequest) <-chan spi.DataResult {
	if p.kindOf(entityId) != kindThermostat {
		return failedDataResult(spi.ErrDataNotFound)
	}

	return p.startQuery(entityId, request, func(ctx context.Context, repo tracking.TrackableHistoryRepo) (spi.DataResponse, error) {
		return queryEco(ctx, repo, request, time.Now())
	})
}

// queryState is a row for each stretch of the range in which the HVAC was in one state: its start and end, and the state, which is
// empty when it is not known.
func queryState(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) (spi.DataResponse, error) {
	segments, err := hvacTimeline(ctx, repo, request, now)

	return stateResponse(segments, err)
}

// queryEco is queryState for eco mode: a row for each stretch in which it was on, off, or not known.
func queryEco(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) (spi.DataResponse, error) {
	segments, err := ecoTimeline(ctx, repo, request, now)

	return stateResponse(segments, err)
}

func stateResponse(segments []segment, err error) (spi.DataResponse, error) {
	if err != nil || len(segments) == 0 {
		return spi.DataResponse{}, err
	}

	response := spi.DataResponse{Times: make([]float64, len(segments))}
	states := make([]float64, len(segments))
	ends := make([]float64, len(segments))

	for i, s := range segments {
		response.Times[i] = epochSeconds(s.start)
		ends[i] = epochSeconds(s.end)
		states[i] = float64(s.state)

		if s.state == stateNoData {
			states[i] = math.NaN()
		}
	}

	response.Columns = []spi.DataColumn{
		{Name: "state", Values: spi.Values(states)},
		{Name: "end", Unit: "s", Values: spi.Values(ends)},
	}

	return response, nil
}

// hvacTimeline is what the HVAC was doing from the start of the range to its end, or to now if that is sooner: stretches of heating,
// cooling and off, and of no data, which is any time before the history of the status began, while nothing was heard from the
// thermostat for longer than its status is taken to hold (see observedSpans), and while it was offline (its connectivity). The
// stretches follow each other from the start to the end, and neighbors are never of the same state.
func hvacTimeline(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) ([]segment, error) {
	return fieldTimeline(ctx, repo, request, now, "HvacStatus", hvacState)
}

// ecoTimeline is hvacTimeline for eco mode: stretches of eco and not eco, and of no data.
func ecoTimeline(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) ([]segment, error) {
	return fieldTimeline(ctx, repo, request, now, "EcoMode", ecoState)
}

func fieldTimeline(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time, field string,
	stateOf func(string) int) ([]segment, error) {
	if repo == nil {
		return nil, nil
	}

	from, end := request.From, request.To

	if end.IsZero() || end.After(now) {
		end = now
	}

	if !end.After(from) {
		return nil, nil
	}

	changes := repo.Transitions(ctx, tracking.TransitionsQuery{From: from, To: end, Field: field, Limit: maxStatusChanges})

	if err := transitionsError(changes.Error); err != nil {
		return nil, err
	}

	if errors.Is(changes.Error, tracking.ErrNoData) {
		return nil, nil
	}

	if changes.Result.Truncated {
		return nil, fmt.Errorf("%w: the range has too many changes of %s", spi.ErrDataBadRequest, field)
	}

	observed, err := observedSpans(ctx, repo, from, end)

	if err != nil {
		return nil, err
	}

	return clipToObserved(statusSegments(changes.Result, from, end, stateOf), observed), nil
}

func transitionsError(err error) error {
	switch {
	case err == nil, errors.Is(err, tracking.ErrNoData):
		return nil
	case errors.Is(err, tracking.ErrTooManyRows):
		return fmt.Errorf("%w: %v", spi.ErrDataBadRequest, err)
	default:
		return err
	}
}

// statusSegments are the stretches of the range in each status, from the status at its start and the changes in it, and the state
// each status is. Before the first status that is known, it is not known.
func statusSegments(transitions tracking.Transitions, from time.Time, end time.Time, stateOf func(string) int) []segment {
	var segments []segment

	state, at := stateNoData, from

	if status, ok := transitions.Start.(string); ok {
		state = stateOf(status)
	}

	for _, item := range transitions.Items {
		status, ok := item.Value.(string)

		if !ok || item.Time.Before(from) || !item.Time.Before(end) {
			continue
		}

		segments = appendSegment(segments, segment{start: at, end: item.Time, state: state})
		state, at = stateOf(status), item.Time
	}

	return appendSegment(segments, segment{start: at, end: end, state: state})
}

// appendSegment adds a segment, joining it to the one before if they are of the same state, and leaving it out if it has no length.
func appendSegment(segments []segment, next segment) []segment {
	if !next.end.After(next.start) {
		return segments
	}

	if last := len(segments) - 1; last >= 0 && segments[last].state == next.state && segments[last].end.Equal(next.start) {
		segments[last].end = next.end

		return segments
	}

	return append(segments, next)
}

// observedSpans are the stretches of the range in which the status of the thermostat is known: from each row of its history, for as
// long as a status is taken to hold (the carry-forward limit of the history, see pushCarryForwardLimit), less the time the thermostat
// said it was offline. The thermostat writes a row only when something changes, and the Nest plugin hears from it at least once an hour,
// so a stretch with no row for longer than that is one in which nothing was heard: the server was not running, or the connection was
// lost, as when a token expired. It needs only the rows, so it is as good for the history from before the run record as for the rest.
func observedSpans(ctx context.Context, repo tracking.TrackableHistoryRepo, from time.Time, end time.Time) ([]span, error) {
	rows := repo.Range(ctx, tracking.RangeQuery{
		From: from, To: end, Fields: []tracking.SeriesField{{Field: "HvacStatus", Aggregate: tracking.AggregateLast}}, Limit: maxObservedRows})

	if err := transitionsError(rows.Error); err != nil {
		return nil, err
	}

	if rows.Result.Truncated {
		return nil, fmt.Errorf("%w: the range has too many rows", spi.ErrDataBadRequest)
	}

	times := rows.Result.Times

	// The newest row before the range still holds into it.
	if prior := repo.SampleAsOf(ctx, from); prior.Error == nil && !prior.Result.LastUpdateTime.After(from) {
		times = append([]time.Time{prior.Result.LastUpdateTime}, times...)
	}

	var observed []span

	for _, rowTime := range times {
		held := span{maxTime(rowTime, from), minTime(rowTime.Add(pushCarryForwardLimit), end)}

		if !held.end.After(held.start) {
			continue
		}

		if last := len(observed) - 1; last >= 0 && !held.start.After(observed[last].end) {
			observed[last].end = maxTime(observed[last].end, held.end)

			continue
		}

		observed = append(observed, held)
	}

	connectivity := repo.Transitions(ctx, tracking.TransitionsQuery{From: from, To: end, Field: "Connectivity", Limit: maxStatusChanges})

	if err := transitionsError(connectivity.Error); err != nil {
		return nil, err
	}

	if errors.Is(connectivity.Error, tracking.ErrNoData) {
		return observed, nil
	}

	return subtractSpans(observed, offlineSpans(connectivity.Result, from, end)), nil
}

// offlineSpans are the stretches in which the connectivity said the thermostat was offline. One that is not known is not offline.
func offlineSpans(transitions tracking.Transitions, from time.Time, end time.Time) []span {
	var offline []span

	isOffline := func(value any) bool {
		number, ok := toFloat(value)

		return ok && environment.Connectivity(number) == environment.ConnectivityOffline
	}

	since, down := from, isOffline(transitions.Start)

	for _, item := range transitions.Items {
		if item.Time.Before(from) || !item.Time.Before(end) {
			continue
		}

		if down && item.Time.After(since) {
			offline = append(offline, span{since, item.Time})
		}

		since, down = item.Time, isOffline(item.Value)
	}

	if down && end.After(since) {
		offline = append(offline, span{since, end})
	}

	return offline
}

// subtractSpans are the spans, less the time that is in any of the others. Both are in order and do not overlap.
func subtractSpans(spans []span, others []span) []span {
	var result []span

	for _, s := range spans {
		start := s.start

		for _, other := range others {
			if !other.end.After(start) || !other.start.Before(s.end) {
				continue
			}

			if other.start.After(start) {
				result = append(result, span{start, other.start})
			}

			start = maxTime(start, other.end)
		}

		if s.end.After(start) {
			result = append(result, span{start, s.end})
		}
	}

	return result
}

// clipToObserved cuts each segment to the observed spans: what is outside them is a stretch with no data. The result covers what the
// segments did, with neighbors of the same state joined.
func clipToObserved(segments []segment, observed []span) []segment {
	var result []segment

	for _, s := range segments {
		cursor := s.start

		for _, o := range observed {
			start, end := maxTime(o.start, s.start), minTime(o.end, s.end)

			if !end.After(start) {
				continue
			}

			result = appendSegment(result, segment{cursor, start, stateNoData})
			result = appendSegment(result, segment{start, end, s.state})
			cursor = end
		}

		result = appendSegment(result, segment{cursor, s.end, stateNoData})
	}

	return result
}

func maxTime(a time.Time, b time.Time) time.Time {
	if a.After(b) {
		return a
	}

	return b
}

func minTime(a time.Time, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}

	return b
}
