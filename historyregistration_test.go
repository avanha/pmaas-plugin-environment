package environment

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-plugin-environment/internal/common"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	spi "github.com/avanha/pmaas-spi"
	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

func newPluginWithContainer(container *viewContainer) *plugin {
	p := &plugin{log: slog.New(slog.DiscardHandler), config: NewPluginConfig()}
	p.state.container = container
	p.state.entities = make(map[string]common.IStateTracker)
	p.state.workersCtx, p.state.stopWorkers = context.WithCancel(context.Background())

	return p
}

func wirelessState(temperature float32) spienvironment.WirelessThermometer {
	return spienvironment.WirelessThermometer{
		Name:       "Master Bedroom",
		SensorData: spienvironment.SensorData{HasData: true, Temperature: temperature, LastUpdateTime: time.Now()},
	}
}

func temperatureOf(t *testing.T, entity common.IStateTracker) float32 {
	t.Helper()

	switch state := entity.GetState().(type) {
	case thermometer.WirelessThermometer:
		return state.SensorData.Temperature
	case thermometer.Thermostat:
		return state.SensorData.Temperature
	default:
		t.Fatalf("unexpected state type %T", state)

		return 0
	}
}

func TestRegistration_AnEntityThatWillBeGivenHistoryHoldsItsUpdates(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}, historyDeclared: true}
	p := newPluginWithContainer(container)

	p.processEntity("bluetooth_1", entities.WirelessThermometerType, "Master Bedroom", nil)

	tracked := p.state.entities["bluetooth_1"]

	if err := p.applyState(tracked, wirelessState(21)); err != nil {
		t.Fatal(err)
	}

	if got := temperatureOf(t, tracked); got != 0 {
		t.Errorf("a provider is declared and the entity is tracked, so its updates wait for the restore, got %v", got)
	}

	p.removeEntity("bluetooth_1")
}

func TestRegistration_WithNoHistoryProviderUpdatesAreAppliedAtOnce(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}}
	p := newPluginWithContainer(container)

	p.processEntity("bluetooth_1", entities.WirelessThermometerType, "Master Bedroom", nil)
	tracked := p.state.entities["bluetooth_1"]

	if err := p.applyState(tracked, wirelessState(21)); err != nil {
		t.Fatal(err)
	}

	if got := temperatureOf(t, tracked); got != 21 {
		t.Errorf("nothing will restore it, so it must not wait, got %v", got)
	}
}

func TestRegistration_AnUntrackedEntityIsNeverHeldBack(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}, historyDeclared: true}
	p := newPluginWithContainer(container)

	// An unnamed device is not tracked, and the provider ignores it, so nothing will ever hand it a repo.
	p.processEntity("bluetooth_1", entities.WirelessThermometerType, "", nil)
	tracked := p.state.entities["bluetooth_1"]

	if err := p.applyState(tracked, wirelessState(21)); err != nil {
		t.Fatal(err)
	}

	if got := temperatureOf(t, tracked); got != 21 {
		t.Errorf("an untracked entity must not wait, got %v", got)
	}
}

func TestRegistration_AThermostatAlsoWaits(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}, historyDeclared: true}
	p := newPluginWithContainer(container)

	p.processEntity("nest_1", IThermostatType, "Hall", nil)
	tracked := p.state.entities["nest_1"]

	_ = p.applyState(tracked, spienvironment.Thermostat{
		Name: "Hall", HvacStatus: "HEATING",
		SensorData: spienvironment.SensorData{HasData: true, Temperature: 20, LastUpdateTime: time.Now()},
	})

	if got := temperatureOf(t, tracked); got != 0 {
		t.Errorf("a tracked thermostat waits for its restore too, got %v", got)
	}
}

func TestRegistration_AnEntityThatCouldNotBeRegisteredDoesNotLeaveAWaitingGoroutine(t *testing.T) {
	container := &viewContainer{
		views: map[string]spi.EntityViewFunc{}, historyDeclared: true, registerErr: errors.New("no"),
	}
	p := newPluginWithContainer(container)

	p.processEntity("bluetooth_1", entities.WirelessThermometerType, "Master Bedroom", nil)

	if _, ok := p.state.entities["bluetooth_1"]; ok {
		t.Fatal("a failed registration must not be tracked")
	}

	// The wait ends because the entity stopped expecting history; it then asks to resume on the plugin goroutine.
	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) && container.queuedCount() == 0 {
		time.Sleep(5 * time.Millisecond)
	}

	if container.queuedCount() == 0 {
		t.Error("the entity must stop waiting for a history repo when it cannot be registered")
	}
}

// pushSource is the stub of a producer that reports by push.
type pushSource struct{}

func (pushSource) TrackingMode() int { return tracking.ModePush }

