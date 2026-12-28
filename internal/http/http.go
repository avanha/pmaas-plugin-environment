package http

import (
	"embed"
	"errors"
	"fmt"
	"github.com/avanha/pmaas-spi/format"
	"github.com/avanha/pmaas-spi/logging"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/avanha/pmaas-plugin-environment/internal/common"
	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	spi "github.com/avanha/pmaas-spi"
	environmental "github.com/avanha/pmaas-spi/environment"
)

//go:embed content/static content/templates
var contentFS embed.FS

var wirelessThermometerTemplate = spi.TemplateInfo{
	Name: "environment_wireless_thermometer",
	FuncMap: template.FuncMap{
		"Temperature": format.Temperature, "Fahrenheit": format.Fahrenheit, "Humidity": format.Humidity,
		"RelativeTime": format.Terse,
		"FormatClock":  formatClock,
		"IsStale":      isStale,
		"IsLowBattery": isLowBattery,
		"BatteryIcon":  batteryIcon,
	},
	Paths:  []string{"templates/wireless_thermometer.htmlt"},
	Styles: []string{"css/wireless_thermometer.css"},
}

var thermostatTemplate = spi.TemplateInfo{
	Name: "environment_thermostat",
	FuncMap: template.FuncMap{
		"Temperature": format.Temperature, "Fahrenheit": format.Fahrenheit, "Humidity": format.Humidity,
		"RelativeTime":           format.Terse,
		"FormatClock":            formatClock,
		"IsOffline":              isOffline,
		"IsOnline":               isOnline,
		"FormatConnectivityTime": formatConnectivityTime,
	},
	Paths:  []string{"templates/thermostat.htmlt"},
	Styles: []string{"css/thermostat.css"},
}

// detailTemplate is what a page adds to the card of an entity. Its name is its own, as the template engine caches by name.
var detailTemplate = spi.TemplateInfo{
	Name:   "environment_detail",
	Paths:  []string{"templates/detail.htmlt"},
	Styles: []string{"css/detail.css"},
}

var listRenderOptions = spi.RenderListOptions{
	Title: "Environmental Devices",
}

// Handler owns this plugin's HTTP surface: the entity list route, template/static content, and
// the entity renderers registered for it. It reaches back into the plugin only through
// entityStore - see common.EntityStore.
type Handler struct {
	log         *slog.Logger
	container   spi.IPMAASContainer
	entityStore common.EntityStore
}

func NewHandler() *Handler {
	return &Handler{}
}

func (h *Handler) Init(container spi.IPMAASContainer, entityStore common.EntityStore) {
	h.container = container
	h.log = logging.For(container, "http")
	h.entityStore = entityStore

	container.ProvideContentFS(&contentFS, "content")
	container.EnableStaticContent("static")
	container.AddRoute("", h.handleHttpListRequest)
	container.RegisterEntityRenderer(
		reflect.TypeFor[thermometer.WirelessThermometer](), h.wirelessThermometerRendererFactory)
	container.RegisterEntityRenderer(
		reflect.TypeFor[thermometer.Thermostat](), h.thermostatRendererFactory)
	// The page of an entity: everything the card shows and more, so it has no card. The charts and numbers come to it from the data
	// sources.
	container.RegisterEntityDetailRenderer(
		reflect.TypeFor[thermometer.WirelessThermometer](), h.detailRendererFactory(nil, true, false))
	container.RegisterEntityDetailRenderer(
		reflect.TypeFor[thermometer.Thermostat](), h.detailRendererFactory(nil, false, true))
}

func (h *Handler) handleHttpListRequest(w http.ResponseWriter, r *http.Request) {
	// entityStore.GetEntities crosses onto the plugin's own goroutine - HTTP requests come in on
	// arbitrary goroutines, so this is how we get all states atomically.
	items, err := h.entityStore.GetEntities()
	if err != nil {
		h.log.Error("error retrieving entities", "error", err)
		items = nil
	}

	// Second, pass pointers to the entities rather than copies, to avoid copying them again while
	// rendering. Entities arrive as the concrete value snapshots from GetState; anything else is
	// something the renderers registered in Init couldn't render anyway, so it's skipped, not
	// passed on as a nil placeholder.
	itemRefs := make([]any, 0, len(items))

	for _, item := range items {
		switch typedItem := item.(type) {
		case thermometer.WirelessThermometer:
			itemRefs = append(itemRefs, &typedItem)
		case thermometer.Thermostat:
			itemRefs = append(itemRefs, &typedItem)
		default:
			h.log.Warn("skipping unexpected entity type", "type", fmt.Sprintf("%T", item))
		}
	}

	// Third, sort the entities using their sort keys
	sortBySortKey(itemRefs)

	// Lastly, render the sorted entity list.  The render plugin will choose a matching rendered based on
	// the entity type.
	h.container.RenderList(w, r, listRenderOptions, itemRefs)
}

