package data

import (
	"testing"
	"time"

	"github.com/avanha/pmaas-spi/environment"
)

func TestRestore_HumidityStoredAsNullMeansTheSensorHasNone(t *testing.T) {
	for name, restore := range map[string]func(*any, map[string]any) error{
		"thermometer": ThermometerDataRestore,
		"wireless":    WirelessThermometerDataRestore,
		"thermostat":  ThermostatDataRestore,
	} {
		for _, value := range []struct {
			stored any
			has    bool
		}{{nil, false}, {float64(0), true}, {float64(41.5), true}} {
			var sample any

			switch name {
			case "thermometer":
				sample = ThermometerData{}
			case "wireless":
				sample = WirelessThermometerData{}
			default:
				sample = ThermostatData{}
			}

			if err := restore(&sample, map[string]any{"Humidity": value.stored}); err != nil {
				t.Fatal(err)
			}

			var got bool

			switch restored := sample.(type) {
			case ThermometerData:
				got = restored.HasHumidity
			case WirelessThermometerData:
				got = restored.HasHumidity
			case ThermostatData:
				got = restored.HasHumidity
			}

			if got != value.has {
				t.Errorf("%s: stored %v: expected HasHumidity %v, got %v", name, value.stored, value.has, got)
			}
		}
	}
}

func TestThermostatDataToInsertArgs_FollowsTheOrderOfTheTrackedFields(t *testing.T) {
	since := time.Date(2026, 12, 27, 6, 30, 0, 0, time.UTC)
	updated := since.Add(time.Hour)
	var sample any = ThermostatData{
		Temperature: 20.5, HasHumidity: true, Humidity: 40, HvacStatus: "HEATING", Mode: "HEAT", EcoMode: "OFF",
		HeatSetpoint: 21, Connectivity: environment.ConnectivityOnline, HvacStatusSince: since, UpdateCount: 7,
		LastUpdateTime: updated,
	}

	args, err := ThermostatDataToInsertArgs(&sample)

	if err != nil {
		t.Fatal(err)
	}

	expected := []any{
		float32(20.5), float32(40), "HEATING", "HEAT", "OFF", float32(21), nil, environment.ConnectivityOnline, since, int64(7), updated,
	}

	if len(args) != len(expected) {
		t.Fatalf("expected %d args, got %d: %v", len(expected), len(args), args)
	}

	for i := range expected {
		if args[i] != expected[i] {
			t.Errorf("arg %d: expected %v, got %v", i, expected[i], args[i])
		}
	}
}

func TestThermostatDataToInsertArgs_AnUnknownStatusTimeIsNull(t *testing.T) {
	var sample any = ThermostatData{HvacStatus: "OFF", Mode: "OFF", LastUpdateTime: time.Now()}
	args, _ := ThermostatDataToInsertArgs(&sample)

	if args[8] != nil {
		t.Errorf("a status time that is unknown must be stored as NULL, got %v", args[8])
	}
}

func TestThermostatDataToInsertArgs_ASetpointOfZeroIsNotKnownAndIsNull(t *testing.T) {
	var sample any = ThermostatData{HvacStatus: "OFF", Mode: "HEATCOOL", HeatSetpoint: 0, CoolSetpoint: 24, LastUpdateTime: time.Now()}
	args, _ := ThermostatDataToInsertArgs(&sample)

	if args[5] != nil || args[6] != float32(24) {
		t.Errorf("the heat setpoint is NULL and the cool setpoint is stored, got %v and %v", args[5], args[6])
	}
}
