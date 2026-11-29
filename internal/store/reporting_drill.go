package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/torvanis/janus/internal/reporting"
)

// Report drill-down (P2c): a derived run narrows a completed run to one
// value of one dimension and groups the rest by another dimension. Each
// derived run keeps its whole path (from the report it started at), so the
// breadcrumbs survive a reload and the purge of an earlier level.
var reportDrillMigration = migration{name: "0103_report_drill", stmt: []string{
	// The run this one was drilled from ('' = not a drill-down).
	`ALTER TABLE report_run ADD COLUMN parent_run_id TEXT NOT NULL DEFAULT ''`,
	// ReportDrill as JSON ('' = not a drill-down).
	`ALTER TABLE report_run ADD COLUMN drill_json TEXT NOT NULL DEFAULT ''`,
}}

// reportRunDrillColumns are the 0103 run columns (after the ops columns).
const reportRunDrillColumns = `parent_run_id,drill_json`

// ReportDrillStep is one level of a drill-down path: the run it produced,
// the dimension value it narrowed to and the grouping it chose next.
type ReportDrillStep struct {
	RunID         string `json:"run_id"`
	Dimension     string `json:"dimension"`
	Value         string `json:"value"`
	Label         string `json:"label"`
	NextDimension string `json:"next_dimension"`
}

// ReportDrill is a derived run's drill-down path. RootRunID and RootName
// name the run the path started at; Path holds one step per level, the
// last one being this run's.
type ReportDrill struct {
	ParentRunID string            `json:"parent_run_id"`
	RootRunID   string            `json:"root_run_id"`
	RootName    string            `json:"root_name"`
	Path        []ReportDrillStep `json:"path"`
}

// ErrReportDrillDepth means the parent is already at reporting.DrillMaxDepth.
var ErrReportDrillDepth = errors.New("report drill-down too deep")

// NextReportDrill is the path of a run drilled from parent with step.
func NextReportDrill(parent *ReportRun, step ReportDrillStep) (*ReportDrill, error) {
	if parent == nil {
		return nil, errReportInvalid
	}
	out := &ReportDrill{ParentRunID: parent.ID, RootRunID: parent.ID, RootName: parent.Definition.Name}
	if parent.Drill != nil {
		if len(parent.Drill.Path) >= reporting.DrillMaxDepth {
			return nil, ErrReportDrillDepth
		}
		out.RootRunID, out.RootName = parent.Drill.RootRunID, parent.Drill.RootName
		out.Path = append(out.Path, parent.Drill.Path...)
	}
	step.RunID = ""
	out.Path = append(out.Path, step)
	return out, nil
}

// EnqueueReportDrill is EnqueueReportLimited for a drill-down run: the run
// and its path are written in one transaction. drill's last step gets the
// new run's id. A retry passes the failed run's path to keep the crumbs.
func (s *Store) EnqueueReportDrill(ctx context.Context, ownerID, reportID string, d reporting.Definition, maxActive int, drill *ReportDrill) (*ReportRun, error) {
	if drill == nil || len(drill.Path) == 0 {
		return nil, errReportInvalid
	}
	return s.enqueueReportLimited(ctx, ownerID, reportID, d, maxActive, func(tx *Store, run *ReportRun) error {
		path := *drill
		path.Path = append([]ReportDrillStep(nil), drill.Path...)
		path.Path[len(path.Path)-1].RunID = run.ID
		b, err := json.Marshal(path)
		if err != nil {
			return errReportInvalid
		}
		if err := tx.exec(ctx, `UPDATE report_run SET parent_run_id=?,drill_json=? WHERE id=?`, path.ParentRunID, string(b), run.ID); err != nil {
			return err
		}
		run.Drill = &path
		return nil
	})
}

// scanReportDrill decodes drill_json; an empty value is not a drill-down.
func scanReportDrill(raw string) (*ReportDrill, error) {
	if raw == "" {
		return nil, nil
	}
	v := new(ReportDrill)
	if json.Unmarshal([]byte(raw), v) != nil {
		return nil, errReportStorage
	}
	return v, nil
}

var errReportDrillFound = errors.New("found")

// ReportRunDrillLabel finds value in dimension dim of one table of a
// completed run and returns its display label (the value itself when the
// table has none). ErrNotFound means the table holds no such row: a drill
// may only narrow to a value the run actually showed. The Other row of a
// TopN cap never matches.
func (s *Store) ReportRunDrillLabel(ctx context.Context, run *ReportRun, table, dim, value string) (string, error) {
	label := ""
	err := s.ReportRunTableRows(ctx, run, table, func(row reporting.Row) error {
		if row.Other || row.Dimensions[dim] != value {
			return nil
		}
		label = row.Dimensions[dim+"_label"]
		return errReportDrillFound
	})
	switch {
	case errors.Is(err, errReportDrillFound):
		if label == "" {
			label = value
		}
		return label, nil
	case err != nil:
		return "", err
	}
	return "", ErrNotFound
}
