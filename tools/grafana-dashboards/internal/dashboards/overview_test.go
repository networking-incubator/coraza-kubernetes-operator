package dashboards

import (
	"testing"

	"github.com/grafana/grafana-foundation-sdk/go/dashboard"
)

// maxVisibleDataPanels keeps the first screen short (7±2 panels per screen);
// detail lives in collapsed rows.
const maxVisibleDataPanels = 20

func TestBuildOverview(t *testing.T) {
	dash, err := BuildOverview()
	if err != nil {
		t.Fatalf("BuildOverview: %v", err)
	}
	if dash.Uid == nil || *dash.Uid != "coraza-operator-overview" {
		t.Fatalf("unexpected uid: %v", dash.Uid)
	}

	ids := map[uint32]string{}
	claim := func(id uint32, title string) {
		if prev, dup := ids[id]; dup {
			t.Errorf("panel id %d used by %q and %q", id, prev, title)
		}
		ids[id] = title
	}
	var visible, total int
	check := func(p dashboard.Panel) {
		total++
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
				visible++
			}
			continue
		}
		claim(item.RowPanel.Id, *item.RowPanel.Title)
		for _, p := range item.RowPanel.Panels {
			check(p)
		}
	}

	if visible > maxVisibleDataPanels {
		t.Errorf("%d data panels visible on load, want at most %d: put detail in a collapsed row", visible, maxVisibleDataPanels)
	}
	if total != 40 {
		t.Errorf("expected 40 panels, collapsed rows included (full overview), got %d", total)
	}
}
