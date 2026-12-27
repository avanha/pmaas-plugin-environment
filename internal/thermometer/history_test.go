package thermometer

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/entities"
	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

// pluginLoop stands in for the plugin goroutine: what is enqueued runs one at a time, in order.
type pluginLoop struct {
	queue chan func()
	wg    sync.WaitGroup
}

func newPluginLoop(t *testing.T) *pluginLoop {
	t.Helper()
	l := &pluginLoop{queue: make(chan func(), 1000)}
	l.wg.Add(1)

	go func() {
		defer l.wg.Done()

		for f := range l.queue {
			f()
		}
	}()

	t.Cleanup(func() {
		close(l.queue)
		l.wg.Wait()
	})

	return l
}

func (l *pluginLoop) enqueue(f func()) error {
	l.queue <- f

	return nil
}

// run runs f on the loop and waits for it.
func (l *pluginLoop) run(f func()) {
	done := make(chan struct{})
	l.queue <- func() {
		defer close(done)
		f()
	}
	<-done
}

// waitLive waits until the entity's history says it is live, which is when the held updates have been applied.
func (l *pluginLoop) waitLive(t *testing.T, h func() *entityHistory) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)

	for time.Now().Before(deadline) {
		live := false
		l.run(func() { live = h().live })

		if live {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("the entity did not go live")
}

// fakeRepo answers Samples and Transitions; any other call panics, which would be a surprise.
type fakeRepo struct {
	tracking.TrackableHistoryRepo
	mutex       sync.Mutex
	samples     []tracking.DataSample
	samplesErr  error
	transitions map[string][]tracking.Transition
	// release, if set, is waited on before Samples answers.
	release chan struct{}

	samplesFrom   time.Time
	markedRestore bool
	calls         int
}

func (r *fakeRepo) Samples(ctx context.Context, from time.Time, to time.Time, limit int) tracking.ResultOrError[[]tracking.DataSample] {
	if r.release != nil {
		<-r.release
	}

	r.mutex.Lock()
	defer r.mutex.Unlock()

	r.calls++
	r.samplesFrom = from
	r.markedRestore = tracking.IsRestore(ctx)

	return tracking.ResultOrError[[]tracking.DataSample]{Result: r.samples, Error: r.samplesErr}
}

func (r *fakeRepo) Transitions(ctx context.Context, query tracking.TransitionsQuery) tracking.ResultOrError[tracking.Transitions] {
	return tracking.ResultOrError[tracking.Transitions]{Result: tracking.Transitions{Items: r.transitions[query.Field]}}
}

var quiet = slog.New(slog.DiscardHandler)

// today is local midnight; the rows of the tests are hours after it.
func today() time.Time { return startOfDay(time.Now()) }

func hour(h float64) time.Time { return today().Add(time.Duration(h * float64(time.Hour))) }

func wirelessRow(at time.Time, temperature float32, humidity *float32, battery int32) tracking.DataSample {
	row := data.WirelessThermometerData{Temperature: temperature, BatteryLevel: battery, RSSI: -60, LastUpdateTime: at}

	if humidity != nil {
		row.HasHumidity = true
		row.Humidity = *humidity
	}

	return tracking.DataSample{LastUpdateTime: at, Data: row}
}

func wirelessUpdate(temperature float32, at time.Time) spienvironment.WirelessThermometer {
	return spienvironment.WirelessThermometer{
		Name:       "Garage",
		SensorData: spienvironment.SensorData{HasData: true, Temperature: temperature, LastUpdateTime: at},
	}
}

func newWireless() *WirelessThermometer {
	return CreateWirelessThermometer(1, "target", "Garage", entities.WirelessThermometerType,
		tracking.Config{TrackingMode: tracking.ModePoll})
}

// recorder collects the events an entity publishes.
type recorder struct {
	mutex  sync.Mutex
	events []any
}

func (r *recorder) publish(_ string, event any) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.events = append(r.events, event)
}

func (r *recorder) count() int {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	return len(r.events)
}

