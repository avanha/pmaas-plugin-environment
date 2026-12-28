package environment

import (
	"context"
	"errors"
	"time"

	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/timeline"
	"github.com/avanha/pmaas-spi/tracking"
)

// What a thermostat's HVAC is doing, as a number: how the sources send it and the page reads it.
const (
	stateNoData  = timeline.NoData
	stateOff     = 0
	stateHeating = 1
	stateCooling = 2
)

// stateEco is the state of the eco timeline when eco mode is on; it is off, as for the HVAC, when it is not.
const stateEco = 1

// maxStatusChanges is how many changes of the HVAC status a range may have, which a month of a thermostat that cycles every quarter
// of an hour is well under.
const maxStatusChanges = 5000

// maxObservedRows is how many rows a range may have for working out when the status was known.
const maxObservedRows = 20000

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
		length := s.End.Sub(s.Start)

		switch s.State {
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
		{"range_seconds", "s", segments[len(segments)-1].End.Sub(segments[0].Start).Seconds()},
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

	return timeline.Response(segments, err)
}

// queryEco is queryState for eco mode: a row for each stretch in which it was on, off, or not known.
func queryEco(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) (spi.DataResponse, error) {
	segments, err := ecoTimeline(ctx, repo, request, now)

	return timeline.Response(segments, err)
}

// hvacTimeline is what the HVAC was doing from the start of the range to its end, or to now if that is sooner: stretches of heating,
// cooling and off, and of no data, which is any time before the history of the status began, while nothing was heard from the
// thermostat for longer than its status is taken to hold (see pushCarryForwardLimit), and while it was offline (its connectivity).
// The stretches follow each other from the start to the end, and neighbors are never of the same state.
func hvacTimeline(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) ([]timeline.Segment, error) {
	return fieldTimeline(ctx, repo, request, now, "HvacStatus", hvacState)
}

// ecoTimeline is hvacTimeline for eco mode: stretches of eco and not eco, and of no data.
func ecoTimeline(ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time) ([]timeline.Segment, error) {
	return fieldTimeline(ctx, repo, request, now, "EcoMode", ecoState)
}

// fieldTimeline is the timeline of a field of a thermostat that is a string, and the state each of its values is. The status is known
// from each row of the history for as long as the carry-forward limit (the thermostat writes a row only when something changes, and
// the Nest plugin hears from it at least once an hour, so a longer silence is one in which nothing was heard: the server was not
// running, or the connection was lost, as when a token expired), less the time the thermostat said it was offline.
func fieldTimeline(
	ctx context.Context, repo tracking.TrackableHistoryRepo, request spi.DataRequest, now time.Time, field string,
	stateOf func(string) int) ([]timeline.Segment, error) {
	return timeline.Build(ctx, repo, request.From, request.To, now, timeline.Config{
		Field: field, RowField: "HvacStatus", Hold: pushCarryForwardLimit, Exclude: offlineExclusion,
		MaxChanges: maxStatusChanges, MaxRows: maxObservedRows,
		StateOf: func(value any) (int, bool) {
			status, ok := value.(string)

			if !ok {
				return 0, false
			}

			return stateOf(status), true
		},
	})
}

// offlineExclusion is the time the thermostat said it was offline, as a timeline excludes it.
func offlineExclusion(ctx context.Context, repo tracking.TrackableHistoryRepo, from time.Time, end time.Time) ([]timeline.Span, error) {
	connectivity := repo.Transitions(ctx, tracking.TransitionsQuery{From: from, To: end, Field: "Connectivity", Limit: maxStatusChanges})

	if err := timeline.QueryError(connectivity.Error); err != nil {
		return nil, err
	}

	if errors.Is(connectivity.Error, tracking.ErrNoData) {
		return nil, nil
	}

	return offlineSpans(connectivity.Result, from, end), nil
}

// offlineSpans are the stretches in which the connectivity said the thermostat was offline. One that is not known is not offline.
func offlineSpans(transitions tracking.Transitions, from time.Time, end time.Time) []timeline.Span {
	var offline []timeline.Span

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
			offline = append(offline, timeline.Span{Start: since, End: item.Time})
		}

		since, down = item.Time, isOffline(item.Value)
	}

	if down && end.After(since) {
		offline = append(offline, timeline.Span{Start: since, End: end})
	}

	return offline
}
