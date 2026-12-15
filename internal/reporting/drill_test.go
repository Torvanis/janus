package reporting

import (
	"slices"
	"testing"
)

func reapplyBase() Definition {
	d := GetCatalog().Templates[1]
	d.Dimensions = []string{"team"}
	d.Filters = map[string][]string{}
	return d
}

// TestReapplyDrillOnCurrentDefinition: a drill path re-applied on a saved
// report's current definition narrows the current settings step by step.
func TestReapplyDrillOnCurrentDefinition(t *testing.T) {
	frozen := reapplyBase()
	current := reapplyBase()
	current.Period = "last_7_days"
	current.Filters = map[string][]string{"modality": {"chat"}}
	current.Metrics = []string{"requests"}
	steps := []DrillStep{{"team", "t-eng", "model"}, {"model", "gpt-x", "user"}}
	got, ok := ReapplyDrill(current, frozen, steps)
	if !ok {
		t.Fatal("path should apply")
	}
	if got.Period != "last_7_days" || !slices.Equal(got.Dimensions, []string{"user"}) || !slices.Equal(got.Metrics, []string{"requests"}) ||
		!slices.Equal(got.Filters["modality"], []string{"chat"}) || !slices.Equal(got.Filters["team"], []string{"t-eng"}) ||
		!slices.Equal(got.Filters["model"], []string{"gpt-x"}) || got.Parameters != nil {
		t.Fatalf("reapplied: %+v", got)
	}
	// The current definition is not changed in place.
	if len(current.Filters) != 1 || !slices.Equal(current.Dimensions, []string{"team"}) {
		t.Fatalf("current mutated: %+v", current)
	}
	// A filter the current definition already holds that includes the value still applies.
	current.Filters["team"] = []string{"t-eng", "t-ops"}
	if got, ok := ReapplyDrill(current, frozen, steps); !ok || !slices.Equal(got.Filters["team"], []string{"t-eng"}) {
		t.Fatalf("narrowing filter: %v %+v", ok, got)
	}
}

// TestReapplyDrillRefusesImpossibleSteps: a path does not apply when the grouping
// the first step drilled on was removed, the current filters exclude a
// drilled value, a later grouping is already one value, or the result is
// not a valid definition.
func TestReapplyDrillRefusesImpossibleSteps(t *testing.T) {
	frozen := reapplyBase()
	steps := []DrillStep{{"team", "t-eng", "model"}, {"model", "gpt-x", "user"}}
	for name, edit := range map[string]func(*Definition){
		"grouping removed":     func(d *Definition) { d.Dimensions = []string{"model"} },
		"value filtered out":   func(d *Definition) { d.Filters = map[string][]string{"team": {"t-ops"}} },
		"next already one":     func(d *Definition) { d.Filters = map[string][]string{"user": {"u-1"}} },
		"later value excluded": func(d *Definition) { d.Filters = map[string][]string{"model": {"gpt-y"}} },
	} {
		current := reapplyBase()
		edit(&current)
		if got, ok := ReapplyDrill(current, frozen, steps); ok {
			t.Fatalf("%s: applied %+v", name, got)
		}
	}
	if _, ok := ReapplyDrill(reapplyBase(), frozen, nil); ok {
		t.Fatal("an empty path is not a drill-down")
	}
	// A step drilled in a section table (not a grouping of the old report)
	// still applies while the report keeps sections.
	if _, ok := ReapplyDrill(reapplyBase(), frozen, []DrillStep{{"user", "u-1", "model"}}); !ok {
		t.Fatal("section-table step should apply")
	}
	noSections := reapplyBase()
	noSections.Sections = nil
	if _, ok := ReapplyDrill(noSections, frozen, []DrillStep{{"user", "u-1", "model"}}); ok {
		t.Fatal("section-table step without sections should not apply")
	}
}
