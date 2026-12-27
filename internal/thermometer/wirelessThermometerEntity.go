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

func CreateWirelessThermometer(
	instanceId int,
	targetEntityId string,
	name string,
	entityType reflect.Type,
	trackingConfig tracking.Config) *WirelessThermometer {
	return &WirelessThermometer{
		Thermometer: Thermometer{
			WrappedEntity: wrapper.CreateWrappedEntity(
				"WirelessThermometer", instanceId, targetEntityId, name, entityType),
			LowTemperature:  1000,
			HighTemperature: -1000,
			LowHumidity:     1000,
			HighHumidity:    -1000,
			trackingConfig:  trackingConfig,
		},
		BatteryData: spienvironment.BatteryData{},
		RSSIData:    spienvironment.RSSIData{},
	}
}

type WirelessThermometer struct {
	Thermometer
	BatteryData spienvironment.BatteryData
	RSSIData    spienvironment.RSSIData
	stub        *wirelessThermometerStub
}

func (wt *WirelessThermometer) GetStub(container spi.IPMAASContainer) entities.WirelessThermometer {
	if wt.stub == nil {
		wt.stub = newWirelessThermometerStub(
			logging.For(container, "stub"),
			wt.Id,
			&spicommon.ThreadSafeEntityWrapper[entities.WirelessThermometer]{
				Container: container,
				Entity:    wt,
			})
	}

	return wt.stub

}

// CloseStubIfPresent invalidates the stub handed out by GetStub, if any, so later calls through it
// fail fast rather than reaching a deregistered entity. Call after DeregisterEntity, on the plugin
// goroutine, like GetStub.
func (wt *WirelessThermometer) CloseStubIfPresent() {
	wt.history.close()
	wt.changeSignal = nil
	wt.historyRepo = nil

	if wt.stub != nil {
		wt.stub.close()
		wt.stub = nil
	}
}

func (wt *WirelessThermometer) TrackingConfig() tracking.Config {
	return wt.trackingConfig
}

func (wt *WirelessThermometer) Data() tracking.DataSample {
	return tracking.DataSample{
		LastUpdateTime: wt.reportedUpdateTime(),
		Data: data.WirelessThermometerData{
			Temperature:    wt.SensorData.Temperature,
			HasHumidity:    wt.SensorData.HasHumidity,
			Humidity:       wt.SensorData.Humidity,
			BatteryLevel:   int32(wt.BatteryData.Level),
			RSSI:           int32(wt.RSSIData.RSSI),
			LastUpdateTime: wt.SensorData.LastUpdateTime,
		},
	}
}

func (wt *WirelessThermometer) GetSortKey() string {
	return wt.Name
}

func (wt *WirelessThermometer) GetState() any {
	snapshot := *wt
	snapshot.stub = nil
	snapshot.history = nil
	snapshot.changeSignal = nil
	snapshot.historyRepo = nil

	return snapshot
}

func (wt *WirelessThermometer) PortableState() (string, string, any) {
	return "WirelessThermometer", wt.Name, spienvironment.WirelessThermometer{
		Name:        wt.Name,
		RSSIData:    wt.RSSIData,
		BatteryData: wt.BatteryData,
		SensorData:  wt.SensorData,
	}
}

func (wt *WirelessThermometer) ProcessNewState(newState any, publishEventFunc func(pmassEntityId string, event any)) error {
	now := time.Now()

	if wt.history.hold(newState, now, publishEventFunc) {
		return nil
	}

	return wt.processNewState(newState, now, publishEventFunc)
}