func shortWait(t *testing.T, d time.Duration) {
	t.Helper()
	saved := loadWaitTimeout
	loadWaitTimeout = d
	t.Cleanup(func() { loadWaitTimeout = saved })
}

func TestRestore_ReplayingTheDayRecoversTheExtremesAndWhenTheyHappened(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	humidity := float32(40)
	repo := &fakeRepo{samples: []tracking.DataSample{
		wirelessRow(hour(0.5), 10, &humidity, 80),
		wirelessRow(hour(6), 5, nil, 80),
		wirelessRow(hour(14), 22, nil, 79),
		wirelessRow(hour(15), 18, nil, 79),
	}}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return wt.history })

	loop.run(func() {
		if wt.HighTemperature != 22 || !wt.HighTemperatureTime.Equal(hour(14)) {
			t.Errorf("high should be 22 at 14:00, got %v at %v", wt.HighTemperature, wt.HighTemperatureTime)
		}

		if wt.LowTemperature != 5 || !wt.LowTemperatureTime.Equal(hour(6)) {
			t.Errorf("low should be 5 at 6:00, got %v at %v", wt.LowTemperature, wt.LowTemperatureTime)
		}

		if wt.HighHumidity != 40 || !wt.HighHumidityTime.Equal(hour(0.5)) {
			t.Errorf("the humidity extreme comes from the one row that has humidity: %v at %v", wt.HighHumidity, wt.HighHumidityTime)
		}

		if wt.SensorData.Temperature != 18 || !wt.SensorData.LastUpdateTime.Equal(hour(15)) {
			t.Errorf("the current reading is the last stored one, with its time: %+v", wt.SensorData)
		}

		if wt.BatteryData.Level != 79 || wt.RSSIData.RSSI != -60 {
			t.Errorf("battery and signal come from the last row: %+v %+v", wt.BatteryData, wt.RSSIData)
		}
	})

	if !repo.markedRestore {
		t.Error("the read must be marked as a restore")
	}

	if !repo.samplesFrom.Equal(today()) {
		t.Errorf("the day's rows are read from local midnight %v, got %v", today(), repo.samplesFrom)
	}
}

func TestRestore_ARestoredReadingIsNotWrittenAgainUntilALiveOneArrives(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	repo := &fakeRepo{samples: []tracking.DataSample{wirelessRow(hour(1), 12, nil, 0)}}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return wt.history })

	loop.run(func() {
		if got := wt.Data(); !got.LastUpdateTime.IsZero() {
			t.Errorf("a restored reading has been stored, so the poll must skip it, got %v", got.LastUpdateTime)
		}

		if wt.SensorData.LastUpdateTime.IsZero() {
			t.Error("but it is still shown, with its own time")
		}

		_ = wt.ProcessNewState(wirelessUpdate(12.5, time.Now()), (&recorder{}).publish)

		if wt.Data().LastUpdateTime.IsZero() {
			t.Error("a live reading is written")
		}
	})
}

func TestRestore_UpdatesReceivedBeforeTheRestoreAreHeldAndAppliedInOrderAfterIt(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	repo := &fakeRepo{release: make(chan struct{}), samples: []tracking.DataSample{
		wirelessRow(hour(1), 30, nil, 0),
		wirelessRow(hour(2), 10, nil, 0),
	}}
	events := &recorder{}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })

	loop.run(func() {
		_ = wt.ProcessNewState(wirelessUpdate(11, time.Now()), events.publish)
		_ = wt.ProcessNewState(wirelessUpdate(12, time.Now()), events.publish)

		if wt.SensorData.HasData || events.count() != 0 {
			t.Error("updates must be held while the restore is awaited, with nothing applied or announced")
		}
	})

	close(repo.release)
	loop.waitLive(t, func() *entityHistory { return wt.history })

	loop.run(func() {
		if wt.SensorData.Temperature != 12 {
			t.Errorf("the newest held update must win, got %v", wt.SensorData.Temperature)
		}

		if wt.HighTemperature != 30 {
			t.Errorf("the extremes come from the restore and the held updates on top, got high %v", wt.HighTemperature)
		}
	})

	// 10 -> 11 and 11 -> 12 changed the temperature, each is announced, oldest first.
	if events.count() != 2 {
		t.Fatalf("expected the two held updates to be announced, got %d events", events.count())
	}

	first := events.events[0].(spienvironment.TemperatureChangeEvent)

	if first.OldValue != 10 || first.NewValue != 11 {
		t.Errorf("the held updates apply on top of the restored state: %+v", first)
	}
}

