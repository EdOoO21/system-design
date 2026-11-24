package sources

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"strings"

	"github.com/EdOoO21/system-design/internal/platform"
)

func (f *Faults) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /admin/faults", f.Set)
	mux.HandleFunc("GET /scooter-data", f.source("scooters", scooter))
	mux.HandleFunc("GET /tariff-zone-data", f.source("tariff-zones", tariff))
	mux.HandleFunc("GET /user-profile", f.source("users", user))
	mux.HandleFunc("GET /configs", f.source("configs", func(string) any {
		return map[string]any{"surge": "1", "low_charge_discount": "0.8", "tariff_cache_ttl_seconds": 600}
	}))
}

func (f *Faults) source(source string, data func(id string) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if source != "configs" && !platform.ValidLabel(id) {
			reply(w, http.StatusBadRequest, map[string]string{"code": "INVALID_ID"})
			return
		}
		rule := f.rule(source)
		if !rule.wait(r.Context()) {
			return
		}
		if rule.fails() {
			reply(w, http.StatusServiceUnavailable, map[string]string{"code": "SOURCE_UNAVAILABLE"})
			return
		}
		reply(w, http.StatusOK, data(id))
	}
}

func scooter(id string) any {
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	value := hash.Sum32()
	return map[string]any{"id": id, "zone_id": fmt.Sprintf("zone-%02d", value%32), "charge": 20 + value%81}
}

func tariff(id string) any {
	return map[string]any{"id": id, "price_per_minute": 1800, "price_unlock": 4500, "default_deposit": 10_000}
}

func user(id string) any {
	return map[string]any{"id": id, "has_subscription": strings.HasPrefix(id, "subscriber-"), "trusted": strings.HasPrefix(id, "trusted-")}
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
