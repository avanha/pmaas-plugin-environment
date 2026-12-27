package thermometer

import (
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/internal/wrapper"
	"github.com/avanha/pmaas-spi"
	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

func CreateThermometer(trackingConfig tracking.Config) *Thermometer {
	return &Thermometer{
		trackingConfig: trackingConfig,
	}
}

type Thermometer struct {
	wrapper.WrappedEntity
	spienvironment.SensorData
	HighTemperature     float32
	HighTemperatureTime time.Time
	LowTemperature      float32
	LowTemperatureTime  time.Time
	HighHumidity        float32
	HighHumidityTime    time.Time
	LowHumidity         float32
	LowHumidityTime     time.Time
	// extremesDate is the calendar day the High/Low values above belong to; they're reset when a
	// reading arrives on a different day.
	extremesDate   time.Time
	trackingConfig tracking.Config
	// history is the entity's restore from history, nil for an entity that does not expect any.
	history *entityHistory
	// changeSignal is how the entity tells the history provider that its tracked data changed, when it is tracked by push.
	// It is set and used on the plugin goroutine, and nil until the provider hands one over.
	changeSignal tracking.ChangeSignal
	// historyRepo is how the entity reads its own history, nil until the history provider hands one over.
	historyRepo tracking.TrackableHistoryRepo
	// HasDetailPage is whether the entity has a page of its own (see spi.EntityRoutePrefix) for its card to link to: a local entity
	// has one, a copy mirrored from another node does not.
	HasDetailPage bool
	// restoredReading is true while the reading is the one restored from history, which has been stored already.
	restoredReading bool
}

const (
	extremeLowSentinel  = 1000
	extremeHighSentinel = -1000
)

// DetailPath is the path of the entity's page, or "" if it has none.
func (t *Thermometer) DetailPath() string {
	if !t.HasDetailPage || t.PmaasEntityId == "" {
		return ""
	}

	return spi.EntityPath(t.PmaasEntityId)
}

func sameCalendarDay(a, b time.Time) bool {
	aYear, aMonth, aDay := a.Date()
	bYear, bMonth, bDay := b.Date()

	return aYear == bYear && aMonth == bMonth && aDay == bDay
}

// applySensorData folds a newly received reading into the entity and reports whether the
// temperature and humidity values actually changed. now is when the reading was received; it
// drives the daily extremes. Unlike the old per-change handling:
//   - LastUpdateTime advances on every reading, so a steady value isn't mistaken for a dead
//     sensor. It uses the producer's own timestamp when it supplied a plausible one, and now
//     otherwise.
//   - The very first reading always counts as a change, so a legitimate 0 degrees / 0% isn't
//     swallowed by the zero-value initial state.
//   - The high/low extremes reset when the calendar day changes (full date, not day-of-month),
//     and are checked on every reading rather than only when a value changes.
//
// An incoming reading without HasData (the producer hasn't heard from its device yet) is ignored,
// rather than being recorded as a real 0 degrees / 0%.
func (t *Thermometer) applySensorData(incoming spienvironment.SensorData, now time.Time) (temperatureUpdated, humidityUpdated bool) {
	t.SensorData.HasHumidity = incoming.HasHumidity

	if incoming.IsEmpty() {
		return false, false
	}

	firstReading := t.SensorData.IsEmpty()

	if !sameCalendarDay(t.extremesDate, now) {
		t.HighTemperature = extremeHighSentinel
		t.LowTemperature = extremeLowSentinel
		t.HighHumidity = extremeHighSentinel
		t.LowHumidity = extremeLowSentinel
		t.HighTemperatureTime = time.Time{}
		t.LowTemperatureTime = time.Time{}
		t.HighHumidityTime = time.Time{}
		t.LowHumidityTime = time.Time{}
		t.extremesDate = now
	}

	readingTime := incoming.LastUpdateTime

	if readingTime.IsZero() || readingTime.After(now) {
		readingTime = now
	}

	temperatureUpdated = firstReading || t.SensorData.Temperature != incoming.Temperature
	humidityUpdated = incoming.HasHumidity && (firstReading || t.SensorData.Humidity != incoming.Humidity)

	t.restoredReading = false
	t.SensorData.HasData = true
	t.SensorData.Temperature = incoming.Temperature
	t.SensorData.Humidity = incoming.Humidity
	t.SensorData.LastUpdateTime = readingTime

	if incoming.Temperature > t.HighTemperature {
		t.HighTemperature = incoming.Temperature
		t.HighTemperatureTime = now
	}

	if incoming.Temperature < t.LowTemperature {
		t.LowTemperature = incoming.Temperature
		t.LowTemperatureTime = now
	}

	if incoming.HasHumidity {
		if incoming.Humidity > t.HighHumidity {
			t.HighHumidity = incoming.Humidity
			t.HighHumidityTime = now
		}

		if incoming.Humidity < t.LowHumidity {
			t.LowHumidity = incoming.Humidity
			t.LowHumidityTime = now
		}
	}

	return temperatureUpdated, humidityUpdated
}

func (t *Thermometer) TrackingConfig() tracking.Config {
	return t.trackingConfig
}

func (t *Thermometer) Data() tracking.DataSample {
	return tracking.DataSample{
		LastUpdateTime: t.reportedUpdateTime(),
		Data: data.ThermometerData{
			Temperature:    t.SensorData.Temperature,
			HasHumidity:    t.SensorData.HasHumidity,
			Humidity:       t.SensorData.Humidity,
			LastUpdateTime: t.SensorData.LastUpdateTime,
		},
	}
}
