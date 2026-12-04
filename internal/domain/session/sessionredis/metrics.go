package sessionredis

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
)

type commandMetrics struct {
	duration *prometheus.HistogramVec
}

func (m commandMetrics) DialHook(next redis.DialHook) redis.DialHook {
	return next
}

func (m commandMetrics) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) (err error) {
		started := time.Now()
		defer func() {
			m.observe(started, err)
		}()

		return next(ctx, cmd)
	}
}

func (m commandMetrics) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) (err error) {
		started := time.Now()
		defer func() {
			m.observe(started, err)
		}()

		return next(ctx, cmds)
	}
}

func (m commandMetrics) observe(started time.Time, err error) {
	outcome := "success"
	if err != nil && !errors.Is(err, redis.Nil) {
		outcome = "error"
	}
	m.duration.WithLabelValues(outcome).Observe(time.Since(started).Seconds())
}

func (r *Repository) Metrics() prometheus.Collector {
	registry := prometheus.NewRegistry()
	registry.MustRegister(r.commandDuration, prometheus.NewCounterFunc(prometheus.CounterOpts{
		Name: "fatsecret_mcp_redis_pool_timeouts_total",
		Help: "Redis connection pool acquisition timeouts.",
	}, func() float64 {
		return float64(r.client.PoolStats().Timeouts)
	}))

	return registry
}
