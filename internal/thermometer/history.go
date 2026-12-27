package thermometer

import (
	"context"
	"errors"
	"log/slog"
	"time"

	spienvironment "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/tracking"
)

const (
	// LoadWaitTimeout is how long an entity that expects its history holds the updates it receives, measured from when it
	// is registered, waiting for the history repo to arrive and the restore to finish. After it the entity goes live
	// without a restore, and a restore that arrives later is discarded.
	LoadWaitTimeout = 10 * time.Second
	// RestoreTimeout bounds the reading of the history for one entity.
	RestoreTimeout = 8 * time.Second
	// maxHeldUpdates bounds the updates held while a restore is awaited. The oldest are dropped first: only the newest
	// state of an entity matters in the end, and the hold lasts seconds.
	maxHeldUpdates = 1000
	// markerLookback is how far back a restore searches the history of a field for the last time it changed.
	markerLookback = 30 * 24 * time.Hour
)

// loadWaitTimeout is LoadWaitTimeout, a variable so tests can shorten it.
var loadWaitTimeout = LoadWaitTimeout

// historyHooks is what an entity kind supplies to the restore.
type historyHooks struct {
	// read reads what the entity needs to be restored. It runs off the plugin goroutine, with a context marked as a
	// restore, and returns the function that applies what it read, which runs on the plugin goroutine. It returns
	// tracking.ErrNoData when there is nothing to restore from.
	read func(ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) (apply func(), err error)
	// process handles one update of the entity's state that was received at the given time.
	process func(state any, at time.Time, publish func(string, any)) error
}

type heldUpdate struct {
	state   any
	at      time.Time
	publish func(string, any)
}

// entityHistory is an entity's restore from history, and the hold of live updates until it has finished. The entity
// tells it nothing it does not need: a restore, when it is expected, always comes before live tracking, so the updates
// received meanwhile are held, and applied in order on top of the restored state. See spec 3.9 of the entity history
// design.
type entityHistory struct {
	log         *slog.Logger
	id          string
	enqueue     func(func()) error
	hooks       historyHooks
	coordinator tracking.RestoreCoordinator
	ctx         context.Context
	cancel      context.CancelFunc

	// live and held belong to the plugin goroutine.
	live bool
	held []heldUpdate
}

// expectHistory is called, on the plugin goroutine, when the entity is registered, if the server has a history provider
// and the entity is tracked. Updates are then held until the history has been restored, the provider says there is
// none, or the time to wait runs out.
func (t *Thermometer) expectHistory(log *slog.Logger, enqueue func(func()) error, hooks historyHooks) {
	ctx, cancel := context.WithCancel(context.Background())
	h := &entityHistory{log: log, id: t.Id, enqueue: enqueue, hooks: hooks, ctx: ctx, cancel: cancel}
	h.coordinator.Expect()
	t.history = h

	timeout := loadWaitTimeout

	go func() {
		// Ends when the restore does, however it ends, or when the time runs out.
		h.coordinator.StartLive(timeout)

		if err := h.enqueue(h.goLive); err != nil {
			h.log.Debug("unable to resume live tracking, the plugin is stopping", "id", h.id, "error", err)
		}
	}()
}

// HistoryRepo is the entity's history repo, or nil if it has none (it is not tracked, the history provider is absent, or it has
// not arrived yet). It belongs to the plugin goroutine to ask, but what it returns is safe to use from any goroutine.
func (t *Thermometer) HistoryRepo() tracking.TrackableHistoryRepo {
	return t.historyRepo
}

// StopExpectingHistory is for an entity whose registration failed: nothing will ever hand it a repo, so it does not
// wait for one.
func (t *Thermometer) StopExpectingHistory() {
	t.history.close()
}

// SetHistoryRepo is called on the plugin goroutine when the history repo arrives or is taken away. The first repo starts a
// restore of the entity's state, unless live tracking has already begun.
func (t *Thermometer) SetHistoryRepo(historyRepo tracking.TrackableHistoryRepo) error {
	// Kept for the entity's page, which reads its history through it, whether or not the entity restores from it.
	t.historyRepo = historyRepo

	if t.history == nil {
		return nil
	}

	t.history.setRepo(historyRepo)

	return nil
}

func (h *entityHistory) setRepo(historyRepo tracking.TrackableHistoryRepo) {
	if historyRepo == nil {
		h.coordinator.Cancel()
		return
	}

	gate, ok := h.coordinator.Begin()

	if !ok {
		h.log.Debug("not restoring state from history", "id", h.id)
		return
	}

	go h.load(historyRepo, gate)
}

