package main

import (
	"testing"

	"ticketmaster-mvp/services/booking/internal/booking"
)

// The verifier must flag each failure it exists to catch, and pass a clean run.
func TestCheck(t *testing.T) {
	// 10 seats; Redis shows seats 1 and 2 sold.
	redisSold := booking.Availability{Seats: 10, Sold: []byte{0b0110_0000}}
	aliceBooked := map[string]booked{"o1": {Order: "o1", User: "alice", Seat: 1}, "o2": {Order: "o2", User: "bob", Seat: 2}}
	told := []outcome{{Kind: "confirmed", Order: "o1", User: "alice", Seat: 1}, {Kind: "confirmed", Order: "o2", User: "bob", Seat: 2}}

	tests := []struct {
		name      string
		confirmed []outcome
		unknown   map[string]bool
		bookings  map[string]booked
		sold      booking.Availability
		wantOK    bool
		want      func(report) bool
	}{
		{
			name: "clean run passes", confirmed: told, bookings: aliceBooked, sold: redisSold, wantOK: true,
			want: func(r report) bool { return r.confirmed == 2 && r.bookings == 2 },
		},
		{
			name:      "two buyers told they got seat 1",
			confirmed: append(told, outcome{Kind: "confirmed", Order: "o3", User: "carol", Seat: 1}),
			bookings:  aliceBooked, sold: redisSold,
			want: func(r report) bool { return len(r.seatsConfirmedTwice) == 1 && r.seatsConfirmedTwice[0] == 1 },
		},
		{
			name:      "confirmed but no booking",
			confirmed: append(told, outcome{Kind: "confirmed", Order: "o9", User: "dave", Seat: 5}),
			bookings:  aliceBooked, sold: redisSold,
			want: func(r report) bool { return len(r.confirmedNoBooking) == 1 },
		},
		{
			name:      "booking after a timeout is counted, not failed",
			confirmed: told[:1], unknown: map[string]bool{"o2": true}, bookings: aliceBooked, sold: redisSold, wantOK: true,
			want: func(r report) bool { return r.bookedAfterTimeout == 1 && len(r.bookedUnexplained) == 0 },
		},
		{
			name:      "booking nobody was told about is counted as unexplained",
			confirmed: told[:1], bookings: aliceBooked, sold: redisSold, wantOK: true,
			want: func(r report) bool { return len(r.bookedUnexplained) == 1 },
		},
		{
			name:      "map and Postgres disagree both ways",
			confirmed: told, bookings: aliceBooked,
			// Redis: seats 1 and 7 sold; Postgres: seats 1 and 2 booked.
			sold:   booking.Availability{Seats: 10, Sold: []byte{0b0100_0001}},
			wantOK: true,
			want: func(r report) bool {
				return len(r.soldInRedisNotPG) == 1 && r.soldInRedisNotPG[0] == 7 &&
					len(r.bookedInPGNotRedis) == 1 && r.bookedInPGNotRedis[0] == 2
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			unknown := tc.unknown
			if unknown == nil {
				unknown = map[string]bool{}
			}
			r := check(tc.confirmed, unknown, tc.bookings, tc.sold)
			if r.ok() != tc.wantOK {
				t.Errorf("ok = %v, want %v (report %+v)", r.ok(), tc.wantOK, r)
			}
			if !tc.want(r) {
				t.Errorf("report = %+v", r)
			}
		})
	}
}
