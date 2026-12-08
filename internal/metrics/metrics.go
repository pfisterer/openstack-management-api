// Package metrics is what GET /metrics shows (golib's promtext, the Prometheus text format by hand): the reconciler's last run and its counts, the figures of the budgets, and the panics recovered in the background loops.
package metrics

import (
	"reflect"
	"strings"
	"unicode"

	"github.com/pfisterer/cloud-self-service-golib/loop"
	"github.com/pfisterer/cloud-self-service-golib/promtext"
	"go.uber.org/zap"
)

// LoopPanics counts the panics recovered in a background loop, per loop.
var LoopPanics = promtext.NewCounterVec("osmgt_loop_panics_total", "Panics recovered in a background loop of the OpenStack management API, per loop; the loop went on at its next tick.", "loop")

// Loop is the loop.Options of a named background loop: its log, and a panic counted in LoopPanics. The loop's series exists from the start at 0, so an alert on increase() sees the first panic.
func Loop(name string, log *zap.SugaredLogger) loop.Options {
	LoopPanics.Init(name)
	return loop.Options{Name: name, Log: log, OnPanic: func(any, []byte) { LoopPanics.Inc(name) }}
}

// Run is what the page shows of the reconciler's last run.
type Run struct {
	// Enabled: the reconciler is switched on; Connected: it has an OpenStack connection (it retries while not).
	Enabled, Connected bool
	// LastRunUnix is when the last run ended, 0 = none yet; LastFailed: it ended with an error.
	LastRunUnix float64
	LastFailed  bool
	// Counts are the counters of the last successful run (reconciler.Counters), any struct of int fields; each becomes a gauge osmgt_reconciler_last_run_<json name>.
	Counts any
}

// Write writes the reconciler's gauges (when run is not nil) and the loop panics.
func Write(w *promtext.Writer, run *Run) {
	if run != nil {
		gauge(w, "osmgt_reconciler_enabled", "1 when the reconciler is switched on (RECONCILER_ENABLED).", run.Enabled)
		gauge(w, "osmgt_reconciler_connected", "1 when the reconciler has a connection to OpenStack; it keeps retrying while 0.", run.Connected)
		w.Header("osmgt_reconciler_last_run_timestamp_seconds", "gauge", "When the reconciler's last run ended (Unix time); 0 before the first.")
		w.Sample("osmgt_reconciler_last_run_timestamp_seconds", run.LastRunUnix)
		gauge(w, "osmgt_reconciler_last_run_failed", "1 when the reconciler's last run ended with an error (the status page and the log say which).", run.LastFailed)
		writeCounts(w, run.Counts)
	}
	LoopPanics.WriteTo(w)
}

func gauge(w *promtext.Writer, name, help string, v bool) {
	w.Header(name, "gauge", help)
	f := 0.0
	if v {
		f = 1
	}
	w.Sample(name, f)
}

// writeCounts writes every int field of counts with a JSON name as a gauge; fields tagged "-" are left out.
func writeCounts(w *promtext.Writer, counts any) {
	v := reflect.Indirect(reflect.ValueOf(counts))
	if !v.IsValid() || v.Kind() != reflect.Struct {
		return
	}
	for i := range v.NumField() {
		f := v.Type().Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if !f.IsExported() || name == "" || name == "-" || !v.Field(i).CanInt() {
			continue
		}
		metric := "osmgt_reconciler_last_run_" + name
		w.Header(metric, "gauge", "What the reconciler's last successful run counted: "+words(f.Name)+".")
		w.Sample(metric, float64(v.Field(i).Int()))
	}
}

// words is a field name in words: ProjectsSynced → projects synced.
func words(name string) string {
	var b strings.Builder
	for i, r := range name {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte(' ')
			}
			r = unicode.ToLower(r)
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Budget is one budget's figure of one resource (tree.BudgetFigure): for a consumption resource what the projects below consumed in the window, for one accounted by allocation what is granted below it; Limit -1 is unlimited.
type Budget struct {
	BudgetID    string
	Resource    string
	Consumption bool
	Value       int
	Limit       int
}

// The budget families. Labels are the budget's id and the resource's id only: nothing about a person or a project, and no name that changes (a renamed budget keeps its series).
const (
	budgetConsumed         = "osmgt_budget_consumed"
	budgetConsumptionLimit = "osmgt_budget_consumption_limit"
	budgetGranted          = "osmgt_budget_granted"
	budgetLimit            = "osmgt_budget_limit"
	budgetFiguresFailed    = "osmgt_budget_figures_failed"
)

// WriteBudgets writes the budgets' figures: per budget and consumption resource what was consumed in the window and the limit (osmgt_budget_consumed, osmgt_budget_consumption_limit: warn at 0.8 of it, alarm at 1, when the projects below are stopped), per budget and resource accounted by allocation what is granted and the limit (osmgt_budget_granted, osmgt_budget_limit). An unlimited limit has no series, so a ratio is only formed where there is a limit. failed is written as osmgt_budget_figures_failed (1 when the tree could not be read; the other families are then empty).
func WriteBudgets(w *promtext.Writer, budgets []Budget, failed bool) {
	gauge(w, budgetFiguresFailed, "1 when the figures of the budgets could not be read at the last scrape (the log says why).", failed)
	families := []struct {
		name, help  string
		consumption bool
		limit       bool
	}{
		{budgetConsumed, "What the projects below the budget consumed in the current window of a resource accounted by consumption (e.g. llm-mtokens), in the resource's unit; a project paid by several budgets counts in proportion to its part of the limit.", true, false},
		{budgetConsumptionLimit, "The budget's limit of a resource accounted by consumption: once consumed reaches it, every project below stops until the window moves on. No series when unlimited.", true, true},
		{budgetGranted, "What is granted below the budget of a resource accounted by allocation (charged, as the budget's usage), in the resource's unit.", false, false},
		{budgetLimit, "The budget's limit of a resource accounted by allocation. No series when unlimited.", false, true},
	}
	for _, f := range families {
		w.Header(f.name, "gauge", f.help)
		for _, b := range budgets {
			if b.Consumption != f.consumption {
				continue
			}
			v := b.Value
			if f.limit {
				if b.Limit < 0 {
					continue
				}
				v = b.Limit
			}
			w.Sample(f.name, float64(v), "budget", b.BudgetID, "resource", b.Resource)
		}
	}
}
