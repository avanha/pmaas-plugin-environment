package thermometer

import (
	"context"
	"fmt"
	"github.com/avanha/pmaas-spi/logging"
	"log/slog"
	"reflect"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-plugin-environment/internal/wrapper"
	"github.com/avanha/pmaas-spi"
	spicommon "github.com/avanha/pmaas-spi/common"
	spienvironment "github.com/avanha/pmaas-spi/environment"
	spievents "github.com/avanha/pmaas-spi/events"
	"github.com/avanha/pmaas-spi/tracking"
)

func CreateThermostat(
	instanceId int,
	targetEntityId string,
	name string,
	entityType reflect.Type,
	trackingConfig tracking.Config) *Thermostat {
	return &Thermostat{
		Thermometer: Thermometer{
			WrappedEntity: wrapper.CreateWrappedEntity(
				"Thermostat", instanceId, targetEntityId, name, entityType),
			LowTemperature:  1000,
			HighTemperature: -1000,
			LowHumidity:     1000,
			HighHumidity:    -1000,
			trackingConfig:  trackingConfig,
		},
	}
}

// Thermostat re-hosts a thermostat-like device (advertised elsewhere via environment.IThermostat) as a
// tracked, renderable entity, the same way WirelessThermometer does for environment.IWirelessThermometer
// devices. It doesn't carry RSSIData/BatteryData like WirelessThermometer does — a thermostat isn't a
// battery-powered wireless sensor — just the HVAC-specific attributes on top of the shared Thermometer.
type Thermostat struct {
	Thermometer
	HvacStatus string
	// HvacStatusSince is when HvacStatus last changed to its current value, as this entity saw it: the exact time of the
	// change, not of the poll. It is restored from history across restarts. The zero time means unknown, which is the
	// case until the first change is seen when there is no history of when the status began.
	HvacStatusSince time.Time
	// UpdateCount is how many updates of the state this entity has applied since it started, counting the one that
	// seeded it at registration and each held update when it is applied. It is not restored: it starts again from 0 at
	// every restart, and is tracked so that the rate of the producer's updates can be read from the history.
	UpdateCount int64
	// Mode is the configured mode (HEAT/COOL/HEATCOOL/OFF), independent of HvacStatus (what it's
	// actually doing right now). A HEATCOOL-mode thermostat has both setpoints meaningful at once.
	Mode         string
	EcoMode      string
	HeatSetpoint float32
	CoolSetpoint float32
	// OfflineSince and OnlineSince are when Connectivity last transitioned to
	// spienvironment.ConnectivityOffline/ConnectivityOnline respectively — computed by the producer
	// plugin (which knows when the transition actually happened, not just when we last heard about it)
	// and just relayed here as-is, the same way HeatSetpoint/CoolSetpoint are kept current without this
	// plugin re-deriving them.
	Connectivity spienvironment.Connectivity
	OfflineSince time.Time
	OnlineSince  time.Time
	stub         *thermostatStub
}

func (t *Thermostat) GetStub(container spi.IPMAASContainer) entities.Thermostat {
	if t.stub == nil {
		t.stub = newThermostatStub(
			logging.For(container, "stub"),
			t.Id,
			&spicommon.ThreadSafeEntityWrapper[entities.Thermostat]{
				Container: container,
				Entity:    t,
			})
	}

	return t.stub
}

// CloseStubIfPresent invalidates the stub handed out by GetStub, if any, so later calls through it
// fail fast rather than reaching a deregistered entity. Call after DeregisterEntity, on the plugin
// goroutine, like GetStub.
func (t *Thermostat) CloseStubIfPresent() {
	t.history.close()
	t.changeSignal = nil
	t.historyRepo = nil

	if t.stub != nil {
		t.stub.close()
		t.stub = nil
	}
}

func (t *Thermostat) TrackingConfig() tracking.Config {
	return t.trackingConfig
}

func (t *Thermostat) Data() tracking.DataSample {
	return tracking.DataSample{
		LastUpdateTime: t.reportedUpdateTime(),
		Data: data.ThermostatData{
			Temperature:     t.SensorData.Temperature,
			HasHumidity:     t.SensorData.HasHumidity,
			Humidity:        t.SensorData.Humidity,
			HvacStatus:      t.HvacStatus,
			Mode:            t.Mode,
			EcoMode:         t.EcoMode,
			HeatSetpoint:    t.HeatSetpoint,
			CoolSetpoint:    t.CoolSetpoint,
			Connectivity:    t.Connectivity,
			HvacStatusSince: t.HvacStatusSince,
			UpdateCount:     t.UpdateCount,
			LastUpdateTime:  t.SensorData.LastUpdateTime,
		},
	}
}

