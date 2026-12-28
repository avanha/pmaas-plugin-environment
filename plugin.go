package environment

import (
	"context"
	"errors"
	"fmt"
	"github.com/avanha/pmaas-spi/logging"
	"io/fs"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/avanha/pmaas-common/mailbox"
	"github.com/avanha/pmaas-common/net/discovery"
	"github.com/avanha/pmaas-plugin-environment/config"
	"github.com/avanha/pmaas-plugin-environment/data"
	"github.com/avanha/pmaas-plugin-environment/entities"
	"github.com/avanha/pmaas-plugin-environment/internal/common"
	httphandler "github.com/avanha/pmaas-plugin-environment/internal/http"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"github.com/avanha/pmaas-spi/entity"
	environmental "github.com/avanha/pmaas-spi/environment"
	"github.com/avanha/pmaas-spi/events"
	"github.com/avanha/pmaas-spi/group"
	"github.com/avanha/pmaas-spi/tracking"

	"github.com/avanha/pmaas-spi"
)

var IWirelessThermometerType = reflect.TypeFor[environmental.IWirelessThermometer]()
var IThermostatType = reflect.TypeFor[environmental.IThermostat]()

type state struct {
	container            spi.IPMAASContainer
	entities             map[string]common.IStateTracker
	entityCounter        int
	eventReceiverHandles map[string]int
	netDiscovery         *netDiscovery
	// stopped is set once Stop begins, so work already queued on the plugin goroutine (e.g. a
	// remote announcement) doesn't re-register entities after they've been torn down.
	stopped bool

	// workers are the data queries that run off the plugin goroutine (see climateDataSource), and workersCtx ends when the plugin
	// stops, to end them. Stop waits for them.
	workers     sync.WaitGroup
	workersCtx  context.Context
	stopWorkers context.CancelFunc

	// netOutbox is how the plugin goroutine talks to netDiscovery without ever waiting on it - see
	// postToNetDiscovery. Non-nil exactly when netDiscovery is.
	netOutbox *mailbox.Outbox
}

func (s *state) nextEntityId() int {
	s.entityCounter = s.entityCounter + 1
	return s.entityCounter
}

type plugin struct {
	log         *slog.Logger
	config      PluginConfig
	state       state
	httpHandler *httphandler.Handler
}

type Plugin interface {
	spi.IPMAASPlugin
}

func NewPlugin(config PluginConfig) Plugin {
	instance := &plugin{
		config: config,
		state: state{
			container:            nil,
			entities:             make(map[string]common.IStateTracker),
			entityCounter:        0,
			eventReceiverHandles: make(map[string]int),
		},
		httpHandler: httphandler.NewHandler(),
	}

	instance.state.workersCtx, instance.state.stopWorkers = context.WithCancel(context.Background())

	return instance
}

// Force implementation of spi.IPMAASPlugin
var _ spi.IPMAASPlugin = (*plugin)(nil)

func (p *plugin) ShortName() string {
	return "environment"
}

func (p *plugin) Init(container spi.IPMAASContainer) {
	p.state.container = container
	p.log = logging.For(container)
	p.httpHandler.Init(container, &entityStoreAdapter{parent: p})
	p.registerDataSources()
}

func (p *plugin) Start() {
	p.log.Info("starting")

	// Handlers first, then the scan: an entity registered between the two is seen by both, which
	// processEntity tolerates, whereas the reverse order could miss it entirely.
	p.registerEventHandlers()
	p.scanCurrentEntities()
	p.startNetDiscovery()
}

// Stop runs on the plugin goroutine, so it must not wait on anything that itself needs that
// goroutine. Net discovery does (its goroutine may be waiting to run something here), so its
// shutdown happens on a background goroutine and Stop returns the callback channel the core waits
// on, closing it once that's finished, and once the data queries that run off the plugin goroutine have ended. The plugin goroutine stays free to run whatever discovery
// still hands it (which does nothing, see state.stopped) in the meantime.
func (p *plugin) Stop() chan func() {
	p.log.Info("stopping")

	p.state.stopped = true

	// End the data queries that are running off this goroutine. The wait for them is below, off this goroutine too.
	p.state.stopWorkers()

	// Stop event delivery first so nothing new arrives while tearing down.
	p.deregisterEventHandlers()
	p.deregisterAllEntities()

	nd, netOutbox := p.state.netDiscovery, p.state.netOutbox
	p.state.netDiscovery, p.state.netOutbox = nil, nil

	callbackCh := make(chan func())

	go func() {
		defer close(callbackCh)

		// Drain what the plugin already queued for discovery before it shuts down, so the last
		// announcements go out ahead of Goodbye.
		if nd != nil {
			netOutbox.Stop()
			nd.Stop()
		}

		p.state.workers.Wait()
	}()

	return callbackCh
}

