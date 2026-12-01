package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/mchemere/gifted-hands/backend/internal/database"
	"github.com/mchemere/gifted-hands/backend/internal/handlers"
	"github.com/mchemere/gifted-hands/backend/internal/repository"
)

func testDBURL() string {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	return "postgres://postgres:postgres@localhost:5432/gifted_hands?sslmode=disable"
}

func TestBookingHandlersPreventDoubleBookings(t *testing.T) {
	db, err := database.Connect(testDBURL())
	if err != nil {
		t.Skipf("skipping DB handler test: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := database.EnsureBookingSlotConstraint(ctx, db); err != nil {
		t.Fatalf("EnsureBookingSlotConstraint failed: %v", err)
	}

	testDate := "2099-05-16"
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)
	})
	_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)

	api := &handlers.API{
		Bookings: &repository.BookingRepository{DB: db},
	}

	postBooking := func(timeStr string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"customer_name":  "Jane Doe",
			"phone_number":   "0712345678",
			"service_name":   "Knotless Braids",
			"preferred_date": testDate,
			"preferred_time": timeStr,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/bookings", bytes.NewReader(body))
		rec := httptest.NewRecorder()
		api.CreateBooking(rec, req)
		return rec
	}

	if rec := postBooking("10:00"); rec.Code != http.StatusCreated {
		t.Fatalf("first booking status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Same time in alternate format ("10:00 AM") must still be rejected as duplicate.
	dup := postBooking("10:00 AM")
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate booking status = %d, want 409, body = %s", dup.Code, dup.Body.String())
	}
	var errResp map[string]string
	if err := json.Unmarshal(dup.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if errResp["error"] != handlers.SlotTakenMessage {
		t.Fatalf("error = %q, want %q", errResp["error"], handlers.SlotTakenMessage)
	}

	// Another slot on the same date succeeds.
	if rec := postBooking("14:00"); rec.Code != http.StatusCreated {
		t.Fatalf("second slot booking status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Availability endpoint returns both booked times.
	availReq := httptest.NewRequest(http.MethodGet, "/api/bookings/availability?date="+testDate, nil)
	availRec := httptest.NewRecorder()
	api.BookingAvailability(availRec, availReq)
	if availRec.Code != http.StatusOK {
		t.Fatalf("availability status = %d, body = %s", availRec.Code, availRec.Body.String())
	}
	var avail struct {
		Date        string   `json:"date"`
		BookedTimes []string `json:"booked_times"`
	}
	if err := json.Unmarshal(availRec.Body.Bytes(), &avail); err != nil {
		t.Fatalf("unmarshal availability: %v", err)
	}
	if avail.Date != testDate || len(avail.BookedTimes) != 2 || avail.BookedTimes[0] != "10:00" || avail.BookedTimes[1] != "14:00" {
		t.Fatalf("unexpected availability: %+v", avail)
	}

	// Missing/invalid date returns 400.
	badReq := httptest.NewRequest(http.MethodGet, "/api/bookings/availability?date=invalid", nil)
	badRec := httptest.NewRecorder()
	api.BookingAvailability(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid date status = %d, want 400", badRec.Code)
	}
}