func (t *Thermostat) GetSortKey() string {
	return t.Name
}

func (t *Thermostat) GetState() any {
	snapshot := *t
	snapshot.stub = nil
	snapshot.history = nil
	snapshot.changeSignal = nil
	snapshot.historyRepo = nil

	return snapshot
}

func (t *Thermostat) PortableState() (string, string, any) {
	return "Thermostat", t.Name, spienvironment.Thermostat{
		Name:           t.Name,
		SensorData:     t.SensorData,
		HvacStatus:     t.HvacStatus,
		Mode:           t.Mode,
		EcoMode:        t.EcoMode,
		HeatSetpoint:   t.HeatSetpoint,
		CoolSetpoint:   t.CoolSetpoint,
		Connectivity:   t.Connectivity,
		OfflineSince:   t.OfflineSince,
		OnlineSince:    t.OnlineSince,
		LastUpdateTime: t.SensorData.LastUpdateTime,
	}
}

func (t *Thermostat) ProcessNewState(newState any, publishEventFunc func(pmassEntityId string, event any)) error {
	now := time.Now()

	if t.history.hold(newState, now, publishEventFunc) {
		return nil
	}

	return t.processNewState(newState, now, publishEventFunc)
}

// processNewState handles an update of the state that was received at now.
func (t *Thermostat) processNewState(
	newState any, now time.Time, publishEventFunc func(pmassEntityId string, event any)) error {
	newThermostatState, ok := newState.(spienvironment.Thermostat)

	if !ok {
		return fmt.Errorf(
			"unable to process state for Thermostat %s, unexpected incoming state type: %T",
			t.Id, newState)
	}

	t.UpdateCount++

	var entityEvent *spievents.EntityEvent = nil
	getEntityEvent := func() *spievents.EntityEvent {
		if entityEvent == nil {
			entityEvent = &spievents.EntityEvent{
				Id:         t.PmaasEntityId,
				EntityType: t.EntityType,
				Name:       t.Name,
			}
		}
		return entityEvent
	}

	nameUpdated := false
	hvacStatusUpdated := false
	modeUpdated := false
	ecoModeUpdated := false
	connectivityUpdated := false
	currentName := t.Name
	currentTemperature := t.SensorData.Temperature
	currentHumidity := t.SensorData.Humidity
	currentHvacStatus := t.HvacStatus
	currentMode := t.Mode
	currentEcoMode := t.EcoMode
	currentConnectivity := t.Connectivity

	if currentName != newThermostatState.Name {
		t.Name = newThermostatState.Name
		nameUpdated = true
	}

	if currentHvacStatus != newThermostatState.HvacStatus {
		t.HvacStatus = newThermostatState.HvacStatus
		hvacStatusUpdated = true

		// The first status seen is not a change: when it began is not known, unless history says so.
		if currentHvacStatus != "" {
			t.HvacStatusSince = now
		}
	}

	if currentMode != newThermostatState.Mode {
		t.Mode = newThermostatState.Mode
		modeUpdated = true
	}

	if currentEcoMode != newThermostatState.EcoMode {
		t.EcoMode = newThermostatState.EcoMode
		ecoModeUpdated = true
	}

	if currentConnectivity != newThermostatState.Connectivity {
		t.Connectivity = newThermostatState.Connectivity
		connectivityUpdated = true
	}

	// OfflineSince/OnlineSince are timestamps accompanying Connectivity, not independent state of their
	// own — no separate change event for them. The producer (which knows exactly when each transition
	// happened, not just when we last heard about it) already computed the correct values; just relay
	// them.
	t.OfflineSince = newThermostatState.OfflineSince
	t.OnlineSince = newThermostatState.OnlineSince

	// Setpoints aren't tracked for high/low extremes the way temperature/humidity are, and don't
	// currently have their own change event — just kept current.
	t.HeatSetpoint = newThermostatState.HeatSetpoint
	t.CoolSetpoint = newThermostatState.CoolSetpoint
	temperatureUpdated, humidityUpdated := t.applySensorData(newThermostatState.SensorData, now)

	if nameUpdated {
		event := spievents.EntityNameChangedEvent{
			EntityEvent: *getEntityEvent(),
			NewName:     newThermostatState.Name,
			OldName:     currentName,
		}
		publishEventFunc(t.PmaasEntityId, event)
	}

	if hvacStatusUpdated {
		// TODO: Publish HvacStatusChangedEvent
	}

	if modeUpdated {
		// TODO: Publish ModeChangedEvent
	}

	if ecoModeUpdated {
		// TODO: Publish EcoModeChangedEvent
	}

	if connectivityUpdated {
		// TODO: Publish ConnectivityChangedEvent
	}

	if temperatureUpdated {
		event := spienvironment.TemperatureChangeEvent{
			EntityEvent: *getEntityEvent(),
			NewValue:    newThermostatState.SensorData.Temperature,
			OldValue:    currentTemperature,
		}
		publishEventFunc(t.PmaasEntityId, event)
	}

	if humidityUpdated {
		event := spienvironment.HumidityChangeEvent{
			EntityEvent: *getEntityEvent(),
			NewValue:    newThermostatState.SensorData.Humidity,
			OldValue:    currentHumidity,
		}
		publishEventFunc(t.PmaasEntityId, event)
	}

	t.signalChange()

	return nil
}