func (p *plugin) deregisterEventHandlers() {
	for name, handle := range p.state.eventReceiverHandles {
		if err := p.state.container.DeregisterEventReceiver(handle); err != nil {
			p.log.Error("unable to deregister event receiver", "name", name, "error", err)
		}
	}

	clear(p.state.eventReceiverHandles)
}

// deregisterAllEntities removes every entity this plugin registered with the container, local
// and remote-mirrored alike.
func (p *plugin) deregisterAllEntities() {
	for id := range p.state.entities {
		p.removeEntity(id)
	}
}

// startNetDiscovery brings up this plugin's netDiscovery actor per p.config.NetDiscovery, if any
// of it is enabled - a fully-disabled config is a no-op. The actual discovery protocol lives
// entirely in netDiscovery (see netdiscovery.go); this is just the plugin-side wiring: resolving
// this installation's persisted sender identity and passing *p as the remoteEntitySink.
func (p *plugin) startNetDiscovery() {
	netDiscoveryConfig := p.config.NetDiscovery
	if !netDiscoveryConfig.EnableAnnounce && !netDiscoveryConfig.EnableDiscover {
		return
	}

	instanceID, err := p.loadOrCreateSenderId()
	if err != nil {
		// Without the persisted id we can't tell "first run" from "couldn't read it", and guessing
		// would mint a new identity and overwrite the saved one, making every peer see this node
		// as brand new.
		p.log.Warn("not starting net discovery, unable to load persisted config", "error", err)
		return
	}

	nd, err := newNetDiscovery(logging.For(p.state.container, "netdiscovery"), instanceID, netDiscoveryConfig, p, p.state.container.EnqueueOnPluginGoRoutine)
	if err != nil {
		// Net discovery is an optional add-on to a plugin that's otherwise fully functional
		// without it (local entities still work), so a misconfigured/unavailable network
		// interface here shouldn't take the whole plugin down - log and continue without it.
		p.log.Error("unable to start net discovery, continuing without it", "error", err)
		return
	}

	p.state.netDiscovery = nd
	p.state.netOutbox = mailbox.NewOutbox()

	// Entities tracked before discovery came up (e.g. found by the startup scan) have already
	// had their change notifications dropped, so hand them over now. Not announced individually:
	// the first heartbeat or a peer's query will carry them.
	snapshots := p.buildEntitySnapshots()
	p.postToNetDiscovery(func(nd *netDiscovery) error { return nd.Seed(snapshots) })
}

// postToNetDiscovery runs f against netDiscovery (if running) on the plugin's netOutbox goroutine.
// The plugin goroutine must reach netDiscovery only this way: netDiscovery's goroutine blocks on
// the plugin goroutine (see netDiscovery.runOnPlugin), so a direct call from here, which blocks
// until netDiscovery's goroutine is free, could wait on it while it waits on us. Posting never
// blocks, and calls reach netDiscovery in the order posted.
func (p *plugin) postToNetDiscovery(f func(nd *netDiscovery) error) {
	nd := p.state.netDiscovery
	if nd == nil {
		return
	}

	err := p.state.netOutbox.Post(func() {
		if err := f(nd); err != nil {
			p.log.Error("netDiscovery update failed", "error", err)
		}
	})
	if err != nil {
		p.log.Debug("netDiscovery update not queued", "error", err)
	}
}

