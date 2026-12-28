package data

import (
	"reflect"
	"time"

	"github.com/avanha/pmaas-spi/environment"
)

type ThermostatData struct {
	Temperature float32 `track:"always"`
	HasHumidity bool
	Humidity    float32 `track:"always,nullable"`
	// HvacStatus is what the system is actually doing right now: "OFF", "HEATING", "COOLING".
	HvacStatus string `track:"always"`
	// Mode is the configured mode, independent of HvacStatus: "HEAT", "COOL", "HEATCOOL", "OFF".
	Mode         string                   `track:"always"`
	EcoMode      string                   `track:"always"`
	HeatSetpoint float32                  `track:"onchange,nullable"`
	CoolSetpoint float32                  `track:"onchange,nullable"`
	Connectivity environment.Connectivity `track:"always,dataType=int"`
	// HvacStatusSince is when HvacStatus last changed to its current value, as this plugin saw it. It is the exact
	// time of the change, not the time of the poll, and is stored only when it changes. The zero time means unknown:
	// the status was first seen with no history of when it began.
	HvacStatusSince time.Time `track:"onchange,nullable"`
	// UpdateCount is how many state updates the entity has received from its producer since the process started: an
	// ever increasing count that starts again at every restart. The difference between two rows is how many updates
	// the later one covers, which says how often the producer reports.
	UpdateCount    int64     `track:"always"`
	LastUpdateTime time.Time `track:"always"`
}

var ThermostatDataType = reflect.TypeOf((*ThermostatData)(nil)).Elem()

// ThermostatDataRestore completes a sample read back from history, see ThermometerDataRestore.
func ThermostatDataRestore(genericDataPointer *any, row map[string]any) error {
	restored := (*genericDataPointer).(ThermostatData)
	restored.HasHumidity = row["Humidity"] != nil
	*genericDataPointer = restored

	return nil
}

func ThermostatDataToInsertArgs(anyData *any) ([]any, error) {
	sd := (*anyData).(ThermostatData)
	var humidity any = nil
	var heatSetpoint any = nil
	var coolSetpoint any = nil

	if sd.HasHumidity {
		humidity = sd.Humidity
	}

	// A setpoint is meaningful whenever its mode is enabled, regardless of whether the system is
	// actively running right now (HvacStatus) — a HEATCOOL-mode thermostat has both setpoints in effect
	// simultaneously even while idle.
	// A setpoint of zero is one that is not known: the producer has not reported it (as after a restart, or in eco mode, when the
	// device reports none), and no thermostat is set to freezing. Stored as zero it would be a change, and a false one.
	if (sd.Mode == "HEAT" || sd.Mode == "HEATCOOL") && sd.HeatSetpoint != 0 {
		heatSetpoint = sd.HeatSetpoint
	}

	if (sd.Mode == "COOL" || sd.Mode == "HEATCOOL") && sd.CoolSetpoint != 0 {
		coolSetpoint = sd.CoolSetpoint
	}

	var hvacStatusSince any = nil

	if !sd.HvacStatusSince.IsZero() {
		hvacStatusSince = sd.HvacStatusSince
	}

	// The order is that of the fields with a track tag, which is the order of the columns.
	return []any{
		sd.Temperature, humidity, sd.HvacStatus, sd.Mode, sd.EcoMode, heatSetpoint, coolSetpoint,
		sd.Connectivity, hvacStatusSince, sd.UpdateCount, sd.LastUpdateTime,
	}, nil
}
