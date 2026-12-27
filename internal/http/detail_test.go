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
	renderer, err := h.detailRendererFactory(h.wirelessThermometerRendererFactory, true)()

	if err != nil {
		t.Fatal(err)
	}

	state := &thermometer.WirelessThermometer{}
	state.Name, state.PmaasEntityId, state.HasDetailPage = "Patio", slashedId, true

	var page strings.Builder

	mustRender(t, renderer, &page, spi.EntityDetail{EntityId: slashedId, Name: "Patio", Value: state})

	for _, want := range []string{
		`class="environment-detail"`,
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

func TestDetailRenderer_ARendererFailureOrAWrongValueIsAnError(t *testing.T) {
	h := newTestHandler()
	renderer, err := h.detailRendererFactory(h.thermostatRendererFactory, false)()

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

	if _, err := h.detailRendererFactory(failing, false)(); err == nil {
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

	wireless, err := h.detailRendererFactory(h.wirelessThermometerRendererFactory, true)()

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

	if strings.Count(page.String(), `class="pmaas-chart"`) != 2 ||
		!strings.Contains(page.String(), `data-url="/entity/github.com%2Favanha%2Fpmaas-plugin-environment_environment_Thermostat_1/data?source=signal"`) {
		t.Fatalf("a wireless thermometer's page has the climate chart and the signal chart:\n%s", page.String())
	}

	attribute := page.String()[strings.LastIndex(page.String(), `data-series="`)+len(`data-series="`):]
	attribute = html.UnescapeString(attribute[:strings.Index(attribute, `"`)])

	var series []struct{ Name, Label, Color, Axis string }

	if err := json.Unmarshal([]byte(attribute), &series); err != nil || len(series) != 2 ||
		series[0].Name != "battery" || series[0].Axis != "left" || series[0].Color != "#1c7ed6" ||
		series[1].Name != "rssi" || series[1].Axis != "right" || series[1].Color != "#e8590c" {
		t.Errorf("the signal chart's series: %v %q", err, attribute)
	}

	thermostat, err := h.detailRendererFactory(h.thermostatRendererFactory, false)()

	if err != nil {
		t.Fatal(err)
	}

	page.Reset()
	mustRender(t, thermostat, &page, spi.EntityDetail{EntityId: slashedId, Name: "Hall", Value: &thermometer.Thermostat{}})

	if strings.Count(page.String(), `class="pmaas-chart"`) != 1 || strings.Contains(page.String(), "source=signal") {
		t.Errorf("a thermostat has no battery or radio, so only the climate chart:\n%s", page.String())
	}

	if strings.Count(page.String(), "<div") != strings.Count(page.String(), "</div>") {
		t.Errorf("the markup does not balance:\n%s", page.String())
	}
}
