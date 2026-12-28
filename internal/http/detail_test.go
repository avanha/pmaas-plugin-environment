package http

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"strings"
	"testing"
	"text/template"

	"github.com/avanha/pmaas-plugin-environment/internal/thermometer"
	"github.com/avanha/pmaas-spi"
	environmental "github.com/avanha/pmaas-spi/environment"
)

// engineContainer parses a template from the plugin's content, as the template engine plugin does.
type engineContainer struct {
	spi.IPMAASContainer
}

func (c *engineContainer) GetTemplate(info *spi.TemplateInfo) (spi.CompiledTemplate, error) {
	content, err := fs.Sub(contentFS, "content")
	if err != nil {
		return spi.CompiledTemplate{}, err
	}

	root, err := template.New("unused_root").Funcs(info.FuncMap).ParseFS(content, info.Paths...)
	if err != nil {
		return spi.CompiledTemplate{}, err
	}

	return spi.CompiledTemplate{Instance: root.Templates()[0], Styles: info.Styles, Scripts: info.Scripts}, nil
}

func newTestHandler() *Handler {
	return &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil)), container: &engineContainer{}}
}

const slashedId = "github.com/avanha/pmaas-plugin-environment_environment_Thermostat_1"

func TestCard_TheTitleLinksToThePageOfAnEntityThatHasOne(t *testing.T) {
	for name, factory := range map[string]func() (spi.EntityRenderer, error){
		"wireless":   newTestHandler().wirelessThermometerRendererFactory,
		"thermostat": newTestHandler().thermostatRendererFactory,
	} {
		renderer, err := factory()
		if err != nil {
			t.Fatal(err)
		}

		var linked, plain strings.Builder

		switch name {
		case "wireless":
			state := &thermometer.WirelessThermometer{}
			state.Name, state.PmaasEntityId, state.HasDetailPage = "Patio", slashedId, true
			mustRender(t, renderer, &linked, state)

			other := &thermometer.WirelessThermometer{}
			other.Name, other.PmaasEntityId = "Patio", slashedId
			mustRender(t, renderer, &plain, other)
		default:
			state := &thermometer.Thermostat{}
			state.Name, state.PmaasEntityId, state.HasDetailPage = "Patio", slashedId, true
			mustRender(t, renderer, &linked, state)

			other := &thermometer.Thermostat{}
			other.Name, other.PmaasEntityId = "Patio", slashedId
			mustRender(t, renderer, &plain, other)
		}

		want := `<a class="detail-link" href="/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1">Patio</a>`

		if !strings.Contains(linked.String(), want) {
			t.Errorf("%s: the title should link to the page, with the id escaped:\n%s", name, linked.String())
		}

		if strings.Contains(plain.String(), "detail-link") || !strings.Contains(plain.String(), `<div class="name">Patio</div>`) {
			t.Errorf("%s: a mirrored copy has no page to link to:\n%s", name, plain.String())
		}
	}
}

func mustRender(t *testing.T, renderer spi.EntityRenderer, w io.Writer, entity any) {
	t.Helper()

	if err := renderer.StreamingRenderFunc(w, entity); err != nil {
		t.Fatal(err)
	}
}

