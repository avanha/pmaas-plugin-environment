package environment

import (
	"context"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"reflect"

	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-spi"
	"github.com/avanha/pmaas-spi/datasource"
	"github.com/avanha/pmaas-spi/tracking"
)

// ClimateSource is the name of the data source of the temperature and humidity of a thermometer or thermostat.
const ClimateSource = "climate"

// SignalSource is the name of the data source of the battery level and signal strength (RSSI) of a wireless thermometer.
const SignalSource = "signal"

// seriesSpec describes a column of a data source's response (see datasource.Spec).
type seriesSpec = datasource.Spec

var (
	climateSpecs = []seriesSpec{
		{Field: "Temperature", Name: "temperature", Unit: "C"},
		{Field: "Humidity", Name: "humidity", Unit: "%", Optional: true},
	}
	// Battery is stored when it changes, so a bucket or row without one carries the last (see the history repo).
	// thermostatSpecs add the setpoints to the climate. They are stored on change, so a bucket has its last value, and a mode that
	// does not use one has none.
	thermostatSpecs = []seriesSpec{
		{Field: "Temperature", Name: "temperature", Unit: "C"},
		{Field: "Humidity", Name: "humidity", Unit: "%", Optional: true},
		{Field: "HeatSetpoint", Name: "heat_setpoint", Unit: "C", Optional: true, Last: true, ZeroIsGap: true},
		{Field: "CoolSetpoint", Name: "cool_setpoint", Unit: "C", Optional: true, Last: true, ZeroIsGap: true},
	}

	signalSpecs = []seriesSpec{
		{Field: "BatteryLevel", Name: "battery", Unit: "%", Optional: true, Last: true},
		{Field: "RSSI", Name: "rssi", Unit: "dBm", Optional: true},
	}
)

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
		p.state.container.RegisterEntityDataSource(entityType, EcoSource, p.ecoDataSource)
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
		// The climate, and the setpoints.
		return p.startSeriesQuery(entityId, request, thermostatSpecs)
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
	return datasource.Query(ctx, repo, request, specs)
}

// bucketFor is the bucket for a request (see datasource.BucketFor).
func bucketFor(request spi.DataRequest) tracking.Bucket {
	return datasource.BucketFor(request)
}

func climateResponse(series tracking.Series) spi.DataResponse {
	return seriesResponse(series, climateSpecs)
}

func seriesResponse(series tracking.Series, specs []seriesSpec) spi.DataResponse {
	return datasource.Response(series, specs)
}

func toFloat(value any) (float64, bool) {
	return datasource.Float(value)
}