// loadOrCreateSenderId returns this installation's persisted net-discovery identity, creating
// and saving one on first use. It's deliberately separate from discovery.NewInstanceID's
// per-process randomness: reusing the same id across restarts is what lets a peer recognize
// "this is the same node I heard from before" rather than seeing what looks like a new peer,
// with a full new set of entities, every time this plugin restarts. See
// config.PersistentConfigV1.NetDiscoverySenderId for how to reset it.
//
// A missing config file is the normal first-run case and creates a new id. Any other failure to
// load (unreadable or corrupt file, unrecognized payload type) is returned as an error rather
// than treated as "no id yet", so a transient problem can never overwrite a good saved id.
func (p *plugin) loadOrCreateSenderId() (discovery.InstanceID, error) {
	persistentConfig, err := p.state.container.LoadConfig(func(typeName string) any {
		v1Type := reflect.TypeFor[config.PersistentConfigV1]()
		v1TypeName := v1Type.PkgPath() + "/" + v1Type.Name()

		if typeName == v1TypeName {
			return &config.PersistentConfigV1{}
		}

		return nil
	})

	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	if err == nil {
		if loaded, ok := persistentConfig.(*config.PersistentConfigV1); ok && loaded.NetDiscoverySenderId != "" {
			return discovery.InstanceID(loaded.NetDiscoverySenderId), nil
		}
	}

	senderId := discovery.NewInstanceID()

	err = p.state.container.SaveConfig(config.PersistentConfigV1{
		NetDiscoverySenderId: string(senderId),
	})
	if err != nil {
		p.log.Error("unable to persist new sender id", "error", err)
	}

	return senderId, nil
}

// notifyEntityChanged hands netDiscovery (if running) the current state of the locally-sourced
// entity identified by rawId, so it announces it promptly and keeps it in its heartbeats. Runs on
// the plugin goroutine, where the entity's state may be read directly.
func (p *plugin) notifyEntityChanged(rawId string) {
	if p.state.netDiscovery == nil || isRemoteEntityId(rawId) {
		return
	}

	if tracked, ok := p.state.entities[rawId]; ok {
		snapshot := entitySnapshotFor(rawId, tracked)
		p.postToNetDiscovery(func(nd *netDiscovery) error { return nd.EntityChanged(snapshot) })
	}
}

func (p *plugin) registerEventHandlers() {
	var handle int
	var err error

	handle, err = p.state.container.RegisterEventReceiver(
		func(eventInfo *events.EventInfo) bool {
			// We only want entity registrations
			entityRegisteredEvent, ok := eventInfo.Event.(events.EntityRegisteredEvent)

			if !ok {
				return false
			}

			return isCompatibleEntityType(entityRegisteredEvent.EntityType)
		},
		p.onEntityRegistered,
	)

	if err != nil {
		panic(fmt.Sprintf("Unable to register for entity registration events: %v", err))
	}

	p.state.eventReceiverHandles["onEntityRegistered"] = handle

	handle, err = p.state.container.RegisterEventReceiver(
		func(eventInfo *events.EventInfo) bool {
			entityStateChangedEvent, ok := eventInfo.Event.(events.EntityStateChangedEvent)

			if !ok {
				return false
			}

			return isCompatibleEntityType(entityStateChangedEvent.EntityType)
		},
		p.onEntityStateChanged,
	)

	if err != nil {
		panic(fmt.Sprintf("Unable to register for entity state change events: %v", err))
	}

	p.state.eventReceiverHandles["onEntityStateChange"] = handle

	handle, err = p.state.container.RegisterEventReceiver(
		func(eventInfo *events.EventInfo) bool {
			entityDeregisteredEvent, ok := eventInfo.Event.(events.EntityDeregisteredEvent)

			if !ok {
				return false
			}

			return isCompatibleEntityType(entityDeregisteredEvent.EntityType)
		},
		p.onEntityDeregistered,
	)

	if err != nil {
		panic(fmt.Sprintf("Unable to register for entity deregistration events: %v", err))
	}

	p.state.eventReceiverHandles["onEntityDeregistered"] = handle
}

func (p *plugin) getEntities() []any {
	var entityList = make([]any, len(p.state.entities))
	i := 0
	for _, stateTrackingEntity := range p.state.entities {
		entityList[i] = stateTrackingEntity.GetState()
		i = i + 1
	}
	//fmt.Printf("getEntities(), list: %v\n", entityList)
	return entityList
}

