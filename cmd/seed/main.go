// Command seed creates the sample event and its seat inventory. Dev only.
//
// It connects as the admin user and writes to both services' schemas. That
// crosses the service boundary on purpose: in production, booking would create
// inventory when it receives an "event created" message.
//
// It is safe to re-run. Pass -reset to wipe all data first, including bookings,
// and -seats to size the venue (the load test seeds 2,000).
// Run it after both services' migrations. Redis seat state isn't seeded: booking
// rebuilds it from Postgres on first use (make reset also clears it).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	eventName = "The Goroutines: Live"
	venue     = "Demo Arena"
	// The venue's shape: rows of 20 seats, sections of 10 rows (200 seats),
	// numbered from 101 like an arena.
	seatsPerRow     = 20
	seatsPerSection = 200
)

func main() {
	reset := flag.Bool("reset", false, "delete all events, seats, and bookings first")
	seats := flag.Int("seats", 100, "number of seats in the venue")
	flag.Parse()
	if *seats < 1 {
		slog.Error("seed failed", "error", "-seats must be at least 1")
		os.Exit(1)
	}

	if err := run(context.Background(), os.Getenv("DATABASE_URL"), *reset, *seats); err != nil {
		slog.Error("seed failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, databaseURL string, reset bool, seats int) error {
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	// One transaction, so an event can never exist without its seats.
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if reset {
			_, err := tx.Exec(ctx, `TRUNCATE event.events, booking.seats, booking.bookings RESTART IDENTITY`)
			if err != nil {
				return fmt.Errorf("reset: %w", err)
			}
		}

		var exists bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM event.events WHERE name = $1)`, eventName).Scan(&exists)
		if err != nil {
			return fmt.Errorf("check event: %w", err)
		}
		if exists {
			slog.Info("already seeded", "event", eventName)
			return nil
		}

		var eventID int64
		startsAt := time.Date(2027, time.March, 1, 20, 0, 0, 0, time.UTC)
		err = tx.QueryRow(ctx, `
			INSERT INTO event.events (name, venue, starts_at)
			VALUES ($1, $2, $3)
			RETURNING id`, eventName, venue, startsAt).Scan(&eventID)
		if err != nil {
			return fmt.Errorf("insert event: %w", err)
		}

		// Seats fill sections front to back, so idx order runs from the best
		// seats to the worst. Prices fall in four tiers by that order; the top
		// 10% (the most expensive) are the "hot" seats the load test targets.
		tag, err := tx.Exec(ctx, `
			INSERT INTO booking.seats (event_id, idx, section, row, number, price_cents)
			SELECT $1::bigint,
			       i,
			       (101 + i / $3::int)::text,
			       (i % $3::int / $4::int + 1)::text,
			       i % $4::int + 1,
			       CASE
			           WHEN i < $2::int * 0.10 THEN 25000
			           WHEN i < $2::int * 0.35 THEN 15000
			           WHEN i < $2::int * 0.65 THEN 9000
			           ELSE 5000
			       END
			FROM generate_series(0, $2::int - 1) AS i`,
			eventID, seats, seatsPerSection, seatsPerRow)
		if err != nil {
			return fmt.Errorf("insert seats: %w", err)
		}
		slog.Info("seeded", "event", eventName, "event_id", eventID, "seats", tag.RowsAffected())
		return nil
	})
}