func TestRestore_AnEntityThatDoesNotExpectHistoryAppliesUpdatesAtOnce(t *testing.T) {
	wt := newWireless()
	events := &recorder{}

	if err := wt.SetHistoryRepo(&fakeRepo{}); err != nil {
		t.Fatal(err)
	}

	_ = wt.ProcessNewState(wirelessUpdate(11, time.Now()), events.publish)

	if wt.SensorData.Temperature != 11 {
		t.Error("an entity that does not expect history must not hold its updates")
	}
}

func TestRestore_WithNoRepoTheHeldUpdatesAreAppliedAfterTheTimeout(t *testing.T) {
	shortWait(t, 50*time.Millisecond)
	loop := newPluginLoop(t)
	wt := newWireless()

	loop.run(func() {
		wt.ExpectHistory(quiet, loop.enqueue)
		_ = wt.ProcessNewState(wirelessUpdate(11, time.Now()), (&recorder{}).publish)

		if wt.SensorData.HasData {
			t.Error("the update must be held")
		}
	})

	loop.waitLive(t, func() *entityHistory { return wt.history })
	loop.run(func() {
		if wt.SensorData.Temperature != 11 {
			t.Errorf("the held update must be applied when the wait ends, got %+v", wt.SensorData)
		}
	})
}

func TestRestore_AProviderThatDeclinesEndsTheHoldAtOnce(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	started := time.Now()

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(nil) })
	loop.waitLive(t, func() *entityHistory { return wt.history })

	if time.Since(started) > 2*time.Second {
		t.Error("a decline must not wait for the timeout")
	}
}

func TestRestore_FailureAndNoDataBothGoLiveAtOnce(t *testing.T) {
	for name, repo := range map[string]*fakeRepo{
		"failure": {samplesErr: errors.New("database is down")},
		"no data": {},
	} {
		loop := newPluginLoop(t)
		wt := newWireless()
		started := time.Now()

		loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
		loop.run(func() { _ = wt.SetHistoryRepo(repo) })
		loop.waitLive(t, func() *entityHistory { return wt.history })

		if time.Since(started) > 2*time.Second {
			t.Errorf("%s: must not wait for the timeout", name)
		}

		loop.run(func() {
			if wt.SensorData.HasData {
				t.Errorf("%s: nothing was restored", name)
			}
		})
	}
}

func TestRestore_ARestoreThatArrivesAfterTheTimeoutIsDiscarded(t *testing.T) {
	shortWait(t, 50*time.Millisecond)
	loop := newPluginLoop(t)
	wt := newWireless()
	repo := &fakeRepo{release: make(chan struct{}), samples: []tracking.DataSample{wirelessRow(hour(1), 99, nil, 0)}}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return wt.history })
	loop.run(func() { _ = wt.ProcessNewState(wirelessUpdate(11, time.Now()), (&recorder{}).publish) })

	close(repo.release)
	time.Sleep(100 * time.Millisecond)

	loop.run(func() {
		if wt.SensorData.Temperature != 11 || wt.HighTemperature == 99 {
			t.Errorf("a restore that came too late must not overwrite live state: %+v high %v", wt.SensorData, wt.HighTemperature)
		}
	})
}

func TestRestore_AnEntityWhoseRegistrationFailedStopsWaiting(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(wt.StopExpectingHistory)
	loop.waitLive(t, func() *entityHistory { return wt.history })
}

func TestRestore_ASecondRepoDoesNotRestoreAgain(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	repo := &fakeRepo{samples: []tracking.DataSample{wirelessRow(hour(1), 12, nil, 0)}}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return wt.history })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	time.Sleep(50 * time.Millisecond)

	repo.mutex.Lock()
	defer repo.mutex.Unlock()

	if repo.calls != 1 {
		t.Errorf("live state is newer than the database, so the history is read once, got %d reads", repo.calls)
	}
}

