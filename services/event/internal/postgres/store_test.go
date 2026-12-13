package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"frontrow/internal/testdb"
	"frontrow/services/event/internal/event"
	"frontrow/services/event/migrations"
)

func TestGetEvent(t *testing.T) {
	pool := testdb.New(t, "event", migrations.FS)
	store := NewStore(pool)
	ctx := context.Background()

	startsAt := time.Date(2027, time.March, 1, 20, 0, 0, 0, time.UTC)
	var id int64
	err := pool.QueryRow(ctx, `
		INSERT INTO events (name, venue, starts_at)
		VALUES ('Test', 'Hall', $1) RETURNING id`, startsAt).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}

	got, err := store.GetEvent(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	// == also compares the time zone, so this checks StartsAt is UTC.
	want := event.Event{ID: id, Name: "Test", Venue: "Hall", StartsAt: startsAt}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	if _, err := store.GetEvent(ctx, id+1); !errors.Is(err, event.ErrNotFound) {
		t.Fatalf("unknown event: got error %v, want ErrNotFound", err)
	}
}
