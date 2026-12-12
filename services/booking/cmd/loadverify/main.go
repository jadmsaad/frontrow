// Command loadverify checks a load test's outcome against the system's state.
// It runs after k6 and compares three sources of truth (step 4 of T4):
//
//	k6 outcomes (what buyers were told)   →  -outcomes file, one JSON object per line
//	Postgres    (what was sold)           →  -db
//	Redis       (what the seat map shows) →  -redis
//
// It waits for live holds to expire first, because Redis and Postgres
// legitimately differ while holds exist. It exits 1 if any critical check
// fails.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
	goredis "github.com/redis/go-redis/v9"

	"ticketmaster-mvp/services/booking/internal/booking"
	"ticketmaster-mvp/services/booking/internal/redis"
)

// outcome is one line k6 writes: "confirmed" when a buyer was told they got
// the seat, "unknown" when a confirm got no answer (timeout or network error).
type outcome struct {
	Kind  string `json:"kind"`
	Seat  int    `json:"seat"`
	User  string `json:"user"`
	Order string `json:"order"`
}

// booked is one booking row in Postgres.
type booked struct {
	Order string
	User  string
	Seat  int
}

func main() {
	outcomesPath := flag.String("outcomes", "", "k6 outcomes file (JSON lines)")
	dbURL := flag.String("db", "", "Postgres URL")
	redisURL := flag.String("redis", "", "Redis URL")
	eventID := flag.Int64("event", 1, "event ID")
	holdWait := flag.Duration("hold-wait", 3*time.Minute, "how long to wait for live holds to expire")
	flag.Parse()

	ok, err := run(context.Background(), *outcomesPath, *dbURL, *redisURL, *eventID, *holdWait)
	if err != nil {
		fmt.Fprintln(os.Stderr, "loadverify:", err)
		os.Exit(2)
	}
	if !ok {
		os.Exit(1)
	}
}

func run(ctx context.Context, outcomesPath, dbURL, redisURL string, eventID int64, holdWait time.Duration) (bool, error) {
	confirmed, unknown, err := readOutcomes(outcomesPath)
	if err != nil {
		return false, err
	}
	bookings, err := readBookings(ctx, dbURL, eventID)
	if err != nil {
		return false, err
	}
	sold, err := readSoldAfterHolds(ctx, redisURL, eventID, holdWait)
	if err != nil {
		return false, err
	}

	r := check(confirmed, unknown, bookings, sold)
	r.print()
	return r.ok(), nil
}

// readOutcomes splits k6's outcome lines into confirmed and unknown orders.
func readOutcomes(path string) (confirmed []outcome, unknown map[string]bool, err error) {
	// The path comes from the operator running the tool, not from a request.
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return nil, nil, fmt.Errorf("open outcomes: %w", err)
	}
	defer func() { _ = f.Close() }()

	unknown = make(map[string]bool)
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var o outcome
		// Skip anything that isn't an outcome (other console output).
		if json.Unmarshal(scanner.Bytes(), &o) != nil {
			continue
		}
		switch o.Kind {
		case "confirmed":
			confirmed = append(confirmed, o)
		case "unknown":
			unknown[o.Order] = true
		}
	}
	return confirmed, unknown, scanner.Err()
}

// readBookings returns every booking for the event, keyed by order ID. The
// query lives here rather than in booking's store: only this tool needs it.
func readBookings(ctx context.Context, dbURL string, eventID int64) (map[string]booked, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	defer func() { _ = conn.Close(ctx) }()

	rows, err := conn.Query(ctx, `
		SELECT b.order_id::text, b.user_id, s.idx
		FROM booking.bookings b
		JOIN booking.seats s ON s.id = b.seat_id
		WHERE s.event_id = $1`, eventID)
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (booked, error) {
		var b booked
		err := row.Scan(&b.Order, &b.User, &b.Seat)
		return b, err
	})
	if err != nil {
		return nil, fmt.Errorf("list bookings: %w", err)
	}
	byOrder := make(map[string]booked, len(all))
	for _, b := range all {
		byOrder[b.Order] = b
	}
	return byOrder, nil
}

