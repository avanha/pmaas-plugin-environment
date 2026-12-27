package data

import "time"

type ThermometerData struct {
	Temperature    float32 `track:"always"`
	HasHumidity    bool
	Humidity       float32   `track:"always,nullable"`
	LastUpdateTime time.Time `track:"always"`
}

// ThermometerDataRestore completes a sample read back from history: the humidity is stored as NULL when the sensor has none,
// which a plain read of the column leaves indistinguishable from 0%.
func ThermometerDataRestore(genericDataPointer *any, row map[string]any) error {
	restored := (*genericDataPointer).(ThermometerData)
	restored.HasHumidity = row["Humidity"] != nil
	*genericDataPointer = restored

	return nil
}

func ThermometerDataToInsertArgs(anyData *any) ([]any, error) {
	sd := (*anyData).(ThermometerData)
	var humidity any = nil

	if sd.HasHumidity {
		humidity = sd.Humidity
	}

	return []any{sd.Temperature, humidity, sd.LastUpdateTime}, nil
}