func TestRestore_ARowOfAnotherTypeIsAnErrorAndTheEntityGoesLive(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	repo := &fakeRepo{samples: []tracking.DataSample{{LastUpdateTime: hour(1), Data: data.ThermostatData{}}}}

	loop.run(func() { wt.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return wt.history })
}

// The thermostat.

func thermostatRow(at time.Time, status string, since time.Time) tracking.DataSample {
	return tracking.DataSample{LastUpdateTime: at, Data: data.ThermostatData{
		Temperature: 20, HvacStatus: status, Mode: "HEAT", EcoMode: "OFF", HeatSetpoint: 21, CoolSetpoint: 0,
		Connectivity: spienvironment.ConnectivityOnline, HvacStatusSince: since, LastUpdateTime: at,
	}}
}

func thermostatUpdate(status string) spienvironment.Thermostat {
	return spienvironment.Thermostat{
		Name: "Hall", HvacStatus: status, Mode: "HEAT",
		SensorData: spienvironment.SensorData{HasData: true, Temperature: 20, LastUpdateTime: time.Now()},
	}
}

func newThermostat() *Thermostat {
	return CreateThermostat(2, "target", "Hall", entities.ThermostatType, tracking.Config{TrackingMode: tracking.ModePoll})
}

func restoreThermostat(t *testing.T, repo *fakeRepo) (*Thermostat, *pluginLoop) {
	t.Helper()
	loop := newPluginLoop(t)
	th := newThermostat()

	loop.run(func() { th.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = th.SetHistoryRepo(repo) })
	loop.waitLive(t, func() *entityHistory { return th.history })

	return th, loop
}

func TestThermostatRestore_RestoresTheStateAndTheStoredStatusTime(t *testing.T) {
	storedSince := hour(5.25)
	th, loop := restoreThermostat(t, &fakeRepo{samples: []tracking.DataSample{
		thermostatRow(hour(5), "OFF", time.Time{}),
		thermostatRow(hour(5.5), "HEATING", storedSince),
	}})

	loop.run(func() {
		if th.HvacStatus != "HEATING" || th.Mode != "HEAT" || th.HeatSetpoint != 21 ||
			th.Connectivity != spienvironment.ConnectivityOnline {
			t.Errorf("the state of the last row is restored: %+v", th)
		}

		if !th.HvacStatusSince.Equal(storedSince) {
			t.Errorf("the stored time of the change is used, not the poll time: %v", th.HvacStatusSince)
		}

		if !th.Data().LastUpdateTime.IsZero() {
			t.Error("a restored reading is not written again")
		}
	})
}

func TestThermostatRestore_WithoutAStoredTimeTheStatusStartsAtTheRowWhereItFirstAppeared(t *testing.T) {
	th, loop := restoreThermostat(t, &fakeRepo{samples: []tracking.DataSample{
		thermostatRow(hour(5), "OFF", time.Time{}),
		thermostatRow(hour(6), "OFF", time.Time{}),
		thermostatRow(hour(7), "HEATING", time.Time{}),
		thermostatRow(hour(8), "HEATING", time.Time{}),
	}})

	loop.run(func() {
		if !th.HvacStatusSince.Equal(hour(7)) {
			t.Errorf("heating began at the 7:00 row, got %v", th.HvacStatusSince)
		}
	})
}

func TestThermostatRestore_AStatusThatLastsAllDayTakesItsStartFromTheStatusHistory(t *testing.T) {
	began := today().Add(-30 * time.Hour)
	th, loop := restoreThermostat(t, &fakeRepo{
		samples: []tracking.DataSample{
			thermostatRow(hour(1), "OFF", time.Time{}),
			thermostatRow(hour(2), "OFF", time.Time{}),
		},
		transitions: map[string][]tracking.Transition{"HvacStatus": {{Time: began.Add(-10 * time.Hour), Value: "HEATING"}, {Time: began, Value: "OFF"}}},
	})

	loop.run(func() {
		if !th.HvacStatusSince.Equal(began) {
			t.Errorf("the last transition of the status is when it began, got %v", th.HvacStatusSince)
		}
	})
}

