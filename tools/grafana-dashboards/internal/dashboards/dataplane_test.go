package dashboards

import (
	"reflect"
	"strings"
	"testing"
)

func TestBuildDataplane(t *testing.T) {
	dash, err := BuildDataplane()
	if err != nil {
		t.Fatalf("BuildDataplane: %v", err)
	}
	if dash.Uid == nil || *dash.Uid != "coraza-operator-dataplane" {
		t.Fatalf("unexpected uid: %v", dash.Uid)
	}

	census := checkPanels(t, dash)
	for id, title := range census.ids {
		if id < 1000 {
			t.Errorf("panel %q has id %d; dataplane panel and row ids start at 1000", title, id)
		}
	}
	if census.visible > maxVisibleDataPanels {
		t.Errorf("%d data panels visible on load, want at most %d: put detail in a collapsed row", census.visible, maxVisibleDataPanels)
	}
	if census.total != 30 {
		t.Errorf("expected 30 panels, collapsed rows included (full dataplane), got %d", census.total)
	}

	var names []string
	for _, v := range dash.Templating.List {
		names = append(names, v.Name)
	}
	if want := []string{"DS_PROMETHEUS", "namespace", "engine", "gateway", "gateway_class"}; !reflect.DeepEqual(names, want) {
		t.Errorf("variables %v, want %v", names, want)
	}
}

// The Gateway selectors match by name, so a Gateway of the same name in another
// selected namespace matches too; each must be joined on the Engines' targets.
func TestDataplaneGatewaySelectorsJoinEngineTargets(t *testing.T) {
	dash, err := BuildDataplane()
	if err != nil {
		t.Fatalf("BuildDataplane: %v", err)
	}
	sem, err := SemanticsFromDashboard(dash)
	if err != nil {
		t.Fatalf("semantics: %v", err)
	}
	join := "and on (namespace, target_name) " + engineTargets
	for _, p := range sem.Panels {
		for _, expr := range p.Exprs {
			selectors := strings.Count(expr, gatewayIstioSelector) + strings.Count(expr, gatewayPodSelector)
			if joins := strings.Count(expr, join); joins != selectors {
				t.Errorf("panel %q: %d Gateway selectors but %d joins on the Engines' targets in %s", p.Title, selectors, joins, expr)
			}
		}
	}
}