func TestDetailRenderer_IsTheCardAndWhatThePageAddsAndHasTheStylesOfBoth(t *testing.T) {
	h := newTestHandler()
	renderer, err := h.detailRendererFactory(h.wirelessThermometerRendererFactory, false, false)()

	if err != nil {
		t.Fatal(err)
	}

	state := &thermometer.WirelessThermometer{}
	state.Name, state.PmaasEntityId, state.HasDetailPage = "Patio", slashedId, true

	var page strings.Builder

	mustRender(t, renderer, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: state})

	for _, want := range []string{
		`class="environment-detail"`,
		`class="detail-card"`,
		`entity-environment-wireless-thermometer`,
		`data-entity="` + slashedId + `"`,
		`class="pmaas-chart"`,
		`class="pmaas-chart-controls"`,
		`data-url="/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1/data?source=climate"`,
		`data-default-range="24h"`,
	} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("the page does not have %q:\n%s", want, page.String())
		}
	}

	// The series are JSON in an attribute, so they have to survive the escaping, and describe the climate source's two columns.
	attribute := page.String()[strings.Index(page.String(), `data-series="`)+len(`data-series="`):]
	attribute = html.UnescapeString(attribute[:strings.Index(attribute, `"`)])

	var series []struct{ Name, Label, Color, Axis, Convert string }

	if err := json.Unmarshal([]byte(attribute), &series); err != nil || len(series) != 2 ||
		series[0].Name != "temperature" || series[0].Axis != "left" || series[1].Name != "humidity" || series[1].Axis != "right" ||
		series[0].Color != "#1c7ed6" || series[1].Color != "#e8590c" || series[0].Convert != "temperature" || series[1].Convert != "" {
		t.Errorf("the chart's series: %v %q", err, attribute)
	}

	if strings.Count(page.String(), "<div") != strings.Count(page.String(), "</div>") {
		t.Errorf("the page's markup does not balance:\n%s", page.String())
	}

	styles := strings.Join(renderer.Styles, " ")

	if !strings.Contains(styles, "css/wireless_thermometer.css") || !strings.Contains(styles, "css/detail.css") {
		t.Errorf("the styles of the card and of the page: %v", renderer.Styles)
	}
}

func TestDetailRenderer_AKindWithNoCardHasNoCardAndTheStylesOfThePage(t *testing.T) {
	h := newTestHandler()
	renderer, err := h.detailRendererFactory(nil, true, false)()

	if err != nil {
		t.Fatal(err)
	}

	var page strings.Builder

	mustRender(t, renderer, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: &thermometer.WirelessThermometer{}})

	if strings.Contains(page.String(), "detail-card") || strings.Contains(page.String(), "entity-environment") {
		t.Errorf("no card:\n%s", page.String())
	}

	if !strings.Contains(strings.Join(renderer.Styles, " "), "css/detail.css") {
		t.Errorf("styles: %v", renderer.Styles)
	}
}

func TestDetailPage_HasTheLivePanelThePeriodThePanelsOfTheDaysAndTheBatteryWhereTheEntityHasOne(t *testing.T) {
	h := newTestHandler()
	path := "/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1/data?source="

	wireless, err := h.detailRendererFactory(nil, true, false)()

	if err != nil {
		t.Fatal(err)
	}

	var page strings.Builder

	mustRender(t, wireless, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: &thermometer.WirelessThermometer{}})

	for _, want := range []string{
		`class="pmaas-stats detail-now" data-url="` + path + `current" data-refresh="30"`,
		`class="pmaas-stats detail-period" data-url="` + path + `period"`,
		`class="pmaas-table detail-daily" data-url="` + path + `daily"`,
		`class="pmaas-stats detail-battery" data-url="` + path + `battery" data-refresh="3600"`,
		`data-stat="dew_point"`, `data-stat="battery"`, `data-stat="rssi_min"`, `data-stat="battery_days_left"`, `data-stat="battery_no_estimate"`,
	} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("the page does not have %q:\n%s", want, page.String())
		}
	}

	// The columns of the table are JSON in an attribute.
	attribute := page.String()[strings.Index(page.String(), `data-columns="`)+len(`data-columns="`):]
	attribute = html.UnescapeString(attribute[:strings.Index(attribute, `"`)])

	var columns []struct{ Name, Label, Format string }

	if err := json.Unmarshal([]byte(attribute), &columns); err != nil || len(columns) != 7 || columns[0].Name != "time" || columns[0].Format != "day" ||
		columns[1].Name != "temperature_min" || columns[6].Name != "humidity_max" {
		t.Errorf("the table's columns: %v %q", err, attribute)
	}

	thermostat, err := h.detailRendererFactory(nil, false, true)()

	if err != nil {
		t.Fatal(err)
	}

	page.Reset()
	mustRender(t, thermostat, &page, spi.EntityDetail{EntityId: slashedId, Name: "Hall", Value: &thermometer.Thermostat{}})

	for _, want := range []string{"source=current", "source=period", "source=daily", `data-stat="dew_point"`} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("a thermostat page has %q:\n%s", want, page.String())
		}
	}

	for _, unwanted := range []string{"source=battery", `data-stat="battery"`, `data-stat="rssi`, "detail-battery"} {
		if strings.Contains(page.String(), unwanted) {
			t.Errorf("a thermostat has no %q:\n%s", unwanted, page.String())
		}
	}
}