func TestThermostatRestore_WithNoHistoryOfTheStatusItsStartIsUnknown(t *testing.T) {
	th, loop := restoreThermostat(t, &fakeRepo{samples: []tracking.DataSample{thermostatRow(hour(1), "OFF", time.Time{})}})

	loop.run(func() {
		if !th.HvacStatusSince.IsZero() {
			t.Errorf("unknown, not made up: %v", th.HvacStatusSince)
		}

		// The same status again is not a change, so it stays unknown.
		_ = th.ProcessNewState(thermostatUpdate("OFF"), (&recorder{}).publish)

		if !th.HvacStatusSince.IsZero() {
			t.Error("an unchanged status must not stamp a time")
		}
	})
}

func TestThermostat_AStatusChangeStampsTheTimeItWasSeenAndTheFirstStatusDoesNot(t *testing.T) {
	th := newThermostat()
	first := time.Now().Add(-time.Hour)
	events := &recorder{}

	if err := th.processNewState(thermostatUpdate("OFF"), first, events.publish); err != nil {
		t.Fatal(err)
	}

	if !th.HvacStatusSince.IsZero() {
		t.Errorf("the first status seen has no known start, got %v", th.HvacStatusSince)
	}

	changed := first.Add(30 * time.Minute)

	if err := th.processNewState(thermostatUpdate("HEATING"), changed, events.publish); err != nil {
		t.Fatal(err)
	}

	if !th.HvacStatusSince.Equal(changed) {
		t.Errorf("the change is stamped with when it was seen, got %v", th.HvacStatusSince)
	}

	if err := th.processNewState(thermostatUpdate("HEATING"), changed.Add(time.Minute), events.publish); err != nil {
		t.Fatal(err)
	}

	if !th.HvacStatusSince.Equal(changed) {
		t.Error("an unchanged status keeps its time")
	}

	if th.Data().Data.(data.ThermostatData).HvacStatusSince != changed {
		t.Error("the time is part of what is tracked")
	}
}

func TestThermostatRestore_ARestoredStatusThatIsStillCurrentKeepsItsTimeAndAChangeReplacesIt(t *testing.T) {
	storedSince := hour(5)
	th, loop := restoreThermostat(t, &fakeRepo{samples: []tracking.DataSample{thermostatRow(hour(6), "HEATING", storedSince)}})

	loop.run(func() {
		_ = th.ProcessNewState(thermostatUpdate("HEATING"), (&recorder{}).publish)

		if !th.HvacStatusSince.Equal(storedSince) {
			t.Errorf("still heating, so still since the stored time: %v", th.HvacStatusSince)
		}

		_ = th.ProcessNewState(thermostatUpdate("OFF"), (&recorder{}).publish)

		if th.HvacStatusSince.Equal(storedSince) || th.HvacStatusSince.IsZero() {
			t.Errorf("a change stamps a new time, got %v", th.HvacStatusSince)
		}
	})
}

func TestThermostat_EveryUpdateIsCountedAndTheCountIsTracked(t *testing.T) {
	th := newThermostat()
	events := &recorder{}

	for i := range 3 {
		if err := th.processNewState(thermostatUpdate("OFF"), time.Now().Add(time.Duration(i)*time.Second), events.publish); err != nil {
			t.Fatal(err)
		}
	}

	if th.UpdateCount != 3 {
		t.Errorf("each update counts, changed or not, got %d", th.UpdateCount)
	}

	if got := th.Data().Data.(data.ThermostatData).UpdateCount; got != 3 {
		t.Errorf("the count is tracked with the row, got %d", got)
	}

	if err := th.processNewState("not a thermostat", time.Now(), events.publish); err == nil || th.UpdateCount != 3 {
		t.Error("an update that is refused is not counted")
	}
}

