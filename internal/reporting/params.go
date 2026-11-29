package reporting

import (
	"fmt"
	"strings"
)

// Run-time parameters: a saved definition may list fields its runner is
// asked for before each run, so one saved report serves many teams, models
// or periods. The saved definition keeps valid defaults; ApplyParameters
// substitutes the runner's values. Authorization is never taken from the
// values: the caller re-resolves the scope of the resulting definition for
// the runner (a team value the runner may not report on is refused) and
// checks model values against the runner's own data.
const (
	// ParameterTeam asks for the team of a team-scoped report (team_id).
	ParameterTeam = "team"
	// ParameterModel asks for the models the report is filtered to (the
	// model filter).
	ParameterModel = "model"
	// ParameterPeriod asks for the period (and custom start/end).
	ParameterPeriod = "period"
)

const parameterIDs = ParameterTeam + " " + ParameterModel + " " + ParameterPeriod

// ParameterMaxModels bounds the models one run may be filtered to.
const ParameterMaxModels = 50

// ParameterValues are one run's (or one schedule's) answers.
type ParameterValues struct {
	TeamID string   `json:"team_id,omitempty"`
	Models []string `json:"models,omitempty"`
	Period string   `json:"period,omitempty"`
	Start  string   `json:"start,omitempty"`
	End    string   `json:"end,omitempty"`
}

// Empty reports no value is set.
func (v ParameterValues) Empty() bool {
	return v.TeamID == "" && len(v.Models) == 0 && v.Period == "" && v.Start == "" && v.End == ""
}

func validateParameters(d Definition) error {
	seen := map[string]bool{}
	for _, p := range d.Parameters {
		if !contains(parameterIDs, p) || seen[p] {
			return fmt.Errorf("unknown or duplicate parameter %q", p)
		}
		seen[p] = true
	}
	if seen[ParameterTeam] && d.Scope != "team" {
		return fmt.Errorf("a team parameter needs a team-scoped report")
	}
	return nil
}

// HasParameter reports whether d asks for p at run time.
func HasParameter(d Definition, p string) bool {
	for _, x := range d.Parameters {
		if x == p {
			return true
		}
	}
	return false
}

// ApplyParameters returns d with the runner's values: every parameter
// needs a value and values for fields d does not ask for are refused. The
// result is validated; scope authorization is the caller's.
func ApplyParameters(d Definition, v ParameterValues) (Definition, error) {
	if len(d.Parameters) == 0 {
		if v.Empty() {
			return d, nil
		}
		return d, fmt.Errorf("this report has no run-time parameters")
	}
	out := d
	out.Parameters = append([]string(nil), d.Parameters...)
	out.Filters = map[string][]string{}
	for k, vals := range d.Filters {
		out.Filters[k] = append([]string(nil), vals...)
	}
	if HasParameter(d, ParameterTeam) {
		if strings.TrimSpace(v.TeamID) == "" {
			return d, fmt.Errorf("choose a team")
		}
		out.TeamID = strings.TrimSpace(v.TeamID)
	} else if v.TeamID != "" {
		return d, fmt.Errorf("this report does not ask for a team")
	}
	if HasParameter(d, ParameterModel) {
		models := []string{}
		seen := map[string]bool{}
		for _, m := range v.Models {
			m = strings.TrimSpace(m)
			if m == "" || seen[m] {
				continue
			}
			if len(m) > 200 || strings.ContainsRune(m, 0) {
				return d, fmt.Errorf("invalid model value")
			}
			seen[m] = true
			models = append(models, m)
		}
		if len(models) == 0 {
			return d, fmt.Errorf("choose at least one model")
		}
		if len(models) > ParameterMaxModels {
			return d, fmt.Errorf("choose at most %d models", ParameterMaxModels)
		}
		out.Filters["model"] = models
	} else if len(v.Models) > 0 {
		return d, fmt.Errorf("this report does not ask for models")
	}
	if HasParameter(d, ParameterPeriod) {
		if !contains(Periods, v.Period) {
			return d, fmt.Errorf("choose a period")
		}
		out.Period, out.Start, out.End, out.SourcePeriod = v.Period, "", "", ""
		if v.Period == "custom" {
			out.Start, out.End = v.Start, v.End
		} else if v.Start != "" || v.End != "" {
			return d, fmt.Errorf("start and end are only used with a custom period")
		}
		if out.Precision == PrecisionExact && exactWindowOK(out) != nil {
			return d, exactWindowOK(out)
		}
	} else if v.Period != "" || v.Start != "" || v.End != "" {
		return d, fmt.Errorf("this report does not ask for a period")
	}
	if err := Validate(out); err != nil {
		return d, err
	}
	return out, nil
}