// sortBySortKey orders items by their common.ISortable key. Items that aren't sortable go after
// all sortable ones, otherwise keeping their original order, so the comparator is a consistent
// strict weak ordering.
func sortBySortKey(items []any) {
	sort.SliceStable(items, func(i int, j int) bool {
		left, leftOk := items[i].(common.ISortable)
		right, rightOk := items[j].(common.ISortable)

		if !leftOk || !rightOk {
			return leftOk && !rightOk
		}

		return left.GetSortKey() < right.GetSortKey()
	})
}

func (h *Handler) wirelessThermometerRendererFactory() (spi.EntityRenderer, error) {
	// Load the template
	t, err := h.container.GetTemplate(&wirelessThermometerTemplate)

	if err != nil {
		return spi.EntityRenderer{}, fmt.Errorf("unable to load wireless_thermometer template: %v", err)
	}

	// Declare a function that casts the entity to the expected type and evaluates it via the template loaded above
	renderer := func(w io.Writer, entity any) error {
		wt, ok := entity.(*thermometer.WirelessThermometer)

		if !ok {
			return errors.New("item is not an instance of *WirelessThermometer")
		}

		err := t.Instance.Execute(w, wt)

		if err != nil {
			return fmt.Errorf("unable to execute wireless_thermometer template: %w", err)
		}

		return nil
	}

	return spi.EntityRenderer{StreamingRenderFunc: renderer, Styles: t.Styles, Scripts: t.Scripts}, nil
}

func (h *Handler) thermostatRendererFactory() (spi.EntityRenderer, error) {
	// Load the template
	compiledTemplate, err := h.container.GetTemplate(&thermostatTemplate)

	if err != nil {
		return spi.EntityRenderer{}, fmt.Errorf("unable to load thermostat template: %v", err)
	}

	// Declare a function that casts the entity to the expected type and evaluates it via the template loaded above
	renderer := func(w io.Writer, entity any) error {
		thermostatEntity, ok := entity.(*thermometer.Thermostat)

		if !ok {
			return errors.New("item is not an instance of *Thermostat")
		}

		err := compiledTemplate.Instance.Execute(w, thermostatEntity)

		if err != nil {
			return fmt.Errorf("unable to execute thermostat template: %w", err)
		}

		return nil
	}

	return spi.EntityRenderer{StreamingRenderFunc: renderer, Styles: compiledTemplate.Styles, Scripts: compiledTemplate.Scripts}, nil
}

// detailRendererFactory makes the factory of the detail renderer of an entity kind. The page is what it adds (see detailTemplate),
// and above that the card of the entity, if the kind has one worth showing: the factory of its card renderer is given, and a nil
// one means a page with no card, since the page shows everything on the card and more. The renderer is given a spi.EntityDetail.
// withSignal is whether the entity is a battery powered radio sensor, which has a chart of its battery and signal strength.
// thermostat is whether it is a thermostat, which has setpoints on its chart, and a strip and totals of its heating and cooling.
func (h *Handler) detailRendererFactory(cardFactory spi.EntityRendererFactory, withSignal bool, thermostat bool) spi.EntityRendererFactory {
	return func() (spi.EntityRenderer, error) {
		var card spi.EntityRenderer

		if cardFactory != nil {
			var err error

			if card, err = cardFactory(); err != nil {
				return spi.EntityRenderer{}, err
			}
		}

		page, err := h.container.GetTemplate(&detailTemplate)

		if err != nil {
			return spi.EntityRenderer{}, fmt.Errorf("unable to load detail template: %w", err)
		}

		renderer := func(w io.Writer, entity any) error {
			detail, ok := entity.(spi.EntityDetail)

			if !ok {
				return errors.New("item is not an instance of EntityDetail")
			}

			if _, err := io.WriteString(w, `<div class="environment-detail">`); err != nil {
				return err
			}

			if card.StreamingRenderFunc != nil {
				if _, err := io.WriteString(w, `<div class="detail-card">`); err != nil {
					return err
				}

				if err := card.StreamingRenderFunc(w, detail.Value); err != nil {
					return err
				}

				if _, err := io.WriteString(w, `</div>`); err != nil {
					return err
				}
			}

			if err := page.Instance.Execute(w, detailPage{
				EntityId: detail.EntityId, Name: detail.Name, ClimatePath: spi.EntityDataPath(detail.EntityId, "climate"),
				ClimateSeries: climateSeriesFor(thermostat), IsThermostat: thermostat,
				StatePath: spi.EntityDataPath(detail.EntityId, "state"), EcoPath: spi.EntityDataPath(detail.EntityId, "eco"), RuntimePath: spi.EntityDataPath(detail.EntityId, "runtime"), HasSignal: withSignal, SignalPath: spi.EntityDataPath(detail.EntityId, "signal"),
				SignalSeries: signalSeries, CurrentPath: spi.EntityDataPath(detail.EntityId, "current"),
				PeriodPath: spi.EntityDataPath(detail.EntityId, "period"), DailyPath: spi.EntityDataPath(detail.EntityId, "daily"),
				DailyColumns: dailyColumnsFor(thermostat), DailySeries: dailySeriesFor(thermostat), BatteryPath: spi.EntityDataPath(detail.EntityId, "battery"),
			}); err != nil {
				return fmt.Errorf("unable to execute detail template: %w", err)
			}

			_, err := io.WriteString(w, `</div>`)

			return err
		}

		return spi.EntityRenderer{
			StreamingRenderFunc: renderer,
			Styles:              append(append([]string{}, card.Styles...), page.Styles...),
			Scripts:             append(append([]string{}, card.Scripts...), page.Scripts...),
		}, nil
	}
}

