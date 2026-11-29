package reporting

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

// DrillMaxDepth is how many drill-down levels a path may have below the
// report it started from.
const DrillMaxDepth = 5

// drillValueMax bounds a drilled value (dimension values are identifiers,
// names or dates).
const drillValueMax = 1024

// ValidateDrill checks one drill-down step over parent: narrow dimension dim
// to value, then group by next. It does not check that value occurs in the
// parent's result; the caller does that against the stored rows.
func ValidateDrill(parent Definition, dim, value, next string) error {
	if !contains(dimensionIDs, dim) {
		return fmt.Errorf("unknown dimension %q", dim)
	}
	if !contains(dimensionIDs, next) {
		return fmt.Errorf("unknown next dimension %q", next)
	}
	if next == dim {
		return fmt.Errorf("the next grouping must differ from the drilled dimension")
	}
	if value == "" || value == OtherValue || len(value) > drillValueMax || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return fmt.Errorf("invalid drill value")
	}
	// Grouping by a dimension that is already one value shows one row.
	if v := parent.Filters[next]; len(v) == 1 {
		return fmt.Errorf("%s is already narrowed to one value", label(next))
	}
	return nil
}

// DrillDefinition is parent narrowed to dim = value and grouped by next.
// Scope, period (the frozen one, for a run's definition), metrics, sections
// and comparison stay as they are; run-time parameters were answered when
// the parent ran, so the derived definition asks for none.
func DrillDefinition(parent Definition, dim, value, next string) Definition {
	d := parent
	d.Filters = make(map[string][]string, len(parent.Filters)+1)
	for k, v := range parent.Filters {
		d.Filters[k] = append([]string(nil), v...)
	}
	d.Filters[dim] = []string{value}
	d.Dimensions = []string{next}
	d.Metrics = append([]string(nil), parent.Metrics...)
	d.Sections = append([]string(nil), parent.Sections...)
	if parent.TopN != nil {
		d.TopN = make(map[string]int, len(parent.TopN))
		for k, n := range parent.TopN {
			d.TopN[k] = n
		}
	}
	d.Parameters = nil
	return d
}