func (h *entityHistory) load(historyRepo tracking.TrackableHistoryRepo, gate *tracking.RestoreGate) {
	// Marked as a restore, so that the history provider limits how many run at once.
	ctx, cancel := context.WithTimeout(tracking.WithRestore(h.ctx), RestoreTimeout)
	defer cancel()

	apply, err := h.hooks.read(ctx, historyRepo, time.Now())

	if err != nil {
		if errors.Is(err, tracking.ErrNoData) {
			h.log.Info("no history to restore from", "id", h.id)
		} else {
			h.log.Warn("unable to restore state from history", "id", h.id, "error", err)
		}

		gate.Open()
		return
	}

	err = h.enqueue(func() {
		defer gate.Open()

		if h.coordinator.Abandoned() {
			h.log.Warn("discarding state restored too late", "id", h.id)
			return
		}

		apply()
		h.log.Info("restored state from history", "id", h.id)
	})

	if err != nil {
		h.log.Error("unable to apply restored state", "id", h.id, "error", err)
		gate.Open()
	}
}

// hold keeps an update for after the restore, and reports whether it did. It is false once the entity is live, and for an
// entity that does not expect history, which has no entityHistory. It must be called on the plugin goroutine.
func (h *entityHistory) hold(state any, at time.Time, publish func(string, any)) bool {
	if h == nil || h.live {
		return false
	}

	if len(h.held) >= maxHeldUpdates {
		h.held = h.held[1:]
	}

	h.held = append(h.held, heldUpdate{state: state, at: at, publish: publish})

	return true
}

// goLive ends the hold, and applies the held updates in the order they were received. It runs on the plugin goroutine.
func (h *entityHistory) goLive() {
	if h.live {
		return
	}

	h.live = true
	held := h.held
	h.held = nil

	for _, update := range held {
		if err := h.hooks.process(update.state, update.at, update.publish); err != nil {
			h.log.Error("unable to apply a held update", "id", h.id, "error", err)
		}
	}
}

// close ends the entity's use of history: a restore under way is canceled, and nothing is waited for. It is safe to call
// on an entity that has none.
func (h *entityHistory) close() {
	if h == nil {
		return
	}

	h.cancel()
	h.coordinator.Cancel()
}

// startOfDay is local midnight of the day of t.
func startOfDay(t time.Time) time.Time {
	year, month, day := t.Date()

	return time.Date(year, month, day, 0, 0, 0, 0, t.Location())
}

// sensorSample is a stored reading, as replayed into an entity.
type sensorSample struct {
	at      time.Time
	reading spienvironment.SensorData
}

// replaySensorData applies stored readings, oldest first, as live readings are, so that the day's extremes and the times
// they happened come out as if the process had been running all day. Events are not published: nothing changed, the
// process only learned of it.
func (t *Thermometer) replaySensorData(samples []sensorSample, location *time.Location) {
	for _, sample := range samples {
		at := sample.at.In(location)
		sample.reading.LastUpdateTime = at
		t.applySensorData(sample.reading, at)
	}

	// The restored reading is the last stored one, with the time it really had. It is shown, but not written again: see
	// reportedUpdateTime.
	t.restoredReading = len(samples) > 0
}

// reportedUpdateTime is the update time of the sample the entity gives the tracker. A restored reading has been stored
// already, and a sensor that has gone quiet would have it written again at every poll, so it has none until a live
// reading arrives.
func (t *Thermometer) reportedUpdateTime() time.Time {
	if t.restoredReading {
		return time.Time{}
	}

	return t.SensorData.LastUpdateTime
}

// readDay reads the samples stored since local midnight of the day of now, oldest first, with the fields that are stored
// only when they change carried forward. A thermometer polls every 5 minutes, so that is a few hundred rows.
func readDay(ctx context.Context, repo tracking.TrackableHistoryRepo, now time.Time) ([]tracking.DataSample, error) {
	result := repo.Samples(ctx, startOfDay(now), now, 0)

	if result.Error != nil {
		return nil, result.Error
	}

	if len(result.Result) == 0 {
		return nil, tracking.ErrNoData
	}

	return result.Result, nil
}

// SetChangeSignal is called on the plugin goroutine when the history provider takes on an entity that is tracked by push,
// and may be called with nil when it lets it go.
func (t *Thermometer) SetChangeSignal(changeSignal tracking.ChangeSignal) error {
	t.changeSignal = changeSignal

	return nil
}

// signalChange tells the history provider that the data tracked for the entity changed, so that it is sampled. It is
// called after an update has been applied, so never while updates are held for a restore, and it never blocks.
func (t *Thermometer) signalChange() {
	if t.changeSignal != nil {
		t.changeSignal.Signal()
	}
}
