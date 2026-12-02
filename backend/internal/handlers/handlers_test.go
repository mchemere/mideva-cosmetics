package handlers_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/mchemere/gifted-hands/backend/internal/database"
	"github.com/mchemere/gifted-hands/backend/internal/handlers"
	"github.com/mchemere/gifted-hands/backend/internal/models"
	"github.com/mchemere/gifted-hands/backend/internal/repository"
	"github.com/mchemere/gifted-hands/backend/internal/sheets"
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

type mockSheetSyncer struct {
	mu     sync.Mutex
	synced []models.Booking
}

func (m *mockSheetSyncer) SyncBooking(b models.Booking) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.synced = append(m.synced, b)
}

func (m *mockSheetSyncer) items() []models.Booking {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]models.Booking, len(m.synced))
	copy(out, m.synced)
	return out
}

func TestBookingHandlersSyncSheetsAndIgnoreFailures(t *testing.T) {
	db, err := database.Connect(testDBURL())
	if err != nil {
		t.Skipf("skipping DB handler test: %v", err)
	}
	defer db.Close()

	ctx := context.Background()
	if err := database.EnsureBookingSlotConstraint(ctx, db); err != nil {
		t.Fatalf("EnsureBookingSlotConstraint failed: %v", err)
	}

	testDate := "2099-05-17"
	t.Cleanup(func() {
		_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)
	})
	_, _ = db.ExecContext(ctx, `DELETE FROM bookings WHERE preferred_date = $1`, testDate)

	mockSync := &mockSheetSyncer{}
	repo := &repository.BookingRepository{DB: db}
	api := &handlers.API{
		Bookings: repo,
		Sheets:   mockSync,
	}

	postBooking := func(timeStr, name string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"customer_name":  name,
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

	// Valid booking creates DB row and schedules Sheets sync.
	rec := postBooking("09:00", "Alice")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create booking status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created struct {
		Booking models.Booking `json:"booking"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal booking: %v", err)
	}

	// Duplicate and invalid bookings must NOT trigger Sheets sync.
	if dup := postBooking("09:00", "Bob"); dup.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", dup.Code)
	}
	if bad := postBooking("not-a-time", "Bob"); bad.Code != http.StatusBadRequest {
		t.Fatalf("invalid status = %d, want 400", bad.Code)
	}

	// Admin confirm / reject / cancel trigger Sheets sync with updated status.
	for _, status := range []string{"approved", "rejected", "cancelled"} {
		body, _ := json.Marshal(map[string]string{"status": status})
		req := httptest.NewRequest(http.MethodPatch, "/api/admin/bookings/1", bytes.NewReader(body))
		req.SetPathValue("id", stringFromInt(created.Booking.ID))
		patchRec := httptest.NewRecorder()
		api.AdminUpdateBookingStatus(patchRec, req)
		if patchRec.Code != http.StatusOK {
			t.Fatalf("patch %s status = %d, body = %s", status, patchRec.Code, patchRec.Body.String())
		}
	}

	// Unknown booking update (404) must NOT trigger Sheets sync.
	notFoundBody, _ := json.Marshal(map[string]string{"status": "approved"})
	nfReq := httptest.NewRequest(http.MethodPatch, "/api/admin/bookings/9999999", bytes.NewReader(notFoundBody))
	nfReq.SetPathValue("id", "9999999")
	nfRec := httptest.NewRecorder()
	api.AdminUpdateBookingStatus(nfRec, nfReq)
	if nfRec.Code != http.StatusNotFound {
		t.Fatalf("missing booking status = %d, want 404", nfRec.Code)
	}

	synced := mockSync.items()
	if len(synced) != 4 {
		t.Fatalf("expected 4 synced events (create, approved, rejected, cancelled), got %d", len(synced))
	}
	wantStatuses := []string{"pending", "approved", "rejected", "cancelled"}
	for i, want := range wantStatuses {
		if synced[i].ID != created.Booking.ID || synced[i].Status != want {
			t.Fatalf("synced[%d] = (id=%d, status=%q), want (id=%d, status=%q)",
				i, synced[i].ID, synced[i].Status, created.Booking.ID, want)
		}
	}

	// Failing Google Sheets API must never break booking creation in DB.
	failingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "sheets down", http.StatusServiceUnavailable)
	}))
	defer failingSrv.Close()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	failingSheets, err := sheets.NewWithOptions(sheets.Options{
		SpreadsheetID: "sheet-err",
		TabName:       "Sheet1",
		ClientEmail:   "svc@example.iam.gserviceaccount.com",
		PrivateKeyPEM: pemStr,
		TokenURL:      failingSrv.URL + "/token",
		SheetsBaseURL: failingSrv.URL + "/spreadsheets",
		HTTPClient:    failingSrv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	api.Sheets = failingSheets

	rec2 := postBooking("11:00", "Grace")
	failingSheets.Close()
	if rec2.Code != http.StatusCreated {
		t.Fatalf("booking must succeed when Sheets is down; got status=%d body=%s", rec2.Code, rec2.Body.String())
	}
}

func stringFromInt(v int) string {
	b, _ := json.Marshal(v)
	return string(b)
}