// ExpectHistory is called when the entity is registered, if the server has a history provider and the entity is
// tracked. Updates are then held until its state has been restored from history, up to LoadWaitTimeout.
func (t *Thermostat) ExpectHistory(log *slog.Logger, enqueue func(func()) error) {
	t.expectHistory(log, enqueue, historyHooks{read: t.readHistory, process: t.processNewState})
}

// readHistory reads the day's samples, off the plugin goroutine, and returns the function that applies them.
func (t *Thermostat) readHistory(
	ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) (func(), error) {
	samples, err := readDay(ctx, repo, now)

	if err != nil {
		return nil, err
	}

	readings := make([]sensorSample, 0, len(samples))
	stored := make([]data.ThermostatData, 0, len(samples))

	for _, sample := range samples {
		row, ok := sample.Data.(data.ThermostatData)

		if !ok {
			return nil, fmt.Errorf("unexpected sample type %T", sample.Data)
		}

		readings = append(readings, sensorSample{at: sample.LastUpdateTime, reading: spienvironment.SensorData{
			HasData: true, Temperature: row.Temperature, HasHumidity: row.HasHumidity, Humidity: row.Humidity,
		}})
		stored = append(stored, row)
	}

	last := stored[len(stored)-1]
	since := last.HvacStatusSince

	if since.IsZero() {
		since = statusRunStart(samples, stored)
	}

	if since.IsZero() {
		since = lastStatusChange(ctx, repo, now)
	}

	return func() {
		t.replaySensorData(readings, now.Location())
		t.HvacStatus = last.HvacStatus
		t.HvacStatusSince = since.In(now.Location())
		t.Mode = last.Mode
		t.EcoMode = last.EcoMode
		t.HeatSetpoint = last.HeatSetpoint
		t.CoolSetpoint = last.CoolSetpoint
		t.Connectivity = last.Connectivity
	}, nil
}

// statusRunStart is the time of the first of the newest rows that have the status of the newest row, or the zero time if
// the rows all have it: when it began is then before the rows.
func statusRunStart(samples []tracking.DataSample, rows []data.ThermostatData) time.Time {
	last := len(rows) - 1

	for i := last; i > 0; i-- {
		if rows[i-1].HvacStatus != rows[last].HvacStatus {
			return samples[i].LastUpdateTime
		}
	}

	return time.Time{}
}

// lastStatusChange is when the status last changed, as far back as common.MarkerLookback, from the history of the status
// column, or the zero time if it did not, or the history could not be read.
func lastStatusChange(ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) time.Time {
	result := repo.Transitions(ctx, tracking.TransitionsQuery{
		From:  now.Add(-markerLookback),
		To:    now,
		Field: "HvacStatus",
	})

	if result.Error != nil || len(result.Result.Items) == 0 {
		return time.Time{}
	}

	return result.Result.Items[len(result.Result.Items)-1].Time
}