// scanCurrentEntities picks up compatible entities that were registered before this plugin
// started, which no registration event will ever be delivered for.
func (p *plugin) scanCurrentEntities() {
	registered, err := p.state.container.GetEntities(
		func(info *entity.RegisteredEntityInfo) bool {
			return isCompatibleEntityType(info.EntityType)
		})
	if err != nil {
		p.log.Error("unable to scan registered entities", "error", err)
		return
	}

	for _, e := range registered {
		p.processEntity(e.Id, e.EntityType, e.Name, e.StubFactoryFn)
	}
}

func (p *plugin) onEntityRegistered(eventInfo *events.EventInfo) error {
	if p.state.stopped {
		return nil
	}

	p.log.Debug("entity registered", "event", eventInfo)
	event := eventInfo.Event.(events.EntityRegisteredEvent)
	p.processEntity(event.Id, event.EntityType, event.Name, event.StubFactoryFn)

	return nil
}

// processEntity starts tracking a source entity, whether it was learned from a registration event
// or from the startup scan. Already-tracked entities are ignored, since the same entity can
// legitimately arrive via both. sourceStubFactory is the producer's stub factory, nil for a producer
// that doesn't publish a stub (e.g. bluetooth today).
func (p *plugin) processEntity(
	id string, entityType reflect.Type, name string, sourceStubFactory func() (any, error)) {
	if _, ok := p.state.entities[id]; ok {
		return
	}

	// A remote-mirrored shadow of this exact device may already exist (announced by a peer
	// before this node's own local copy got registered) - remove it now that a local,
	// authoritative copy is arriving, so the local one always wins over a mirrored one
	// regardless of which arrived first.
	p.removeRemoteShadowsOf(id)

	// The producer's stub says how it reports changes, which decides how the entity is tracked, and gives the initial
	// state. It is the producer's own, and must not be closed here.
	sourceStub := p.createSourceStub(id, sourceStubFactory)
	trackingMode := trackingModeOf(sourceStub)

	var tracked common.IStateTracker

	if entityType.AssignableTo(IThermostatType) {
		tracked = p.registerThermostat(id, name, trackingMode)
	} else {
		tracked = p.registerWirelessThermometer(id, name, trackingMode)
	}

	if tracked != nil {
		p.loadInitialState(id, tracked, sourceStub)
	}
}

// createSourceStub creates the producer's stub, or returns nil for a producer that does not publish one (a nil factory,
// bluetooth today) or whose stub could not be created.
//
// This blocks on the producer's goroutine, so it must not be called from anything the producer could be waiting on.
func (p *plugin) createSourceStub(id string, sourceStubFactory func() (any, error)) any {
	if sourceStubFactory == nil {
		return nil
	}

	sourceStub, err := sourceStubFactory()

	if err != nil {
		p.log.Error("unable to create stub of the source", "id", id, "error", err)
		return nil
	}

	return sourceStub
}

// trackingModeOf is how the entity hosted for a producer is tracked: by push if the producer's stub says it tells us when
// something changes, and by polling, the default, if it says it has to be asked, or says nothing.
func trackingModeOf(sourceStub any) int {
	if hint, ok := sourceStub.(environmental.ITrackingModeHint); ok && hint.TrackingMode() == tracking.ModePush {
		return tracking.ModePush
	}

	return tracking.ModePoll
}

// loadInitialState seeds a newly tracked entity from its source's current state, so an entity
// registered before this plugin started doesn't show no data until the source's next state change.
// Needs the producer to publish a stub implementing the environment interface; a nil stub, or one that doesn't,
// is simply skipped and the entity waits for its first state change event.
//
// This blocks on the producer's goroutine for the state read, so it must not be called from anything the
// producer could be waiting on.
func (p *plugin) loadInitialState(id string, tracked common.IStateTracker, sourceStub any) {
	var initialState any

	switch typedStub := sourceStub.(type) {
	case environmental.IThermostat:
		initialState = typedStub.GetThermostatData()
	case environmental.IWirelessThermometer:
		initialState = typedStub.GetWirelessThermometerData()
	default:
		return
	}

	if err := p.applyState(tracked, initialState); err != nil {
		p.log.Error("unable to apply initial state", "id", id, "error", err)
	}
}