// readSoldAfterHolds waits until no hold is live, then returns the seat
// count and the sold bitmap Redis shows, using booking's own Redis adapter.
func readSoldAfterHolds(ctx context.Context, redisURL string, eventID int64, wait time.Duration) (booking.Availability, error) {
	opts, err := goredis.ParseURL(redisURL)
	if err != nil {
		return booking.Availability{}, fmt.Errorf("parse redis url: %w", err)
	}
	rdb := goredis.NewClient(opts)
	defer func() { _ = rdb.Close() }()
	state := redis.NewSeatState(rdb)

	deadline := time.Now().Add(wait)
	for {
		a, err := state.Availability(ctx, eventID)
		if errors.Is(err, booking.ErrInventoryMissing) {
			return booking.Availability{}, errors.New("redis has no seat state for the event: was the load test run?")
		}
		if err != nil {
			return booking.Availability{}, err
		}
		if len(a.Held) == 0 {
			return a, nil
		}
		if time.Now().After(deadline) {
			return booking.Availability{}, fmt.Errorf("%d holds still live after %s", len(a.Held), wait)
		}
		fmt.Printf("waiting for %d live holds to expire…\n", len(a.Held))
		time.Sleep(5 * time.Second)
	}
}

// report is the outcome of every check.
type report struct {
	confirmed int
	bookings  int
	// 🔴 critical
	seatsConfirmedTwice []int
	confirmedNoBooking  []string
	// 🟡 counted
	bookedAfterTimeout int
	bookedUnexplained  []string
	soldInRedisNotPG   []int
	bookedInPGNotRedis []int
}

func check(confirmed []outcome, unknown map[string]bool, bookings map[string]booked, a booking.Availability) report {
	r := report{confirmed: len(confirmed), bookings: len(bookings)}

	// 🔴 No seat may be confirmed to two different orders.
	ordersBySeat := make(map[int]map[string]bool)
	toldConfirmed := make(map[string]bool)
	for _, o := range confirmed {
		if ordersBySeat[o.Seat] == nil {
			ordersBySeat[o.Seat] = make(map[string]bool)
		}
		ordersBySeat[o.Seat][o.Order] = true
		toldConfirmed[o.Order] = true
	}
	for seat, orders := range ordersBySeat {
		if len(orders) > 1 {
			r.seatsConfirmedTwice = append(r.seatsConfirmedTwice, seat)
		}
	}

	// 🔴 Every "confirmed" must be a booking for that seat and buyer.
	for _, o := range confirmed {
		b, ok := bookings[o.Order]
		if !ok || b.Seat != o.Seat || b.User != o.User {
			r.confirmedNoBooking = append(r.confirmedNoBooking, o.Order)
		}
	}

	// 🟡 Bookings nobody was told about: expected after a timeout, otherwise odd.
	bookedSeats := make(map[int]bool, len(bookings))
	for order, b := range bookings {
		bookedSeats[b.Seat] = true
		switch {
		case toldConfirmed[order]:
		case unknown[order]:
			r.bookedAfterTimeout++
		default:
			r.bookedUnexplained = append(r.bookedUnexplained, order)
		}
	}

	// 🟡 With no live holds, "unavailable" in Redis must mean "booked" in Postgres.
	unavailable := a.Unavailable()
	for seat := range a.Seats {
		soldInRedis := unavailable[seat/8]&(0x80>>(seat%8)) != 0
		switch {
		case soldInRedis && !bookedSeats[seat]:
			r.soldInRedisNotPG = append(r.soldInRedisNotPG, seat)
		case !soldInRedis && bookedSeats[seat]:
			r.bookedInPGNotRedis = append(r.bookedInPGNotRedis, seat)
		}
	}
	return r
}

func (r report) ok() bool {
	return len(r.seatsConfirmedTwice) == 0 && len(r.confirmedNoBooking) == 0
}

func (r report) print() {
	fmt.Printf("\nbuyers told confirmed: %d · bookings in Postgres: %d\n\n", r.confirmed, r.bookings)
	row := func(mark, name string, n int) { fmt.Printf("  %s %-44s %d\n", mark, name, n) }
	critical := func(n int) string {
		if n == 0 {
			return "✅"
		}
		return "🔴"
	}
	counted := func(n int) string {
		if n == 0 {
			return "✅"
		}
		return "🟡"
	}
	row(critical(len(r.seatsConfirmedTwice)), "seats confirmed to 2+ buyers", len(r.seatsConfirmedTwice))
	row(critical(len(r.confirmedNoBooking)), "confirmed with no matching booking", len(r.confirmedNoBooking))
	row(counted(r.bookedAfterTimeout), "booked, buyer saw a timeout", r.bookedAfterTimeout)
	row(counted(len(r.bookedUnexplained)), "booked, buyer never told (unexplained)", len(r.bookedUnexplained))
	row(counted(len(r.soldInRedisNotPG)), "map shows sold, Postgres free", len(r.soldInRedisNotPG))
	row(counted(len(r.bookedInPGNotRedis)), "Postgres booked, map shows free", len(r.bookedInPGNotRedis))
	if r.ok() {
		fmt.Println("\nPASS: no buyer was told something untrue")
	} else {
		fmt.Println("\nFAIL: see 🔴 rows")
	}
}
