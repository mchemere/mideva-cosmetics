package sheets_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mchemere/gifted-hands/backend/internal/config"
	"github.com/mchemere/gifted-hands/backend/internal/models"
	"github.com/mchemere/gifted-hands/backend/internal/sheets"
)

func generateTestKeyPEM(t *testing.T) (*rsa.PrivateKey, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal pkcs8 key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	return key, string(pemBytes)
}

type fakeSheetsAPI struct {
	mu           sync.Mutex
	tabTitle     string
	rows         [][]any
	tokenCount   int
	failNextAPI  bool
	rejectToken1 bool
}

func (f *fakeSheetsAPI) handler(t *testing.T, pubKey *rsa.PublicKey) http.Handler {
	t.Helper()
	mux := http.NewServeMux()

	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		assertion := r.FormValue("assertion")
		tok, err := jwt.Parse(assertion, func(token *jwt.Token) (any, error) {
			return pubKey, nil
		}, jwt.WithValidMethods([]string{"RS256"}))
		if err != nil || !tok.Valid {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		f.tokenCount++
		n := f.tokenCount
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + strconv.Itoa(n),
			"expires_in":   3600,
		})
	})

	mux.HandleFunc("/spreadsheets/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()

		if f.rejectToken1 && r.Header.Get("Authorization") == "Bearer tok-1" {
			http.Error(w, `{"error":{"code":401,"message":"expired"}}`, http.StatusUnauthorized)
			return
		}
		if f.failNextAPI {
			f.failNextAPI = false
			http.Error(w, `{"error":{"code":503,"message":"unavailable"}}`, http.StatusServiceUnavailable)
			return
		}

		// Metadata check: GET /spreadsheets/{id}
		if r.Method == http.MethodGet && !strings.Contains(r.URL.Path, "/values/") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sheets": []map[string]any{
					{"properties": map[string]any{"title": f.tabTitle}},
				},
			})
			return
		}

		// Read A1:I1 or A:A
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/values/") {
			if strings.HasSuffix(r.URL.Path, "A1:I1") {
				var vals [][]any
				if len(f.rows) > 0 {
					vals = [][]any{f.rows[0]}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"values": vals})
				return
			}
			if strings.HasSuffix(r.URL.Path, "A:A") {
				colA := make([][]any, 0, len(f.rows))
				for _, row := range f.rows {
					if len(row) > 0 {
						colA = append(colA, []any{row[0]})
					} else {
						colA = append(colA, []any{})
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"values": colA})
				return
			}
		}

		var body struct {
			Values [][]any `json:"values"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Append: POST .../values/...:append
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":append") {
			f.rows = append(f.rows, body.Values...)
			_ = json.NewEncoder(w).Encode(map[string]any{"updates": map[string]any{"updatedRows": len(body.Values)}})
			return
		}

		// Update: PUT .../values/...!A{row}:I{row} or A1:I1
		if r.Method == http.MethodPut {
			if strings.HasSuffix(r.URL.Path, "A1:I1") {
				if len(f.rows) == 0 {
					f.rows = append(f.rows, body.Values[0])
				} else {
					f.rows[0] = body.Values[0]
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"updatedRows": 1})
				return
			}
			parts := strings.Split(r.URL.Path, "!A")
			if len(parts) == 2 {
				rowStr := strings.Split(parts[1], ":")[0]
				rowNum, err := strconv.Atoi(rowStr)
				if err == nil && rowNum >= 1 && rowNum <= len(f.rows) {
					f.rows[rowNum-1] = body.Values[0]
					_ = json.NewEncoder(w).Encode(map[string]any{"updatedRows": 1})
					return
				}
			}
		}

		http.Error(w, "unhandled mock sheets request: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
	})

	return mux
}

func TestUpsertBookingCreatesHeadersAppendsAndUpdates(t *testing.T) {
	priv, pemStr := generateTestKeyPEM(t)
	fake := &fakeSheetsAPI{tabTitle: "Appointments"}
	srv := httptest.NewServer(fake.handler(t, &priv.PublicKey))
	defer srv.Close()

	client, err := sheets.NewWithOptions(sheets.Options{
		SpreadsheetID: "sheet-123",
		ClientEmail:   "svc@example.iam.gserviceaccount.com",
		PrivateKeyPEM: pemStr,
		TokenURL:      srv.URL + "/token",
		SheetsBaseURL: srv.URL + "/spreadsheets",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWithOptions failed: %v", err)
	}
	defer client.Close()

	email := "jane@example.com"
	created := time.Date(2026, 12, 1, 10, 15, 30, 0, time.UTC)
	booking := models.Booking{
		ID:            42,
		CustomerName:  "Jane Doe",
		PhoneNumber:   "0712345678",
		Email:         &email,
		ServiceName:   "Knotless Braids",
		PreferredDate: "2026-12-10",
		PreferredTime: "10:00",
		Status:        "pending",
		CreatedAt:     created,
	}

	ctx := context.Background()
	if err := client.UpsertBooking(ctx, booking); err != nil {
		t.Fatalf("first UpsertBooking failed: %v", err)
	}

	// Second upsert with updated status updates existing row instead of appending.
	booking.Status = "approved"
	if err := client.UpsertBooking(ctx, booking); err != nil {
		t.Fatalf("second UpsertBooking failed: %v", err)
	}

	// Cancel update also updates existing row in place.
	booking.Status = "cancelled"
	if err := client.UpsertBooking(ctx, booking); err != nil {
		t.Fatalf("third UpsertBooking failed: %v", err)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.rows) != 2 {
		t.Fatalf("expected 2 rows (header + 1 booking), got %d: %#v", len(fake.rows), fake.rows)
	}
	for i, h := range sheets.HeaderColumns {
		if fake.rows[0][i] != h {
			t.Fatalf("header[%d] = %v, want %v", i, fake.rows[0][i], h)
		}
	}
	row := fake.rows[1]
	if row[1] != "Jane Doe" || row[2] != "0712345678" || row[3] != "jane@example.com" ||
		row[4] != "Knotless Braids" || row[5] != "2026-12-10" || row[6] != "10:00" ||
		row[7] != "cancelled" || row[8] != "2026-12-01 10:15:30 UTC" {
		t.Fatalf("unexpected row values: %#v", row)
	}
	if fake.tokenCount != 1 {
		t.Fatalf("expected cached token reuse (tokenCount=1), got %d", fake.tokenCount)
	}
}

func TestUnauthorizedTriggersTokenRefreshAndFailuresAreGraceful(t *testing.T) {
	priv, pemStr := generateTestKeyPEM(t)
	fake := &fakeSheetsAPI{tabTitle: "Sheet1", rejectToken1: true}
	srv := httptest.NewServer(fake.handler(t, &priv.PublicKey))
	defer srv.Close()

	client, err := sheets.NewWithOptions(sheets.Options{
		SpreadsheetID: "sheet-123",
		TabName:       "Sheet1",
		ClientEmail:   "svc@example.iam.gserviceaccount.com",
		PrivateKeyPEM: pemStr,
		TokenURL:      srv.URL + "/token",
		SheetsBaseURL: srv.URL + "/spreadsheets",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewWithOptions failed: %v", err)
	}

	// First call hits 401 with tok-1, refreshes to tok-2, and succeeds.
	b := models.Booking{
		ID:            7,
		CustomerName:  "Mary",
		PhoneNumber:   "0700000001",
		ServiceName:   "Braids",
		PreferredDate: "2026-12-12",
		PreferredTime: "09:00",
		Status:        "pending",
	}
	if err := client.UpsertBooking(context.Background(), b); err != nil {
		t.Fatalf("UpsertBooking after 401 refresh failed: %v", err)
	}

	// Simulate transient API failure on next async call; worker must recover cleanly.
	fake.mu.Lock()
	fake.failNextAPI = true
	fake.mu.Unlock()
	b2 := b
	b2.ID = 8
	client.SyncBooking(b2)

	// Subsequent call succeeds.
	b3 := b
	b3.ID = 9
	client.SyncBooking(b3)

	client.Close()

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.tokenCount < 2 {
		t.Fatalf("expected token refresh after 401, tokenCount=%d", fake.tokenCount)
	}
	if len(fake.rows) != 3 {
		t.Fatalf("expected header + booking 7 + booking 9 (3 rows), got %d: %#v", len(fake.rows), fake.rows)
	}
	if fake.rows[1][0] != float64(7) || fake.rows[2][0] != float64(9) {
		t.Fatalf("unexpected synced booking IDs: row1=%v row2=%v", fake.rows[1][0], fake.rows[2][0])
	}
}

func TestNewConfigVariants(t *testing.T) {
	_, pemStr := generateTestKeyPEM(t)

	// Disabled when spreadsheet ID is empty.
	c, err := sheets.New(&config.Config{})
	if err != nil || c != nil {
		t.Fatalf("expected (nil, nil) when disabled, got (%v, %v)", c, err)
	}

	// Raw JSON and base64 JSON.
	rawJSON, _ := json.Marshal(map[string]string{
		"client_email": "svc@example.iam.gserviceaccount.com",
		"private_key":  pemStr,
	})
	c, err = sheets.New(&config.Config{
		GoogleSheetsSpreadsheetID: "abc",
		GoogleServiceAccountJSON:  base64.StdEncoding.EncodeToString(rawJSON),
	})
	if err != nil || c == nil {
		t.Fatalf("expected valid client from base64 JSON, got (%v, %v)", c, err)
	}
	c.Close()

	// File path.
	credFile := filepath.Join(t.TempDir(), "sa.json")
	if err := os.WriteFile(credFile, rawJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = sheets.New(&config.Config{
		GoogleSheetsSpreadsheetID: "abc",
		GoogleCredentialsFile:     credFile,
	})
	if err != nil || c == nil {
		t.Fatalf("expected valid client from credentials file, got (%v, %v)", c, err)
	}
	c.Close()

	// Individual env vars with escaped newlines.
	c, err = sheets.New(&config.Config{
		GoogleSheetsSpreadsheetID: "abc",
		GoogleClientEmail:         "svc@example.iam.gserviceaccount.com",
		GooglePrivateKey:          strings.ReplaceAll(pemStr, "\n", `\n`),
	})
	if err != nil || c == nil {
		t.Fatalf("expected valid client from individual fields, got (%v, %v)", c, err)
	}
	c.Close()
}
