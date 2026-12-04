package sessionpostgres

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

type queryMetrics struct {
	duration *prometheus.HistogramVec
}

type queryStartKey struct{}

func (m queryMetrics) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, queryStartKey{}, time.Now())
}

func (m queryMetrics) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	started, ok := ctx.Value(queryStartKey{}).(time.Time)
	if !ok {
		return
	}
	outcome := "success"
	if data.Err != nil {
		outcome = "error"
	}
	m.duration.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
}

func (s *Repository) Metrics() prometheus.Collector {
	registry := prometheus.NewRegistry()
	registry.MustRegister(s.queryDuration, collectors.NewDBStatsCollector(s.db, "fatsecret"))

	return registry
}