func TestDetailRenderer_ARendererFailureOrAWrongValueIsAnError(t *testing.T) {
	h := newTestHandler()
	renderer, err := h.detailRendererFactory(h.thermostatRendererFactory, false, true)()

	if err != nil {
		t.Fatal(err)
	}

	if err := renderer.StreamingRenderFunc(io.Discard, "not a detail"); err == nil {
		t.Error("a value that is not an EntityDetail is refused")
	}

	if err := renderer.StreamingRenderFunc(io.Discard, spi.EntityDetail{Value: &thermometer.WirelessThermometer{}}); err == nil {
		t.Error("a card of another kind is refused")
	}

	failing := func() (spi.EntityRenderer, error) { return spi.EntityRenderer{}, errors.New("no card") }

	if _, err := h.detailRendererFactory(failing, false, false)(); err == nil {
		t.Error("a card that cannot be made means no page")
	}
}

func TestThermostatCard_EcoModeIsTheFirstOfTheModeIcons(t *testing.T) {
	renderer, err := newTestHandler().thermostatRendererFactory()

	if err != nil {
		t.Fatal(err)
	}

	state := &thermometer.Thermostat{}
	state.Name, state.PmaasEntityId, state.EcoMode, state.Connectivity = "Hall", slashedId, "MANUAL_ECO", environmental.ConnectivityOnline

	var out strings.Builder

	mustRender(t, renderer, &out, state)

	eco, online, heat := strings.Index(out.String(), `eco"`), strings.Index(out.String(), "connectivity-icon online"), strings.Index(out.String(), "heat-icon")

	if eco < 0 || online < 0 || heat < 0 || !(eco < online && online < heat) {
		t.Errorf("expected eco, then online, then heat; got positions %d, %d, %d:\n%s", eco, online, heat, out.String())
	}

	// Without eco mode there is no eco icon, and the others are where they were.
	state.EcoMode = ""
	out.Reset()
	mustRender(t, renderer, &out, state)

	if strings.Contains(out.String(), `eco"`) {
		t.Errorf("no eco icon when the thermostat is not in eco mode:\n%s", out.String())
	}
}

