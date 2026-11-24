package offers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type metrics struct {
	httpLatency   *prometheus.HistogramVec
	sourceLatency *prometheus.HistogramVec
	cache         *prometheus.CounterVec
	fallback      prometheus.Counter
	defaultQuotes prometheus.Counter
	handler       http.Handler
}

func newMetrics(snapshot func() *config, db *pgxpool.Pool) *metrics {
	registry := prometheus.NewRegistry()
	factory := promauto.With(registry)
	buckets := []float64{.001, .005, .01, .025, .05, .1, .2, .3, .5, .8, 1, 2, 5}
	m := &metrics{
		httpLatency: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rental_http_duration_seconds", Help: "Time to handle a rental API request.", Buckets: buckets,
		}, []string{"route", "status"}),
		sourceLatency: factory.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rental_source_duration_seconds", Help: "Time to read and validate an information source response.", Buckets: buckets,
		}, []string{"source", "result"}),
		cache: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "rental_tariff_cache_total", Help: "Tariff cache lookups by outcome.",
		}, []string{"kind"}),
		fallback: factory.NewCounter(prometheus.CounterOpts{
			Name: "rental_user_fallback_total", Help: "Quotes priced without an available user profile.",
		}),
		defaultQuotes: factory.NewCounter(prometheus.CounterOpts{
			Name: "rental_config_defaults_quotes_total", Help: "Quote calculations started with default configuration.",
		}),
		handler: promhttp.HandlerFor(registry, promhttp.HandlerOpts{}),
	}
	for _, kind := range []string{"hit", "miss", "expiry"} {
		m.cache.WithLabelValues(kind)
	}
	factory.NewCounterFunc(prometheus.CounterOpts{
		Name: "rental_api_db_pool_wait_seconds_total", Help: "Cumulative seconds spent waiting for successful acquisitions from an empty API pool.",
	}, func() float64 { return db.Stat().EmptyAcquireWaitTime().Seconds() })
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "rental_config_age_seconds", Help: "Age of the active configuration snapshot, including cold-start defaults.",
	}, func() float64 { return time.Since(snapshot().loadedAt).Seconds() })
	factory.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "rental_config_defaults", Help: "Whether the process is using the cold-start defaults.",
	}, func() float64 {
		if snapshot().defaults {
			return 1
		}
		return 0
	})
	return m
}

func (m *metrics) observeSource(source string, success bool, elapsed time.Duration) {
	m.sourceLatency.WithLabelValues(source, strconv.FormatBool(success)).Observe(elapsed.Seconds())
}

func (s *Service) ObserveHTTP(route string, status int, elapsed time.Duration) {
	s.metrics.httpLatency.WithLabelValues(route, strconv.Itoa(status)).Observe(elapsed.Seconds())
}

// Metrics serves Prometheus metrics for this API instance.
func (s *Service) Metrics(w http.ResponseWriter, r *http.Request) {
	s.metrics.handler.ServeHTTP(w, r)
}