// detailPage is what the detail template is given.
type detailPage struct {
	EntityId string
	Name     string

	// ClimatePath is where the page's temperature and humidity chart gets its data.
	ClimatePath string

	// ClimateSeries describes the chart's series for the chart script, as JSON: which columns of the climate source to draw, how,
	// and on which axis.
	ClimateSeries string

	// HasSignal is whether the page has a chart of the battery level and signal strength, which are where SignalPath and SignalSeries
	// say, as the climate's are.
	HasSignal    bool
	SignalPath   string
	SignalSeries string

	// IsThermostat is whether the page is a thermostat's, which has its HVAC state, a strip of it, and the totals of its heating and
	// cooling, from StatePath and RuntimePath, and a strip of when eco mode was on, from EcoPath.
	IsThermostat bool
	StatePath    string
	EcoPath      string
	RuntimePath  string

	// The sources of the numbers on the page: the live state, the high, low and average of the chosen period, a row for each day of it,
	// and, for a battery powered sensor, the battery's drain.
	CurrentPath string
	PeriodPath  string
	DailyPath   string
	BatteryPath string

	// DailyColumns describes the table of days for the page's script, as JSON: the columns of the daily source to show, and how.
	// DailySeries describes the chart of days, which is shown instead of the table for a longer range.
	DailyColumns string
	DailySeries  string
}

// thermostatClimateSeries is the climate of a thermostat: the setpoints are dashed step lines on the temperature's own scale, a heat
// setpoint red and a cool setpoint teal, each holding its value until it changes.
const thermostatClimateSeries = `[{"name":"temperature","label":"Temperature","color":"#1c7ed6","axis":"left","convert":"temperature"},` +
	`{"name":"humidity","label":"Humidity","color":"#e8590c","axis":"right"},` +
	`{"name":"heat_setpoint","label":"Heat setpoint","color":"#e03131","axis":"left","scale":"temperature","convert":"temperature","style":"step","dash":true},` +
	`{"name":"cool_setpoint","label":"Cool setpoint","color":"#0c8599","axis":"left","scale":"temperature","convert":"temperature","style":"step","dash":true}]`

func climateSeriesFor(thermostat bool) string {
	if thermostat {
		return thermostatClimateSeries
	}

	return climateSeries
}

// dailyColumnsFor are the columns of the table of days: the day, then the lowest, average and highest of the temperature and of the
// humidity, and for a thermostat how long it heated and cooled. A thermometer with no humidity has dashes in its columns.
func dailyColumnsFor(thermostat bool) string {
	columns := `[{"name":"time","label":"Day","format":"day"},` +
		`{"name":"temperature_min","label":"Temp low","format":"temperature"},` +
		`{"name":"temperature_avg","label":"Temp avg","format":"temperature"},` +
		`{"name":"temperature_max","label":"Temp high","format":"temperature"},` +
		`{"name":"humidity_min","label":"Humidity low","format":"humidity"},` +
		`{"name":"humidity_avg","label":"Humidity avg","format":"humidity"},` +
		`{"name":"humidity_max","label":"Humidity high","format":"humidity"}`

	if thermostat {
		columns += `,{"name":"heating_seconds","label":"Time heating","format":"duration"},` +
			`{"name":"cooling_seconds","label":"Time cooling","format":"duration"}`
	}

	return columns + `]`
}

