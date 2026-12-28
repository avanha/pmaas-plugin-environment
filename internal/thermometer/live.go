package thermometer

import (
	"math"
	"time"

	spienvironment "github.com/avanha/pmaas-spi/environment"
)

// Live is the entity's state as the detail page shows it live: the current reading, the extremes of today, and for a wireless
// thermometer its battery and signal. A value that the entity does not have is not Has... and is zero.
type Live struct {
	HasReading bool
	// ReadingTime is when the reading was taken, as the producer said.
	ReadingTime time.Time
	Temperature float64

	HasHumidity bool
	Humidity    float64

	HasTemperatureExtremes bool
	TemperatureHigh        float64
	TemperatureHighTime    time.Time
	TemperatureLow         float64
	TemperatureLowTime     time.Time

	HasHumidityExtremes bool
	HumidityHigh        float64
	HumidityHighTime    time.Time
	HumidityLow         float64
	HumidityLowTime     time.Time

	HasBattery  bool
	Battery     int
	BatteryTime time.Time

	HasRSSI  bool
	RSSI     int
	RSSITime time.Time

	// HasHvac is whether the entity is a thermostat, with what follows. HvacStatus is "OFF", "HEATING" or "COOLING", since when (zero
	// when not known). A setpoint is only there when it is known and the mode uses it.
	HasHvac         bool
	Mode            string
	EcoMode         string
	HvacStatus      string
	HvacStatusSince time.Time
	HasHeatSetpoint bool
	HeatSetpoint    float64
	HasCoolSetpoint bool
	CoolSetpoint    float64

	// Connectivity is as the producer reports it, and ConnectivitySince when that began, if the producer said.
	Connectivity      spienvironment.Connectivity
	ConnectivitySince time.Time
}

// Live reads the live state. Call it on the plugin goroutine, which owns the entity.
func (t *Thermometer) Live() Live {
	live := Live{}

	if t.SensorData.IsEmpty() {
		return live
	}

	live.HasReading = true
	live.ReadingTime = t.SensorData.LastUpdateTime
	live.Temperature = float64(t.SensorData.Temperature)
	live.HasHumidity = t.SensorData.HasHumidity
	live.Humidity = float64(t.SensorData.Humidity)

	// An extreme with no time was not set today (see applySensorData), and still has its sentinel value.
	if !t.HighTemperatureTime.IsZero() && !t.LowTemperatureTime.IsZero() {
		live.HasTemperatureExtremes = true
		live.TemperatureHigh, live.TemperatureHighTime = float64(t.HighTemperature), t.HighTemperatureTime
		live.TemperatureLow, live.TemperatureLowTime = float64(t.LowTemperature), t.LowTemperatureTime
	}

	if !t.HighHumidityTime.IsZero() && !t.LowHumidityTime.IsZero() {
		live.HasHumidityExtremes = true
		live.HumidityHigh, live.HumidityHighTime = float64(t.HighHumidity), t.HighHumidityTime
		live.HumidityLow, live.HumidityLowTime = float64(t.LowHumidity), t.LowHumidityTime
	}

	return live
}

// Live reads the live state, with the battery and the signal. Call it on the plugin goroutine.
func (wt *WirelessThermometer) Live() Live {
	live := wt.Thermometer.Live()

	if !wt.BatteryData.IsEmpty() {
		live.HasBattery = true
		live.Battery = wt.BatteryData.Level
		live.BatteryTime = wt.BatteryData.LastUpdateTime
	}

	if !wt.RSSIData.IsEmpty() {
		live.HasRSSI = true
		live.RSSI = wt.RSSIData.RSSI
		live.RSSITime = wt.RSSIData.LastUpdateTime
	}

	return live
}

// DewPoint is the temperature, in degrees Celsius, at which air at the given temperature and relative humidity (percent) is saturated,
// by the Magnus formula with the constants for water that hold from -45 to 60 degrees. It reports false when it cannot be found: no
// humidity, or one that is not above zero.
func DewPoint(temperature float64, humidity float64) (float64, bool) {
	const (
		b = 17.62
		c = 243.12
	)

	if humidity <= 0 || humidity > 100 || math.IsNaN(temperature) || math.IsNaN(humidity) {
		return 0, false
	}

	gamma := math.Log(humidity/100) + b*temperature/(c+temperature)

	return c * gamma / (b - gamma), true
}

// Live reads the live state, with what the HVAC is doing and its setpoints. Call it on the plugin goroutine.
func (t *Thermostat) Live() Live {
	live := t.Thermometer.Live()

	live.HasHvac = true
	live.Mode = t.Mode
	live.EcoMode = t.EcoMode
	live.HvacStatus = t.HvacStatus
	live.HvacStatusSince = t.HvacStatusSince
	live.Connectivity = t.Connectivity

	switch t.Connectivity {
	case spienvironment.ConnectivityOnline:
		live.ConnectivitySince = t.OnlineSince
	case spienvironment.ConnectivityOffline:
		live.ConnectivitySince = t.OfflineSince
	}

	// A setpoint of zero is one the producer has not reported.
	if (t.Mode == "HEAT" || t.Mode == "HEATCOOL") && t.HeatSetpoint != 0 {
		live.HasHeatSetpoint, live.HeatSetpoint = true, float64(t.HeatSetpoint)
	}

	if (t.Mode == "COOL" || t.Mode == "HEATCOOL") && t.CoolSetpoint != 0 {
		live.HasCoolSetpoint, live.CoolSetpoint = true, float64(t.CoolSetpoint)
	}

	return live
}