func TestDetailPage_OnlyAWirelessThermometerHasTheBatteryAndSignalChart(t *testing.T) {
	h := newTestHandler()

	wireless, err := h.detailRendererFactory(nil, true, false)()

	if err != nil {
		t.Fatal(err)
	}

	state := &thermometer.WirelessThermometer{}
	state.Name, state.PmaasEntityId, state.HasDetailPage = "Patio", slashedId, true

	var page strings.Builder

	mustRender(t, wireless, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: state})

	if strings.Count(page.String(), `class="pmaas-chart-controls"`) != 1 {
		t.Errorf("the charts of a page share one set of controls:\n%s", page.String())
	}

	if strings.Count(page.String(), `class="pmaas-chart"`) != 3 ||
		!strings.Contains(page.String(), `data-url="/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1/data?source=signal"`) {
		t.Fatalf("a wireless thermometer's page has the climate chart, the signal chart and the days:\n%s", page.String())
	}

	signal := page.String()[strings.Index(page.String(), "source=signal"):]
	attribute := signal[strings.Index(signal, `data-series="`)+len(`data-series="`):]
	attribute = html.UnescapeString(attribute[:strings.Index(attribute, `"`)])

	var series []struct{ Name, Label, Color, Axis string }

	if err := json.Unmarshal([]byte(attribute), &series); err != nil || len(series) != 2 ||
		series[0].Name != "battery" || series[0].Axis != "left" || series[0].Color != "#1c7ed6" ||
		series[1].Name != "rssi" || series[1].Axis != "right" || series[1].Color != "#e8590c" {
		t.Errorf("the signal chart's series: %v %q", err, attribute)
	}

	thermostat, err := h.detailRendererFactory(nil, false, true)()

	if err != nil {
		t.Fatal(err)
	}

	page.Reset()
	mustRender(t, thermostat, &page, spi.EntityDetail{EntityId: slashedId, Name: "Hall", Value: &thermometer.Thermostat{}})

	if strings.Count(page.String(), `class="pmaas-chart"`) != 2 || strings.Contains(page.String(), "source=signal") {
		t.Errorf("a thermostat has no battery or radio, so only the climate chart and the days:\n%s", page.String())
	}

	if strings.Count(page.String(), "<div") != strings.Count(page.String(), "</div>") {
		t.Errorf("the markup does not balance:\n%s", page.String())
	}
}

func TestDetailPage_AThermostatHasSetpointsOnItsChartAStripAndTheTotalsOfItsHeatingAndCooling(t *testing.T) {
	h := newTestHandler()
	path := "/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1/data?source="

	renderer, err := h.detailRendererFactory(nil, false, true)()

	if err != nil {
		t.Fatal(err)
	}

	var page strings.Builder

	mustRender(t, renderer, &page, spi.EntityDetail{EntityId: slashedId, Name: "Hall", Value: &thermometer.Thermostat{}})

	if strings.Contains(page.String(), "detail-card") || strings.Contains(page.String(), "entity-environment") {
		t.Errorf("the page of a thermostat has no card, which it shows everything of and more:\n%s", page.String())
	}

	for _, want := range []string{
		`class="pmaas-strip detail-strip" data-url="` + path + `state"`,
		`class="pmaas-strip detail-strip detail-strip-eco" data-url="` + path + `eco" data-states="off,eco" data-names="Not eco,Eco"`,
		`<span class="strip-key eco"></span> Eco`,
		`class="pmaas-stats detail-runtime" data-url="` + path + `runtime"`,
		`data-stat="hvac_status" data-format="hvac"`, `data-stat="mode" data-format="mode"`, `data-stat="eco" data-format="eco"`, `data-stat="heat_setpoint"`, `data-stat="cool_setpoint"`, `data-stat="connectivity"`,
		`data-stat="heating_seconds" data-format="duration"`, `data-stat="observed_seconds"`,
	} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("a thermostat's page does not have %q:\n%s", want, page.String())
		}
	}

	attribute := page.String()[strings.Index(page.String(), `data-series="`)+len(`data-series="`):]
	attribute = html.UnescapeString(attribute[:strings.Index(attribute, `"`)])

	var series []struct {
		Name, Axis, Scale, Convert, Style string
		Dash                              bool
	}

	if err := json.Unmarshal([]byte(attribute), &series); err != nil || len(series) != 4 ||
		series[2].Name != "heat_setpoint" || series[2].Scale != "temperature" || series[2].Style != "step" || !series[2].Dash || series[2].Convert != "temperature" ||
		series[3].Name != "cool_setpoint" || series[3].Scale != "temperature" || series[3].Axis != "left" {
		t.Errorf("the climate series: %v %q", err, attribute)
	}

	if strings.Count(page.String(), "<div") != strings.Count(page.String(), "</div>") {
		t.Errorf("the markup does not balance:\n%s", page.String())
	}

	// A thermometer has none of it.
	wireless, err := h.detailRendererFactory(nil, true, false)()

	if err != nil {
		t.Fatal(err)
	}

	page.Reset()
	mustRender(t, wireless, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: &thermometer.WirelessThermometer{}})

	for _, unwanted := range []string{"detail-strip", "detail-runtime", "hvac_status", `data-stat="mode"`, `data-stat="eco"`, "heat_setpoint", "source=state", "source=eco", "source=runtime"} {
		if strings.Contains(page.String(), unwanted) {
			t.Errorf("a thermometer's page has %q:\n%s", unwanted, page.String())
		}
	}
}

