package dashboards

import (
	"testing"

	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
)

// maxVisibleDataPanels keeps the first screen short (7±2 panels per screen);
// detail lives in collapsed rows.
const maxVisibleDataPanels = 20

// panelCensus is what checkPanels counted in a dashboard.
type panelCensus struct {
	// ids maps each panel and row ID to its title.
	ids map[uint32]string
	// visible counts the data panels shown on load.
	visible int
	// total counts the panels, those in collapsed rows included, but not rows.
	total int
}

// checkPanels fails t for a panel or row ID used twice or a data panel without
// a description, and counts the dashboard's panels.
func checkPanels(t *testing.T, dash dashboard.Dashboard) panelCensus {
	t.Helper()
	census := panelCensus{ids: map[uint32]string{}}
	claim := func(id uint32, title string) {
		if prev, dup := census.ids[id]; dup {
			t.Errorf("panel id %d used by %q and %q", id, prev, title)
		}
		census.ids[id] = title
	}
	check := func(p dashboard.Panel) {
		census.total++
		title := ""
		if p.Title != nil {
			title = *p.Title
		}
		if p.Id != nil {
			claim(*p.Id, title)
		}
		if p.Type != "text" && (p.Description == nil || *p.Description == "") {
			t.Errorf("panel %q has no description", title)
		}
	}
	for _, item := range dash.Panels {
		if item.Panel != nil {
			check(*item.Panel)
			if item.Panel.Type != "text" {
				census.visible++
			}
			continue
		}
		claim(item.RowPanel.Id, *item.RowPanel.Title)
		for _, p := range item.RowPanel.Panels {
			check(p)
		}
	}
	return census
}

func TestBuildOverview(t *testing.T) {
	dash, err := BuildOverview()
	if err != nil {
		t.Fatalf("BuildOverview: %v", err)
	}
	if dash.Uid == nil || *dash.Uid != "coraza-operator-overview" {
		t.Fatalf("unexpected uid: %v", dash.Uid)
	}

	census := checkPanels(t, dash)
	if census.visible > maxVisibleDataPanels {
		t.Errorf("%d data panels visible on load, want at most %d: put detail in a collapsed row", census.visible, maxVisibleDataPanels)
	}
	if census.total != 40 {
		t.Errorf("expected 40 panels, collapsed rows included (full overview), got %d", census.total)
	}
}