// dailySeriesFor is the chart of days, which has the bars of each day side by side: the temperature and the humidity, each a bar from
// its lowest to its highest with a tick at its average, and for a thermostat the time it heated and cooled as a share of the day, so
// that the same height is the same time on every day, even on today, which is not over. The temperature is on the left axis, and the
// rest, which are all percents, share the right one. The lowest values are hidden series: they are the bottoms of the bars, which are
// the highest values, and the tooltip has them.
func dailySeriesFor(thermostat bool) string {
	slots := 2

	if thermostat {
		slots = 4
	}

	series := []string{
		dailyRange("temperature", "Temperature", "#1c7ed6", "left", "temperature", 0, slots, true),
		dailyRange("humidity", "Humidity", "#e8590c", "right", "percent", 1, slots, false),
	}

	if thermostat {
		series = append(series,
			`{"name":"heating_pct","label":"Heating","color":"#e03131","axis":"right","scale":"percent","style":"bars","slot":2,"slots":4,`+
				`"note":{"column":"heating_seconds","format":"duration"}}`,
			`{"name":"cooling_pct","label":"Cooling","color":"#0c8599","axis":"right","scale":"percent","style":"bars","slot":3,"slots":4,`+
				`"note":{"column":"cooling_seconds","format":"duration"}}`)
	}

	return "[" + strings.Join(series, ",") + "]"
}

// dailyRange is the three series of a bar from the lowest to the highest value of a day with a tick at its average.
func dailyRange(name string, label string, color string, axis string, scale string, slot int, slots int, convert bool) string {
	conversion := ""

	if convert {
		conversion = `,"convert":"temperature"`
	}

	common := fmt.Sprintf(`"color":%q,"axis":%q,"scale":%q,"slot":%d,"slots":%d%s`, color, axis, scale, slot, slots, conversion)

	return fmt.Sprintf(`{"name":"%s_min","label":"%s low","style":"hidden",%s},`, name, label, common) +
		fmt.Sprintf(`{"name":"%s_max","label":"%s high","style":"range","low":"%s_min",%s},`, name, label, name, common) +
		fmt.Sprintf(`{"name":"%s_avg","label":"%s average","style":"tick",%s}`, name, label, common)
}

// signalSeries is the battery level, on the left axis, and the signal strength (RSSI), on the right, as the chart script reads them.
const signalSeries = `[{"name":"battery","label":"Battery","color":"#1c7ed6","axis":"left"},` +
	`{"name":"rssi","label":"Signal strength","color":"#e8590c","axis":"right"}]`

// climateSeries is the temperature, on the left axis, and the humidity, on the right, as the chart script reads it (see its
// header). The names are the climate data source's columns. A thermometer with no humidity has no such column, and the chart
// leaves the series out.
// The temperature is blue and the humidity orange, which are far apart for most kinds of color vision; "convert" lets the chart
// show the temperature in Fahrenheit as well, since the source's values are Celsius.
const climateSeries = `[{"name":"temperature","label":"Temperature","color":"#1c7ed6","axis":"left","convert":"temperature"},` +
	`{"name":"humidity","label":"Humidity","color":"#e8590c","axis":"right"}]`

func isOffline(connectivity environmental.Connectivity) bool {
	return connectivity == environmental.ConnectivityOffline
}

func isOnline(connectivity environmental.Connectivity) bool {
	return connectivity == environmental.ConnectivityOnline
}

// formatConnectivityTime formats an OfflineSince/OnlineSince timestamp for display, distinguishing a
// state that's genuinely never been observed (zero time.Time) from a real timestamp — text/template has
// no way to test IsZero on its own.
func formatConnectivityTime(timeValue time.Time) string {
	if timeValue.IsZero() {
		return "Unknown"
	}

	return timeValue.Format("2006-01-02 3:04:05 PM")
}

// staleThreshold is how long a wireless thermometer can go without a sensor
// update before it's considered stale (e.g. the device went offline).
const staleThreshold = time.Hour

func isStale(timeValue time.Time) bool {
	return !timeValue.IsZero() && time.Since(timeValue) > staleThreshold
}

// lowBatteryThreshold is the battery percentage below which a wireless thermometer's
// battery icon is flagged as low.
const lowBatteryThreshold = 10

// batteryIcon is the Bootstrap icon that looks like a battery with this much in it.
func batteryIcon(level int) string {
	switch {
	case level >= 70:
		return "battery-full"
	case level >= 30:
		return "battery-half"
	default:
		return "battery"
	}
}

func isLowBattery(level int) bool {
	return level < lowBatteryThreshold
}

// formatClock renders a time of day for the high/low extremes, or nothing for a time that was
// never set.
func formatClock(timeValue time.Time) string {
	if timeValue.IsZero() {
		return ""
	}

	return timeValue.Format("3:04 PM")
}