// processNewState handles an update of the state that was received at now.
func (wt *WirelessThermometer) processNewState(
	newState any, now time.Time, publishEventFunc func(pmassEntityId string, event any)) error {
	newWirelessThermometerState, ok := newState.(spienvironment.WirelessThermometer)

	if !ok {
		return fmt.Errorf(
			"unable to process state for WirelessThermomemter %s, unexpected incoming state type: %T",
			wt.Id, newState)
	}

	var entityEvent *spievents.EntityEvent = nil
	getEntityEvent := func() *spievents.EntityEvent {
		if entityEvent == nil {
			entityEvent = &spievents.EntityEvent{
				Id:         wt.PmaasEntityId,
				EntityType: wt.EntityType,
				Name:       wt.Name,
			}
		}
		return entityEvent
	}

	nameUpdated := false
	rssiUpdated := false
	batteryLevelUpdated := false
	currentName := wt.Name
	currentTemperature := wt.SensorData.Temperature
	currentHumidity := wt.SensorData.Humidity

	if currentName != newWirelessThermometerState.Name {
		wt.Name = newWirelessThermometerState.Name
		nameUpdated = true
	}

	// An empty incoming value means the source doesn't know it yet; keep what we have. Otherwise
	// always take the incoming value (so its timestamp stays current), and report a change when it
	// is the first value we've seen or the level differs - a real 0% battery must not be mistaken
	// for the zero value.
	if incoming := newWirelessThermometerState.RSSIData; !incoming.IsEmpty() {
		rssiUpdated = wt.RSSIData.IsEmpty() || wt.RSSIData.RSSI != incoming.RSSI
		wt.RSSIData = incoming
	}

	if incoming := newWirelessThermometerState.BatteryData; !incoming.IsEmpty() {
		batteryLevelUpdated = wt.BatteryData.IsEmpty() || wt.BatteryData.Level != incoming.Level
		wt.BatteryData = incoming
	}

	temperatureUpdated, humidityUpdated := wt.applySensorData(newWirelessThermometerState.SensorData, now)

	if nameUpdated {
		event := spievents.EntityNameChangedEvent{
			EntityEvent: *getEntityEvent(),
			NewName:     newWirelessThermometerState.Name,
			OldName:     currentName,
		}
		publishEventFunc(wt.PmaasEntityId, event)
	}

	if rssiUpdated {
		// TODO: Publish RSSIChangedEvent
	}

	if batteryLevelUpdated {
		// TODO: Publish BatteryLevelChangedEvent
	}

	if temperatureUpdated {
		event := spienvironment.TemperatureChangeEvent{
			EntityEvent: *getEntityEvent(),
			NewValue:    newWirelessThermometerState.SensorData.Temperature,
			OldValue:    currentTemperature,
		}
		publishEventFunc(wt.PmaasEntityId, event)
	}

	if humidityUpdated {
		event := spienvironment.HumidityChangeEvent{
			EntityEvent: *getEntityEvent(),
			NewValue:    newWirelessThermometerState.SensorData.Humidity,
			OldValue:    currentHumidity,
		}
		publishEventFunc(wt.PmaasEntityId, event)
	}

	wt.signalChange()

	return nil
}

// ExpectHistory is called when the entity is registered, if the server has a history provider and the entity is
// tracked. Updates are then held until its state has been restored from history, up to LoadWaitTimeout.
func (wt *WirelessThermometer) ExpectHistory(log *slog.Logger, enqueue func(func()) error) {
	wt.expectHistory(log, enqueue, historyHooks{read: wt.readHistory, process: wt.processNewState})
}

// readHistory reads the day's samples, off the plugin goroutine, and returns the function that applies them.
func (wt *WirelessThermometer) readHistory(
	ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) (func(), error) {
	samples, err := readDay(ctx, repo, now)

	if err != nil {
		return nil, err
	}

	readings := make([]sensorSample, 0, len(samples))
	var last data.WirelessThermometerData
	var lastTime time.Time

	for _, sample := range samples {
		stored, ok := sample.Data.(data.WirelessThermometerData)

		if !ok {
			return nil, fmt.Errorf("unexpected sample type %T", sample.Data)
		}

		readings = append(readings, sensorSample{at: sample.LastUpdateTime, reading: spienvironment.SensorData{
			HasData: true, Temperature: stored.Temperature, HasHumidity: stored.HasHumidity,
			Humidity: stored.Humidity,
		}})
		last, lastTime = stored, sample.LastUpdateTime
	}

	return func() {
		wt.replaySensorData(readings, now.Location())

		// A level or signal of 0 is stored as unknown, so only a stored value is restored.
		if last.BatteryLevel != 0 && wt.BatteryData.IsEmpty() {
			wt.BatteryData = spienvironment.BatteryData{Level: int(last.BatteryLevel), LastUpdateTime: lastTime}
		}

		if last.RSSI != 0 && wt.RSSIData.IsEmpty() {
			wt.RSSIData = spienvironment.RSSIData{RSSI: int(last.RSSI), LastUpdateTime: lastTime}
		}
	}, nil
}
