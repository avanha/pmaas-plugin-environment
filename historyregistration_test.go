package environment

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-plugin-environment/internal/common"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	spi "github.com/avanha/pmaas-spi"
	spienvironment "github.com/avanha/pmaas-spi/environment"
)

func newPluginWithContainer(container *viewContainer) *plugin {
	p := &plugin{log: slog.New(slog.DiscardHandler), config: NewPluginConfig()}
	p.state.container = container
	p.state.entities = make(map[string]common.IStateTracker)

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

	p.processEntity("nest_1", entities.ThermostatType, "Hall", nil)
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
