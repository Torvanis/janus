package reporting

import "time"

// SummaryTotal is one headline figure, already formatted for reading.
type SummaryTotal struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
}

// DeliverySummary is the short form of a result used by scheduled delivery
// (email body, Slack, Teams, JSON webhooks): the report name, the period,
// up to a few headline totals and how fresh the data is.
type DeliverySummary struct {
	Name        string         `json:"name"`
	Period      string         `json:"period"`
	Totals      []SummaryTotal `json:"totals"`
	DataThrough string         `json:"data_through"`
}

// Summarize returns the delivery summary of a result with at most max
// headline totals (the same order as the PDF headline).
func Summarize(r Result, max int) DeliverySummary {
	name := r.Definition.Name
	if name == "" {
		name = "Report"
	}
	out := DeliverySummary{Name: name, Period: periodText(r), Totals: []SummaryTotal{}}
	totals := headlineTotals(r)
	for _, k := range headlineKeys(totals, max) {
		col := Column{Key: k, Label: label(k), Unit: metricUnit(k)}
		for _, c := range r.Columns {
			if c.Key == k {
				col = c
				if col.Unit == "" {
					col.Unit = metricUnit(k)
				}
				break
			}
		}
		out.Totals = append(out.Totals, SummaryTotal{Key: k, Label: columnTitle(col), Value: formatValue(totals[k], col.valueUnit())})
	}
	var through time.Time
	if r.DataAsOf != nil {
		through = *r.DataAsOf
	} else {
		through = r.DataCutoff
	}
	if !through.IsZero() {
		out.DataThrough = through.In(reportLocation(r)).Format("Jan 2, 2006 15:04 MST")
	}
	return out
}
