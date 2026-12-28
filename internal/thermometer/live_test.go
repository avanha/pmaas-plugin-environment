package thermometer

import (
	"github.com/avanha/pmaas-plugin-environment/entities"
	"math"
	"testing"
	"time"

	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

func TestDewPoint_MatchesKnownValues(t *testing.T) {
	// Values from psychrometric tables, to within 0.2 of a degree (tables differ in the second decimal, and the Magnus constants are an approximation).
	for _, c := range []struct{ t, h, want float64 }{
		{20, 50, 9.3}, {25, 60, 16.7}, {30, 80, 26.2}, {0, 100, 0}, {-10, 50, -18.5}, {21.5, 49.5, 10.6},
	} {
		got, ok := DewPoint(c.t, c.h)

		if !ok || math.Abs(got-c.want) > 0.2 {
			t.Errorf("DewPoint(%v, %v) = %v, %v, want about %v", c.t, c.h, got, ok, c.want)
		}
	}
}

func TestDewPoint_HasNoValueWithoutAUsableHumidity(t *testing.T) {
	for _, h := range []float64{0, -5, 100.5, math.NaN()} {
		if _, ok := DewPoint(20, h); ok {
			t.Errorf("humidity %v has no dew point", h)
		}
	}
}

func TestLive_IsEmptyBeforeAReadingAndHasTheReadingAndTodaysExtremesAfter(t *testing.T) {
	wt := CreateWirelessThermometer(1, "target", "Patio", nil, tracking.Config{TrackingMode: tracking.ModePoll})

	if wt.Live().HasReading {
		t.Error("no reading yet")
	}

	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	wt.applySensorData(spienvironment.SensorData{HasData: true, Temperature: 20, HasHumidity: true, Humidity: 50, LastUpdateTime: now}, now)
	wt.applySensorData(spienvironment.SensorData{HasData: true, Temperature: 22, HasHumidity: true, Humidity: 45, LastUpdateTime: now.Add(time.Hour)}, now.Add(time.Hour))
	wt.applySensorData(spienvironment.SensorData{HasData: true, Temperature: 19, HasHumidity: true, Humidity: 55, LastUpdateTime: now.Add(2 * time.Hour)}, now.Add(2*time.Hour))
	wt.BatteryData = spienvironment.BatteryData{Level: 87, LastUpdateTime: now}
	wt.RSSIData = spienvironment.RSSIData{RSSI: -62, LastUpdateTime: now.Add(time.Hour)}

	live := wt.Live()

	if !live.HasReading || live.Temperature != 19 || live.Humidity != 55 || !live.HasHumidity || !live.ReadingTime.Equal(now.Add(2*time.Hour)) {
		t.Errorf("reading: %+v", live)
	}

	if !live.HasTemperatureExtremes || live.TemperatureHigh != 22 || !live.TemperatureHighTime.Equal(now.Add(time.Hour)) ||
		live.TemperatureLow != 19 || !live.TemperatureLowTime.Equal(now.Add(2*time.Hour)) {
		t.Errorf("temperature extremes: %+v", live)
	}

	if !live.HasHumidityExtremes || live.HumidityHigh != 55 || live.HumidityLow != 45 || !live.HumidityLowTime.Equal(now.Add(time.Hour)) {
		t.Errorf("humidity extremes: %+v", live)
	}

	if !live.HasBattery || live.Battery != 87 || !live.HasRSSI || live.RSSI != -62 || !live.RSSITime.Equal(now.Add(time.Hour)) {
		t.Errorf("battery and signal: %+v", live)
	}
}

func TestLive_ASensorWithNoHumidityHasNoHumidityAndNoBatteryUnlessItHasOne(t *testing.T) {
	wt := CreateWirelessThermometer(1, "target", "Patio", nil, tracking.Config{TrackingMode: tracking.ModePoll})
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	wt.applySensorData(spienvironment.SensorData{HasData: true, Temperature: 20, LastUpdateTime: now}, now)

	live := wt.Live()

	if !live.HasReading || live.HasHumidity || live.HasHumidityExtremes || live.HasBattery || live.HasRSSI {
		t.Errorf("%+v", live)
	}
}

func TestThermostatLive_HasTheStatusTheSetpointsOfTheModeAndTheConnection(t *testing.T) {
	ts := CreateThermostat(2, "target", "Hall", entities.ThermostatType, tracking.Config{TrackingMode: tracking.ModePoll})
	now := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
	ts.applySensorData(spienvironment.SensorData{HasData: true, Temperature: 20, LastUpdateTime: now}, now)
	ts.HvacStatus, ts.HvacStatusSince, ts.Mode = "HEATING", now.Add(-time.Hour), "HEAT"
	ts.HeatSetpoint, ts.CoolSetpoint = 21, 24
	ts.Connectivity, ts.OnlineSince = spienvironment.ConnectivityOnline, now.Add(-48*time.Hour)

	live := ts.Live()

	if !live.HasHvac || live.HvacStatus != "HEATING" || !live.HvacStatusSince.Equal(now.Add(-time.Hour)) ||
		!live.HasHeatSetpoint || live.HeatSetpoint != 21 || live.HasCoolSetpoint ||
		live.Connectivity != spienvironment.ConnectivityOnline || !live.ConnectivitySince.Equal(now.Add(-48*time.Hour)) {
		t.Errorf("%+v", live)
	}

	// A setpoint of zero was never reported, and the mode that uses both has both.
	ts.Mode, ts.HeatSetpoint = "HEATCOOL", 0
	ts.Connectivity, ts.OfflineSince = spienvironment.ConnectivityOffline, now.Add(-time.Minute)

	live = ts.Live()

	if live.HasHeatSetpoint || !live.HasCoolSetpoint || live.CoolSetpoint != 24 || !live.ConnectivitySince.Equal(now.Add(-time.Minute)) {
		t.Errorf("%+v", live)
	}
}