func (pushSource) GetThermostatData() spienvironment.Thermostat {
	return spienvironment.Thermostat{
		Name: "Hall", HvacStatus: "OFF",
		SensorData: spienvironment.SensorData{HasData: true, Temperature: 20, LastUpdateTime: time.Now()},
	}
}

// pollSource is the stub of a producer that says nothing about how it reports.
type pollSource struct{}

func (pollSource) GetThermostatData() spienvironment.Thermostat {
	return pushSource{}.GetThermostatData()
}

// pollHintSource says explicitly that it has to be asked.
type pollHintSource struct{ pollSource }

func (pollHintSource) TrackingMode() int { return tracking.ModePoll }

func trackingConfigOf(t *testing.T, tracked common.IStateTracker) tracking.Config {
	t.Helper()

	switch entity := tracked.(type) {
	case *thermometer.Thermostat:
		return entity.TrackingConfig()
	case *thermometer.WirelessThermometer:
		return entity.TrackingConfig()
	default:
		t.Fatalf("unexpected entity type %T", tracked)

		return tracking.Config{}
	}
}

func TestRegistration_AProducerThatReportsByPushHasItsEntityTrackedByPush(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}}
	p := newPluginWithContainer(container)

	p.processEntity("nest_1", IThermostatType, "Hall", func() (any, error) { return pushSource{}, nil })

	config := trackingConfigOf(t, p.state.entities["nest_1"])

	if config.TrackingMode != tracking.ModePush || config.PollIntervalSeconds != 0 {
		t.Errorf("a producer that pushes is tracked by push, with no poll interval: %+v", config)
	}

	if config.CarryForwardLimit != 75*time.Minute {
		t.Errorf("rows come when something changes, so a value is carried a little past the hourly poll: %v", config.CarryForwardLimit)
	}

	if config.Name != "Thermostat_Hall" || config.Schema.InsertArgFactoryFn == nil || config.Schema.RestoreFn == nil {
		t.Errorf("the rest of the config is the same as for a polled entity: %+v", config)
	}

	if got := temperatureOf(t, p.state.entities["nest_1"]); got != 20 {
		t.Errorf("the initial state is still read from the same stub, got %v", got)
	}
}

func TestRegistration_AProducerWithNoHintOrAPollHintIsPolled(t *testing.T) {
	for name, source := range map[string]any{"no hint": pollSource{}, "poll hint": pollHintSource{}, "no stub": nil} {
		container := &viewContainer{views: map[string]spi.EntityViewFunc{}}
		p := newPluginWithContainer(container)
		var factory func() (any, error)

		if source != nil {
			factory = func() (any, error) { return source, nil }
		}

		p.processEntity("x_1", IThermostatType, "Hall", factory)

		config := trackingConfigOf(t, p.state.entities["x_1"])

		if config.TrackingMode != tracking.ModePoll || config.PollIntervalSeconds != 300 {
			t.Errorf("%s: expected polling every 300 seconds, got %+v", name, config)
		}

		if config.CarryForwardLimit != 0 {
			t.Errorf("a polled entity has a row at every poll, so an empty bucket is empty: %v", config.CarryForwardLimit)
		}
	}
}

func TestRegistration_AFailingSourceStubFactoryStillRegistersAPolledEntity(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}}
	p := newPluginWithContainer(container)

	p.processEntity("x_1", IThermostatType, "Hall", func() (any, error) { return nil, errors.New("gone") })

	if config := trackingConfigOf(t, p.state.entities["x_1"]); config.TrackingMode != tracking.ModePoll {
		t.Errorf("without a stub the entity is polled, got %+v", config)
	}
}

func TestRegistration_ATrackedWirelessThermometerHonorsThePushHintToo(t *testing.T) {
	container := &viewContainer{views: map[string]spi.EntityViewFunc{}}
	p := newPluginWithContainer(container)

	p.processEntity("bt_1", entities.WirelessThermometerType, "Garage", func() (any, error) { return pushSource{}, nil })

	if config := trackingConfigOf(t, p.state.entities["bt_1"]); config.TrackingMode != tracking.ModePush {
		t.Errorf("the hint is not specific to thermostats: %+v", config)
	}
}

// sourceRecorder is a container that records the data sources registered with it.
type sourceRecorder struct {
	spi.IPMAASContainer

	// registered is the name of the first source registered for a type; sources has every one, by type.
	registered map[reflect.Type]string
	sources    map[reflect.Type][]string
}

func (c *sourceRecorder) RegisterEntityDataSource(entityType reflect.Type, name string, _ spi.EntityDataSourceFunc) {
	if c.registered == nil {
		c.registered = map[reflect.Type]string{}
	}

	if c.sources == nil {
		c.sources = map[reflect.Type][]string{}
	}

	if _, ok := c.registered[entityType]; !ok {
		c.registered[entityType] = name
	}

	c.sources[entityType] = append(c.sources[entityType], name)
}
