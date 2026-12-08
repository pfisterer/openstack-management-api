package webserver

import (
	"context"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/promtext"
	"github.com/pfisterer/openstack-management-api/internal/metrics"
)

// MetricsRouter serves GET /metrics in the Prometheus text format: the reconciler's last run (when it ended, whether it failed, what it counted), the figures of the budgets and the panics recovered in the background loops. rec is nil when the reconciler is switched off.
//
// Its own listener (METRICS_BIND), without a token, as in the AI service: the ingress points at the API's port only, so the page is not reachable from outside the cluster. The series carry counts, a time and the budgets' figures labelled by budget and resource id, nothing about a person or a project.
//
// budgets are the figures of the budgets (tree.Service.BudgetFigures), read at most once a minute (budgetFiguresTTL) however often or by how many the page is scraped; nil leaves them out.
func MetricsRouter(rec ReconcilerAPI, enabled bool, budgets BudgetFigures) *gin.Engine {
	r := gin.New()
	r.Use(gin.Recovery())
	var cache *promtext.Cache
	if budgets != nil {
		cache = promtext.NewCache(budgetFiguresTTL, func(ctx context.Context) ([]byte, error) {
			figures, err := budgets(ctx)
			if err != nil {
				return nil, err
			}
			var w promtext.Writer
			metrics.WriteBudgets(&w, figures, false)
			return w.Bytes(), nil
		})
	}
	r.GET("/metrics", func(c *gin.Context) {
		var w promtext.Writer
		metrics.Write(&w, reconcilerRun(rec, enabled))
		if cache != nil {
			ctx, cancel := context.WithTimeout(c.Request.Context(), budgetFiguresTimeout)
			page, err := cache.Get(ctx)
			cancel()
			if err != nil {
				metrics.WriteBudgets(&w, nil, true)
			} else {
				w.Write(page)
			}
		}
		c.Data(http.StatusOK, "text/plain; version=0.0.4; charset=utf-8", w.Bytes())
	})
	return r
}

// BudgetFigures reads the figures of every budget for the metrics.
type BudgetFigures func(ctx context.Context) ([]metrics.Budget, error)

// budgetFiguresTTL is how long the budgets' figures are kept: reading them walks the whole tree, and consumption changes with the AI service's sync (every few minutes) anyway.
const budgetFiguresTTL = time.Minute

// budgetFiguresTimeout bounds reading them during a scrape.
const budgetFiguresTimeout = 20 * time.Second

// reconcilerRun is what the metrics show of the reconciler; nil without one.
func reconcilerRun(rec ReconcilerAPI, enabled bool) *metrics.Run {
	if !enabled {
		return nil
	}
	run := &metrics.Run{Enabled: true}
	if rec == nil || !rec.Ready() {
		return run
	}
	st := rec.GetStatus()
	run.Connected = true
	if !st.LastRunAt.IsZero() {
		run.LastRunUnix = float64(st.LastRunAt.Unix())
	}
	run.LastFailed = st.LastError != ""
	run.Counts = st.Counters
	return run
}
