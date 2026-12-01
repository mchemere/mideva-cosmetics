package repository_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"

	"github.com/mchemere/gifted-hands/backend/internal/database"
	"github.com/mchemere/gifted-hands/backend/internal/models"
	"github.com/mchemere/gifted-hands/backend/internal/repository"
)

func testDBURL() string {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/gifted_hands?sslmode=disable"
}

func TestBookingRepoPreventsDoubleBookingsAndAllowsOtherSlots(t *testing.T) {
	db, err := database.Connect(testDBURL())
	if err != nil {
		t.Skipf("skipping DB test: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := database.EnsureBookingSlotConstraint(ctx, db); err != nil {
		t.Fatalf("EnsureBookingSlotConstraint failed: %v", err)
	}

	repo := &repository.BookingRepository{DB: db}
	testDate := "2099-05-15"
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)
	})
	_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)

	// 1. First booking at 10:00 succeeds.
	b1 := &models.Booking{
		CustomerName:  "Alice Test",
		PhoneNumber:   "0712000001",
		ServiceName:   "Knotless Braids",
		PreferredDate: testDate,
		PreferredTime: "10:00",
	}
	if err := repo.Create(ctx, b1); err != nil {
		t.Fatalf("expected first booking to succeed, got %v", err)
	}

	// 2. Duplicate booking for same date & time is rejected.
	bDup := &models.Booking{
		CustomerName:  "Bob Test",
		PhoneNumber:   "0712000002",
		ServiceName:   "Normal Braids",
		PreferredDate: testDate,
		PreferredTime: "10:00",
	}
	if err := repo.Create(ctx, bDup); !errors.Is(err, repository.ErrSlotTaken) {
		t.Fatalf("expected ErrSlotTaken for duplicate slot, got %v", err)
	}

	// 3. Different available time slot on the same date succeeds.
	b2 := &models.Booking{
		CustomerName:  "Carol Test",
		PhoneNumber:   "0712000003",
		ServiceName:   "Twist-outs",
		PreferredDate: testDate,
		PreferredTime: "11:00",
	}
	if err := repo.Create(ctx, b2); err != nil {
		t.Fatalf("expected different time slot on same day to succeed, got %v", err)
	}

	// 4. Availability returns both booked times.
	booked, err := repo.BookedTimesByDate(ctx, testDate)
	if err != nil {
		t.Fatalf("BookedTimesByDate failed: %v", err)
	}
	if len(booked) != 2 || booked[0] != "10:00" || booked[1] != "11:00" {
		t.Fatalf("unexpected booked times: %v", booked)
	}

	// 5. Rejecting b1 frees the 10:00 slot so another customer can book it.
	if err := repo.UpdateStatus(ctx, b1.ID, "rejected", nil); err != nil {
		t.Fatalf("UpdateStatus rejected failed: %v", err)
	}
	bRebook := &models.Booking{
		CustomerName:  "Dan Test",
		PhoneNumber:   "0712000004",
		ServiceName:   "Ghanaian Hairstyles",
		PreferredDate: testDate,
		PreferredTime: "10:00",
	}
	if err := repo.Create(ctx, bRebook); err != nil {
		t.Fatalf("expected rebooking rejected slot to succeed, got %v", err)
	}

	// 6. Simultaneous booking requests for 14:00: exactly one succeeds, rest get ErrSlotTaken.
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			err := repo.Create(ctx, &models.Booking{
				CustomerName:  "Concurrent User",
				PhoneNumber:   "0712000005",
				ServiceName:   "Knotless Braids",
				PreferredDate: testDate,
				PreferredTime: "14:00",
			})
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(errs)

	successCount := 0
	conflictCount := 0
	for err := range errs {
		switch {
		case err == nil:
			successCount++
		case errors.Is(err, repository.ErrSlotTaken):
			conflictCount++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if successCount != 1 || conflictCount != workers-1 {
		t.Fatalf("concurrent race: got %d successes and %d conflicts, want 1 and %d", successCount, conflictCount, workers-1)
	}
}
