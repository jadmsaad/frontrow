// Command booking-api serves seat maps and orders.
//
// Besides the shared settings (see internal/service), it reads:
//
//	HOLD_TTL     how long a buyer has to confirm (default 10m)
//	HOLD_GRACE   how much longer the lock lives than that deadline (default 1m)
//
// Load tests shorten both to compress an on-sale into minutes.
package main

import (
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"ticketmaster-mvp/internal/service"
	"ticketmaster-mvp/services/booking/internal/booking"
	"ticketmaster-mvp/services/booking/internal/httpapi"
	"ticketmaster-mvp/services/booking/internal/postgres"
	"ticketmaster-mvp/services/booking/internal/redis"
	"ticketmaster-mvp/services/booking/migrations"
)

// main is the composition root: it builds the adapters and hands them to the
// domain service and the handler, which only know them through interfaces.
func main() {
	policy, err := holdPolicyFromEnv()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	service.Main(service.Config{
		Name:       "booking-api",
		Migrations: migrations.FS,
		Redis:      true,
		Routes: func(mux *http.ServeMux, deps service.Deps) {
			store := postgres.NewStore(deps.Pool)
			orders := booking.NewService(redis.NewSeatState(deps.Redis), store, policy)
			httpapi.NewHandler(store, orders).Register(mux)
		},
	})
}

// holdPolicyFromEnv starts from the production policy and overrides each part
// that's set in the environment.
func holdPolicyFromEnv() (booking.HoldPolicy, error) {
	policy := booking.DefaultHoldPolicy
	for name, field := range map[string]*time.Duration{"HOLD_TTL": &policy.TTL, "HOLD_GRACE": &policy.Grace} {
		v := os.Getenv(name)
		if v == "" {
			continue
		}
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return booking.HoldPolicy{}, fmt.Errorf("%s must be a positive duration such as 45s, got %q", name, v)
		}
		*field = d
	}
	return policy, nil
}