func TestThermostatRestore_HeldUpdatesAreCountedWhenAppliedAndTheCountIsNotRestored(t *testing.T) {
	loop := newPluginLoop(t)
	th := newThermostat()
	stored := thermostatRow(hour(5), "OFF", time.Time{})
	row := stored.Data.(data.ThermostatData)
	row.UpdateCount = 500
	stored.Data = row
	repo := &fakeRepo{release: make(chan struct{}), samples: []tracking.DataSample{stored}}

	loop.run(func() { th.ExpectHistory(quiet, loop.enqueue) })
	loop.run(func() { _ = th.SetHistoryRepo(repo) })
	loop.run(func() {
		_ = th.ProcessNewState(thermostatUpdate("OFF"), (&recorder{}).publish)
		_ = th.ProcessNewState(thermostatUpdate("HEATING"), (&recorder{}).publish)

		if th.UpdateCount != 0 {
			t.Error("a held update is not applied, so not counted yet")
		}
	})

	close(repo.release)
	loop.waitLive(t, func() *entityHistory { return th.history })

	loop.run(func() {
		if th.UpdateCount != 2 {
			t.Errorf("the count starts again at every restart: the 500 stored must not come back, got %d", th.UpdateCount)
		}
	})
}

// countingSignal counts the signals an entity sends.
type countingSignal struct {
	mutex sync.Mutex
	count int
}

func (c *countingSignal) Signal() {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.count++
}

func (c *countingSignal) value() int {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.count
}

func TestChangeSignal_AnEntitySignalsAfterApplyingAnUpdateAndOnlyWhenThereIsASignal(t *testing.T) {
	th := newThermostat()
	signal := &countingSignal{}
	events := &recorder{}

	// No signal handed over yet: nothing to call, and nothing breaks.
	if err := th.processNewState(thermostatUpdate("OFF"), time.Now(), events.publish); err != nil {
		t.Fatal(err)
	}

	_ = th.SetChangeSignal(signal)
	_ = th.processNewState(thermostatUpdate("HEATING"), time.Now(), events.publish)
	_ = th.processNewState(thermostatUpdate("HEATING"), time.Now(), events.publish)

	if signal.value() != 2 {
		t.Errorf("every applied update is signaled, changed or not, got %d", signal.value())
	}

	if err := th.processNewState("not a thermostat", time.Now(), events.publish); err == nil || signal.value() != 2 {
		t.Error("an update that is refused is not signaled")
	}

	_ = th.SetChangeSignal(nil)
	_ = th.processNewState(thermostatUpdate("OFF"), time.Now(), events.publish)

	if signal.value() != 2 {
		t.Error("nothing is signaled once the signal has been taken away")
	}
}

func TestChangeSignal_ARestoreDoesNotSignalAndHeldUpdatesSignalWhenTheyAreApplied(t *testing.T) {
	loop := newPluginLoop(t)
	wt := newWireless()
	signal := &countingSignal{}
	repo := &fakeRepo{release: make(chan struct{}), samples: []tracking.DataSample{wirelessRow(hour(1), 12, nil, 0)}}

	loop.run(func() {
		_ = wt.SetChangeSignal(signal)
		wt.ExpectHistory(quiet, loop.enqueue)
	})
	loop.run(func() { _ = wt.SetHistoryRepo(repo) })
	loop.run(func() { _ = wt.ProcessNewState(wirelessUpdate(13, time.Now()), (&recorder{}).publish) })

	if signal.value() != 0 {
		t.Fatal("an update held for the restore is not signaled: the entity has nothing current to be sampled")
	}

	close(repo.release)
	loop.waitLive(t, func() *entityHistory { return wt.history })

	if signal.value() != 1 {
		t.Errorf("the held update is signaled when it is applied, and the restore itself is not, got %d", signal.value())
	}
}

func TestChangeSignal_ClosingTheEntityDropsTheSignal(t *testing.T) {
	th := newThermostat()
	signal := &countingSignal{}
	_ = th.SetChangeSignal(signal)

	th.CloseStubIfPresent()
	_ = th.processNewState(thermostatUpdate("OFF"), time.Now(), (&recorder{}).publish)

	if signal.value() != 0 {
		t.Error("a closed entity must not signal")
	}
}