func TestDailyChart_AThermostatHasTheShareOfTheDayItHeatedAndCooledAndAThermometerItsTemperatureAndHumidity(t *testing.T) {
	type series struct {
		Name, Style, Low, Axis, Scale, Convert string
		Slot, Slots                            int
		Note                                   *struct{ Column, Format string }
	}

	read := func(thermostat bool) []series {
		var got []series

		if err := json.Unmarshal([]byte(dailySeriesFor(thermostat)), &got); err != nil {
			t.Fatalf("not JSON: %v\n%s", err, dailySeriesFor(thermostat))
		}

		return got
	}

	thermometer := read(false)

	if len(thermometer) != 6 || thermometer[0].Name != "temperature_min" || thermometer[0].Style != "hidden" ||
		thermometer[1].Name != "temperature_max" || thermometer[1].Style != "range" || thermometer[1].Low != "temperature_min" ||
		thermometer[2].Name != "temperature_avg" || thermometer[2].Style != "tick" || thermometer[2].Convert != "temperature" ||
		thermometer[3].Slot != 1 || thermometer[3].Axis != "right" || thermometer[5].Convert != "" {
		t.Errorf("a thermometer has the temperature and the humidity: %+v", thermometer)
	}

	for _, s := range thermometer {
		if s.Slots != 2 {
			t.Errorf("two bars a day: %+v", s)
		}
	}

	thermostat := read(true)

	if len(thermostat) != 2 || thermostat[0].Name != "heating_pct" || thermostat[0].Slot != 0 || thermostat[0].Style != "bars" ||
		thermostat[0].Scale != "percent" || thermostat[0].Axis != "left" || thermostat[0].Note == nil || thermostat[0].Note.Column != "heating_seconds" ||
		thermostat[1].Name != "cooling_pct" || thermostat[1].Slot != 1 || thermostat[1].Slots != 2 || thermostat[1].Note.Column != "cooling_seconds" {
		t.Errorf("a thermostat has only the share of the day it heated and cooled: %+v", thermostat)
	}

	if !strings.Contains(dailyColumnsFor(true), `"heating_seconds"`) || strings.Contains(dailyColumnsFor(false), "heating") {
		t.Error("only a thermostat has the time heating and cooling in its table")
	}
}

func TestDetailPage_TheDaysAreATableForAShortRangeAndABarChartForALongOne(t *testing.T) {
	h := newTestHandler()
	renderer, err := h.detailRendererFactory(nil, false, true)()

	if err != nil {
		t.Fatal(err)
	}

	var page strings.Builder

	mustRender(t, renderer, &page, spi.EntityDetail{EntityId: "e", Name: "Hall", Value: &thermometer.Thermostat{}})

	for _, want := range []string{`class="pmaas-switch" data-max-days="3"`, `data-view="short"`, `data-view="long"`, `data-day-bars="true"`, "heating_seconds"} {
		if !strings.Contains(page.String(), want) {
			t.Errorf("the page does not have %q", want)
		}
	}

	if strings.Index(page.String(), `data-view="short"`) > strings.Index(page.String(), `class="pmaas-table detail-daily"`) ||
		strings.Index(page.String(), `class="pmaas-table detail-daily"`) > strings.Index(page.String(), `data-view="long"`) {
		t.Error("the table is on the short side, which comes first")
	}
}