func (p *plugin) applyState(tracked common.IStateTracker, newState any) error {
	return tracked.ProcessNewState(newState, func(pmaasEntityId string, event any) {
		if err := p.state.container.BroadcastEvent(pmaasEntityId, event); err != nil {
			p.log.Error("error broadcasting event", "event", event, "error", err)
		}
	})
}

// expectsHistory reports whether an entity with the tracking config will be given a history repo, so that it should wait
// for one: the server has a history provider, and the entity is tracked, since the provider ignores one that is not.
func (p *plugin) expectsHistory(trackingConfig tracking.Config) bool {
	return trackingConfig.TrackingMode != 0 && p.state.container.HistoryProviderDeclared()
}

// pushCarryForwardLimit is how long what an entity that reports its changes last reported is carried forward in a chart: it writes no row
// while nothing changes, so a chart with buckets finer than that shows the value it had and not a gap. The Nest plugin, which is the
// producer that pushes, also polls its devices once an hour, so a row comes at least that often while the connection works; the rest
// is slack for a poll that is late. Silence for longer than this is a gap, such as an expired token (see 3.11 and 3.13 of the entity
// history spec).
const pushCarryForwardLimit = 75 * time.Minute

// buildTrackingConfig builds the tracking.Config shared by every re-hosted entity kind: unnamed
// devices aren't tracked at all, everything else is tracked under a name prefixed by the entity kind: by polling its
// own stub every 5 minutes, or by push (sampled when it signals a change) if the producer reports that way.
func buildTrackingConfig(
	kindPrefix string, name string, trackingMode int, dataType reflect.Type, insertArgFn tracking.InsertArgFactoryFunc,
	restoreFn tracking.RestoreFunc,
) tracking.Config {
	if name == "" {
		// Do not track unnamed devices
		return tracking.Config{}
	}

	config := tracking.Config{
		TrackingMode:        tracking.ModePoll,
		PollIntervalSeconds: 300,
		Name:                buildTrackingName(kindPrefix, name),
		Schema: tracking.Schema{
			DataStructType:     dataType,
			InsertArgFactoryFn: insertArgFn,
			RestoreFn:          restoreFn,
		},
	}

	if trackingMode == tracking.ModePush {
		// Sampled when the entity says it changed, not at an interval.
		config.TrackingMode = tracking.ModePush
		config.PollIntervalSeconds = 0
		config.CarryForwardLimit = pushCarryForwardLimit
	}

	return config
}

// registerWirelessThermometer returns nil if the entity couldn't be registered with the container.
func (p *plugin) registerWirelessThermometer(id string, name string, trackingMode int) common.IStateTracker {
	trackingConfig := buildTrackingConfig(
		"WirelessThermometer", name, trackingMode, data.WirelessThermometerDataType,
		data.WirelessThermometerDataToInsertArgs, data.WirelessThermometerDataRestore)

	instance := thermometer.CreateWirelessThermometer(
		p.state.nextEntityId(), id, name, entities.WirelessThermometerType, trackingConfig)
	expectHistory := p.expectsHistory(trackingConfig)

	if expectHistory {
		instance.ExpectHistory(logging.For(p.state.container, "history"), p.state.container.EnqueueOnPluginGoRoutine)
	}

	// This lambda captures both the plugin instance and the thermometer instance
	// and passes it to the entity manager.  However, since entities are deregistered on plugin
	// stop, so this is OK and doesn't leak memory.
	var stubFactoryFn spi.EntityStubFactoryFunc = func() (any, error) {
		return instance.GetStub(p.state.container), nil
	}
	pmaasEntityId, err := p.state.container.RegisterEntity(
		instance.Id,
		entities.WirelessThermometerType,
		instance.Name,
		stubFactoryFn)

	if err != nil {
		// Don't track an entity the container doesn't know about: it would have no PmaasEntityId,
		// so any event published for it would carry an empty id.
		p.log.Error("device could not be registered", "id", instance.Id, "error", err)
		// Nothing will hand it a history repo, so it must not wait for one.
		instance.StopExpectingHistory()
		return nil
	}

	instance.PmaasEntityId = pmaasEntityId
	// A local entity has a page (see spi.EntityRoutePrefix), which its card links to.
	instance.HasDetailPage = true
	p.state.entities[id] = instance
	p.config.hosted.set(id, pmaasEntityId)
	p.giveView(id, pmaasEntityId, instance)
	p.notifyEntityChanged(id)

	return instance
}

