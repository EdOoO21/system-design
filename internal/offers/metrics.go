package offers

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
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

func newMetrics(snapshot func() *config) *metrics {
	buckets := []float64{.001, .005, .01, .025, .05, .1, .2, .3, .5, .8, 1, 2, 5}
	m := &metrics{
		httpLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rental_http_duration_seconds", Help: "Time to handle an offer request.", Buckets: buckets,
		}, []string{"route", "status"}),
		sourceLatency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "rental_source_duration_seconds", Help: "Time to read and validate an information source response.", Buckets: buckets,
		}, []string{"source", "result"}),
		cache: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "rental_tariff_cache_total", Help: "Tariff cache lookups by outcome.",
		}, []string{"kind"}),
		fallback: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "rental_user_fallback_total", Help: "Quotes priced without an available user profile.",
		}),
		defaultQuotes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "rental_config_defaults_quotes_total", Help: "Quote calculations started with default configuration.",
		}),
	}
	for _, kind := range []string{"hit", "miss", "expiry"} {
		m.cache.WithLabelValues(kind)
	}
	registry := prometheus.NewRegistry()
	registry.MustRegister(m.httpLatency, m.sourceLatency, m.cache, m.fallback, m.defaultQuotes,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "rental_config_age_seconds", Help: "Age of the active configuration snapshot, including cold-start defaults.",
		}, func() float64 { return time.Since(snapshot().loadedAt).Seconds() }),
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "rental_config_defaults", Help: "Whether the process is using the cold-start defaults.",
		}, func() float64 {
			if snapshot().defaults {
				return 1
			}
			return 0
		}),
	)
	m.handler = promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
	return m
}

func (m *metrics) observeSource(source string, success bool, elapsed time.Duration) {
	m.sourceLatency.WithLabelValues(source, strconv.FormatBool(success)).Observe(elapsed.Seconds())
}

func (s *Service) observeOffer(status int, elapsed time.Duration) {
	s.metrics.httpLatency.WithLabelValues("POST /offers", strconv.Itoa(status)).Observe(elapsed.Seconds())
}

// Metrics serves Prometheus metrics for this API instance.
func (s *Service) Metrics(w http.ResponseWriter, r *http.Request) {
	s.metrics.handler.ServeHTTP(w, r)
}
