package offers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/EdOoO21/system-design/internal/platform"
	lru "github.com/hashicorp/golang-lru/v2"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
)

const sourceTimeout = 300 * time.Millisecond

var (
	errTariff  = errors.New("zone tariff unavailable")
	errScooter = errors.New("scooter data unavailable")
)

type config struct {
	Surge    string `json:"surge"`
	Discount string `json:"low_charge_discount"`
	TTL      int64  `json:"tariff_cache_ttl_seconds"`

	loadedAt time.Time
	defaults bool
}

func (c *config) valid(_ string) bool {
	_, _, err := factors(c.Surge, c.Discount)
	return err == nil && c.TTL > 0 && c.TTL <= math.MaxInt64/int64(time.Second)
}

type scooter struct {
	ID     string `json:"id"`
	Zone   string `json:"zone_id"`
	Charge *int   `json:"charge"`
}

func (s *scooter) valid(id string) bool {
	return s.ID == id && platform.ValidLabel(s.Zone) && s.Charge != nil && *s.Charge >= 0 && *s.Charge <= 100
}

type user struct {
	ID         string `json:"id"`
	Subscribed *bool  `json:"has_subscription"`
	Trusted    *bool  `json:"trusted"`
}

func (u *user) valid(id string) bool {
	return u.ID == id && u.Subscribed != nil && u.Trusted != nil
}

type tariff struct {
	ID      string `json:"id"`
	Minute  *int64 `json:"price_per_minute"`
	Unlock  *int64 `json:"price_unlock"`
	Deposit *int64 `json:"default_deposit"`
}

func (t *tariff) valid(id string) bool {
	return t.ID == id && t.Minute != nil && t.Unlock != nil && t.Deposit != nil &&
		*t.Minute >= 0 && *t.Unlock >= 0 && *t.Deposit >= 0
}

type entry struct {
	tariff tariff
	loaded time.Time
}

// Service owns the offer store and the source state for one API process.
type Service struct {
	db       *pgxpool.Pool
	base     string
	client   *http.Client
	config   atomic.Pointer[config]
	cache    *lru.Cache[string, entry]
	group    singleflight.Group
	lifetime context.Context
	metrics  *metrics
}

// New loads the initial configuration and refreshes it until ctx is canceled.
func New(ctx context.Context, db *pgxpool.Pool, sourcesURL string) *Service {
	cache, _ := lru.New[string, entry](1000)
	s := &Service{
		db: db, base: strings.TrimRight(sourcesURL, "/"), cache: cache, lifetime: ctx,
		client: &http.Client{
			Timeout: sourceTimeout,
			// A GET on a reused connection can be replayed by http.Transport.
			Transport:     &http.Transport{DisableKeepAlives: true},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	s.config.Store(&config{Surge: "1", Discount: "1", TTL: 600, loadedAt: time.Now(), defaults: true})
	s.metrics = newMetrics(s.config.Load, db)
	s.refresh(ctx)
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.refresh(ctx)
			}
		}
	}()
	return s
}

type sourceData interface{ valid(id string) bool }

func (s *Service) read(ctx context.Context, name, path, id string, out sourceData) (ok bool) {
	start := time.Now()
	defer func() { s.metrics.observeSource(name, ok, time.Since(start)) }()
	addr := s.base + path
	if id != "" {
		addr += "?id=" + url.QueryEscape(id)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return false
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	const maxResponse = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse || !utf8.Valid(body) {
		return false
	}
	return json.Unmarshal(body, out) == nil && out.valid(id)
}

func (s *Service) refresh(ctx context.Context) {
	var c config
	if s.read(ctx, "configs", "/configs", "", &c) {
		c.loadedAt = time.Now()
		s.config.Store(&c)
	}
}

func (s *Service) zone(ctx context.Context, id string, ttl time.Duration) (tariff, error) {
	if err := ctx.Err(); err != nil {
		return tariff{}, err
	}
	cached, found := s.cache.Get(id)
	switch {
	case !found:
		s.metrics.cache.WithLabelValues("miss").Inc()
	case time.Since(cached.loaded) < ttl:
		s.metrics.cache.WithLabelValues("hit").Inc()
		return cached.tariff, nil
	default:
		s.metrics.cache.WithLabelValues("expiry").Inc()
	}
	// Each waiter can leave independently. The upstream call is bounded by the
	// service lifetime and the HTTP timeout, even if the first waiter disconnects.
	call := s.group.DoChan(id, func() (any, error) {
		if latest, ok := s.cache.Peek(id); ok && time.Since(latest.loaded) < ttl {
			return latest.tariff, nil
		}
		var t tariff
		if !s.read(s.lifetime, "tariff-zones", "/tariff-zone-data", id, &t) {
			return nil, errTariff
		}
		s.cache.Add(id, entry{t, time.Now()})
		return t, nil
	})
	select {
	case <-ctx.Done():
		return tariff{}, ctx.Err()
	case result := <-call:
		if result.Err != nil {
			return tariff{}, result.Err
		}
		return result.Val.(tariff), nil
	}
}

func (s *Service) quote(ctx context.Context, userID, scooterID string) (Offer, error) {
	c := s.config.Load()
	if c.defaults {
		s.metrics.defaultQuotes.Inc()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var u user
	profileReady := make(chan bool, 1)
	go func() {
		profileReady <- s.read(ctx, "users", "/user-profile", userID, &u)
	}()
	var sc scooter
	if !s.read(ctx, "scooters", "/scooter-data", scooterID, &sc) {
		return Offer{}, errScooter
	}
	t, err := s.zone(ctx, sc.Zone, time.Duration(c.TTL)*time.Second)
	if err != nil {
		return Offer{}, err
	}
	profileOK := <-profileReady
	if err := ctx.Err(); err != nil {
		return Offer{}, err
	}
	minute, unlock, deposit, err := Price(*t.Minute, *t.Unlock, *t.Deposit, *sc.Charge,
		c.Surge, c.Discount, profileOK && *u.Subscribed, profileOK && *u.Trusted)
	if err != nil {
		return Offer{}, errTariff
	}
	if !profileOK {
		s.metrics.fallback.Inc()
	}
	return Offer{
		ScooterID: scooterID, ZoneID: sc.Zone, PricePerMinute: minute,
		PriceUnlock: unlock, Deposit: deposit, UserFallback: !profileOK,
	}, nil
}