// registerThermostat returns nil if the entity couldn't be registered with the container.
func (p *plugin) registerThermostat(id string, name string, trackingMode int) common.IStateTracker {
	trackingConfig := buildTrackingConfig(
		"Thermostat", name, trackingMode, data.ThermostatDataType, data.ThermostatDataToInsertArgs,
		data.ThermostatDataRestore)

	instance := thermometer.CreateThermostat(
		p.state.nextEntityId(), id, name, entities.ThermostatType, trackingConfig)
	expectHistory := p.expectsHistory(trackingConfig)

	if expectHistory {
		instance.ExpectHistory(logging.For(p.state.container, "history"), p.state.container.EnqueueOnPluginGoRoutine)
	}

	var stubFactoryFn spi.EntityStubFactoryFunc = func() (any, error) {
		return instance.GetStub(p.state.container), nil
	}
	pmaasEntityId, err := p.state.container.RegisterEntity(
		instance.Id,
		entities.ThermostatType,
		instance.Name,
		stubFactoryFn)

	if err != nil {
		// See registerWirelessThermometer.
		p.log.Error("device could not be registered", "id", instance.Id, "error", err)
		instance.StopExpectingHistory()
		return nil
	}

	instance.PmaasEntityId = pmaasEntityId
	// A local entity has a page (see spi.EntityRoutePrefix), which its card links to.
	instance.HasDetailPage = true
	p.state.entities[id] = instance
	p.config.hosted.set(id, pmaasEntityId)
	p.giveView(id, pmaasEntityId, instance)
	p.notifyEntityChanged(id)

	return instance
}

// pointerTo is a pointer to a copy of the value, which is what the card renderers are given.
func pointerTo(value any) any {
	pointer := reflect.New(reflect.TypeOf(value))
	pointer.Elem().Set(reflect.ValueOf(value))

	return pointer.Interface()
}

// giveView gives the entity the view of its card, for a page that lists the entities of many plugins (the groups plugin's). The card
// covers the source's own, which has less on it.
func (p *plugin) giveView(sourceId string, entityId string, tracked common.IStateTracker) {
	err := p.state.container.RegisterEntityView(entityId, func() (spi.EntityView, error) {
		return spi.EntityView{
			Key:      "environment/" + sourceId,
			Category: group.CategoryThermometers,
			Covers:   []string{sourceId},
			Value:    pointerTo(tracked.GetState()),
		}, nil
	})

	if err != nil {
		p.log.Error("unable to give the entity a view", "id", sourceId, "error", err)
	}
}

func buildTrackingName(prefix string, name string) string {
	result := fmt.Sprintf("%s_%s", prefix, name)
	result = strings.ReplaceAll(result, " ", "_")
	result = strings.ReplaceAll(result, "'", "")

	return result
}

// onEntityDeregistered stops tracking a source entity that its producer removed (e.g. bluetooth
// trimming a device), instead of leaving a stale copy rendering and announcing forever.
func (p *plugin) onEntityDeregistered(eventInfo *events.EventInfo) error {
	if p.state.stopped {
		return nil
	}

	event := eventInfo.Event.(events.EntityDeregisteredEvent)

	if _, ok := p.state.entities[event.Id]; !ok {
		return nil
	}

	p.log.Debug("entity deregistered", "event", eventInfo)
	p.removeEntity(event.Id)

	p.postToNetDiscovery(func(nd *netDiscovery) error { return nd.EntityRemoved(event.Id) })

	return nil
}

func (p *plugin) onEntityStateChanged(eventInfo *events.EventInfo) error {
	p.log.Debug("entity state changed", "event", eventInfo)
	event := eventInfo.Event.(events.EntityStateChangedEvent)
	sourceEntityId := event.Id
	entity, ok := p.state.entities[sourceEntityId]

	if !ok {
		return fmt.Errorf("Entity %s is not tracked", event.Id)
	}

	err := p.applyState(entity, event.NewState)

	p.notifyEntityChanged(sourceEntityId)

	return err
}

func isCompatibleEntityType(entityType reflect.Type) bool {
	result := entityType.AssignableTo(IWirelessThermometerType) || entityType.AssignableTo(IThermostatType)
	return result
}
