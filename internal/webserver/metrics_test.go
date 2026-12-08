package webserver_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/metrics"
	"github.com/pfisterer/openstack-management-api/internal/provider/openstack/reconciler"
	"github.com/pfisterer/openstack-management-api/internal/webserver"
)

func scrape(t *testing.T, rec webserver.ReconcilerAPI, enabled bool) string {
	t.Helper()
	return scrapeWith(t, rec, enabled, nil)
}

func scrapeWith(t *testing.T, rec webserver.ReconcilerAPI, enabled bool, budgets webserver.BudgetFigures) string {
	t.Helper()
	w := httptest.NewRecorder()
	webserver.MetricsRouter(rec, enabled, budgets).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("scrape: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	return w.Body.String()
}

func TestMetrics(t *testing.T) {
	at := time.Unix(1_800_000_000, 0)
	rec := &fakeReconciler{status: reconciler.Status{LastRunAt: at, LastError: "keystone down", Counters: reconciler.Counters{ProjectsSynced: 7, ServersShelved: 2, PurgesPending: 5}}}
	out := scrape(t, rec, true)
	for _, want := range []string{
		"osmgt_reconciler_enabled 1\n",
		"osmgt_reconciler_connected 1\n",
		"osmgt_reconciler_last_run_timestamp_seconds 1800000000\n",
		"osmgt_reconciler_last_run_failed 1\n",
		"osmgt_reconciler_last_run_projects_synced 7\n",
		"osmgt_reconciler_last_run_servers_shelved 2\n",
		"# TYPE osmgt_loop_panics_total counter\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "purges_pending") {
		t.Errorf("a count that is not part of the status was written:\n%s", out)
	}

	connecting := scrape(t, &fakeReconciler{notReady: true}, true)
	if !strings.Contains(connecting, "osmgt_reconciler_connected 0\n") || !strings.Contains(connecting, "osmgt_reconciler_last_run_timestamp_seconds 0\n") {
		t.Errorf("a reconciler still connecting:\n%s", connecting)
	}
	if off := scrape(t, nil, false); strings.Contains(off, "osmgt_reconciler") {
		t.Errorf("a reconciler switched off has no series:\n%s", off)
	}
}

// The budgets' figures: consumed and limit per consumption resource, granted and limit per allocation resource, labelled by budget and resource only; an unlimited limit has no series; a failed read is a series of its own.
func TestMetrics_Budgets(t *testing.T) {
	figures := []metrics.Budget{
		{BudgetID: "b_students", Resource: "llm-mtokens", Consumption: true, Value: 41, Limit: 50},
		{BudgetID: "b_students", Resource: "cores", Value: 3, Limit: 4},
		{BudgetID: "root", Resource: "llm-mtokens", Consumption: true, Value: 41, Limit: -1},
	}
	out := scrapeWith(t, nil, false, func(context.Context) ([]metrics.Budget, error) { return figures, nil })
	for _, want := range []string{
		"osmgt_budget_figures_failed 0\n",
		`osmgt_budget_consumed{budget="b_students",resource="llm-mtokens"} 41` + "\n",
		`osmgt_budget_consumption_limit{budget="b_students",resource="llm-mtokens"} 50` + "\n",
		`osmgt_budget_consumed{budget="root",resource="llm-mtokens"} 41` + "\n",
		`osmgt_budget_granted{budget="b_students",resource="cores"} 3` + "\n",
		`osmgt_budget_limit{budget="b_students",resource="cores"} 4` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	for _, unwanted := range []string{`osmgt_budget_consumption_limit{budget="root"`, `osmgt_budget_granted{budget="b_students",resource="llm-mtokens"}`, `osmgt_budget_consumed{budget="b_students",resource="cores"}`} {
		if strings.Contains(out, unwanted) {
			t.Errorf("unexpected %q in\n%s", unwanted, out)
		}
	}
	failed := scrapeWith(t, nil, false, func(context.Context) ([]metrics.Budget, error) { return nil, errors.New("db down") })
	if !strings.Contains(failed, "osmgt_budget_figures_failed 1\n") || strings.Contains(failed, "osmgt_budget_consumed{") {
		t.Errorf("a failed read:\n%s", failed)
	}
}
