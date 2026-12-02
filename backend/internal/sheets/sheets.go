package sheets

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mchemere/gifted-hands/backend/internal/config"
	"github.com/mchemere/gifted-hands/backend/internal/models"
)

const (
	defaultTokenURL  = "https://oauth2.googleapis.com/token"
	defaultSheetsURL = "https://sheets.googleapis.com/v4/spreadsheets"
	sheetsScope      = "https://www.googleapis.com/auth/spreadsheets"
	syncTimeout      = 15 * time.Second
	syncQueueSize    = 256
)

// HeaderColumns defines the exact spreadsheet columns for synchronized appointments.
var HeaderColumns = []any{
	"Appointment ID",
	"Customer Name",
	"Phone Number",
	"Email",
	"Service Booked",
	"Appointment Date",
	"Appointment Time",
	"Booking Status",
	"Date Booking Was Created",
}

type serviceAccountJSON struct {
	ClientEmail string `json:"client_email"`
	PrivateKey  string `json:"private_key"`
	TokenURI    string `json:"token_uri"`
}

// Options configures a Google Sheets API client.
type Options struct {
	SpreadsheetID string
	TabName       string
	ClientEmail   string
	PrivateKeyPEM string
	TokenURL      string
	SheetsBaseURL string
	HTTPClient    *http.Client
}

// Client synchronizes confirmed/committed appointments with a Google Spreadsheet.
type Client struct {
	spreadsheetID string
	tabName       string
	clientEmail   string
	privateKey    *rsa.PrivateKey
	tokenURL      string
	sheetsBaseURL string
	httpClient    *http.Client

	tokenMu     sync.Mutex
	accessToken string
	tokenExpiry time.Time

	syncMu         sync.Mutex
	headersEnsured bool

	queueMu    sync.Mutex
	queue      chan models.Booking
	closed     bool
	workerDone chan struct{}
}

// HasCredentials reports whether any Google Sheets service account credential
// source is populated in cfg (without exposing secrets).
func HasCredentials(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	return cfg.GoogleServiceAccountJSON != "" ||
		cfg.GoogleCredentialsFile != "" ||
		(cfg.GoogleClientEmail != "" && cfg.GooglePrivateKey != "")
}

// New builds a Google Sheets client from application config.
// It returns (nil, nil) when Google Sheets integration is not configured.
func New(cfg *config.Config) (*Client, error) {
	if cfg == nil || cfg.GoogleSheetsSpreadsheetID == "" {
		return nil, nil
	}
	sa, err := loadServiceAccount(cfg)
	if err != nil {
		return nil, err
	}
	tokenURL := strings.TrimSpace(sa.TokenURI)
	if tokenURL == "" {
		tokenURL = defaultTokenURL
	}
	return NewWithOptions(Options{
		SpreadsheetID: cfg.GoogleSheetsSpreadsheetID,
		TabName:       cfg.GoogleSheetsTabName,
		ClientEmail:   sa.ClientEmail,
		PrivateKeyPEM: sa.PrivateKey,
		TokenURL:      tokenURL,
		SheetsBaseURL: defaultSheetsURL,
		HTTPClient:    &http.Client{Timeout: 10 * time.Second},
	})
}

// NewWithOptions builds a Google Sheets client with explicit options (useful in tests).
func NewWithOptions(opts Options) (*Client, error) {
	spreadsheetID := strings.TrimSpace(opts.SpreadsheetID)
	if spreadsheetID == "" {
		return nil, errors.New("spreadsheet ID is required")
	}
	clientEmail := strings.TrimSpace(opts.ClientEmail)
	if clientEmail == "" {
		return nil, errors.New("service account client_email is required")
	}
	key, err := parseRSAPrivateKey(opts.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	tokenURL := strings.TrimSpace(opts.TokenURL)
	if tokenURL == "" {
		tokenURL = defaultTokenURL
	}
	sheetsURL := strings.TrimRight(strings.TrimSpace(opts.SheetsBaseURL), "/")
	if sheetsURL == "" {
		sheetsURL = defaultSheetsURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	c := &Client{
		spreadsheetID: spreadsheetID,
		tabName:       strings.TrimSpace(opts.TabName),
		clientEmail:   clientEmail,
		privateKey:    key,
		tokenURL:      tokenURL,
		sheetsBaseURL: sheetsURL,
		httpClient:    httpClient,
		queue:         make(chan models.Booking, syncQueueSize),
		workerDone:    make(chan struct{}),
	}
	go c.runWorker()
	return c, nil
}

// TabName returns the configured or resolved sheet tab name.
func (c *Client) TabName() string {
	if c == nil {
		return ""
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	return c.tabName
}

// SyncBooking schedules a non-blocking background sync for a committed booking.
// Any Google Sheets API error is logged without affecting the caller or database.
func (c *Client) SyncBooking(b models.Booking) {
	if c == nil {
		return
	}
	c.queueMu.Lock()
	if c.closed {
		c.queueMu.Unlock()
		return
	}
	select {
	case c.queue <- b:
		c.queueMu.Unlock()
	default:
		c.queueMu.Unlock()
		log.Printf("booking %d google sheets queue full; running sync in background", b.ID)
		go c.syncOne(b)
	}
}

// Close flushes queued sync items and stops the background worker.
func (c *Client) Close() {
	if c == nil {
		return
	}
	c.queueMu.Lock()
	if !c.closed {
		c.closed = true
		close(c.queue)
	}
	c.queueMu.Unlock()
	<-c.workerDone
}

func (c *Client) runWorker() {
	defer close(c.workerDone)
	for b := range c.queue {
		c.syncOne(b)
	}
}

func (c *Client) syncOne(b models.Booking) {
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	if err := c.UpsertBooking(ctx, b); err != nil {
		log.Printf("booking %d google sheets sync failed (database remains authoritative): %v", b.ID, err)
	}
}

// UpsertBooking synchronously ensures headers exist, then updates the matching
// Appointment ID row or appends a new row when not present.
func (c *Client) UpsertBooking(ctx context.Context, b models.Booking) error {
	if c == nil {
		return nil
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	if err := c.ensureSheetReady(ctx); err != nil {
		return err
	}

	rowNum, err := c.findRowByBookingID(ctx, b.ID)
	if err != nil {
		return err
	}

	row := BookingRow(b)
	payload := map[string]any{"values": [][]any{row}}

	if rowNum > 0 {
		targetRange := a1Range(c.tabName, fmt.Sprintf("A%d:I%d", rowNum, rowNum))
		endpoint := fmt.Sprintf("%s/%s/values/%s?valueInputOption=RAW",
			c.sheetsBaseURL, url.PathEscape(c.spreadsheetID), url.PathEscape(targetRange))
		if err := c.doSheetsJSON(ctx, http.MethodPut, endpoint, payload, nil); err != nil {
			return fmt.Errorf("update row %d: %w", rowNum, err)
		}
		log.Printf("booking %d synced to google sheets (action=updated row=%d status=%s)", b.ID, rowNum, b.Status)
		return nil
	}

	targetRange := a1Range(c.tabName, "A:I")
	endpoint := fmt.Sprintf("%s/%s/values/%s:append?valueInputOption=RAW&insertDataOption=INSERT_ROWS",
		c.sheetsBaseURL, url.PathEscape(c.spreadsheetID), url.PathEscape(targetRange))
	if err := c.doSheetsJSON(ctx, http.MethodPost, endpoint, payload, nil); err != nil {
		return fmt.Errorf("append row: %w", err)
	}
	log.Printf("booking %d synced to google sheets (action=appended status=%s)", b.ID, b.Status)
	return nil
}

// BookingRow formats a Booking into the 9 ordered spreadsheet columns.
func BookingRow(b models.Booking) []any {
	email := ""
	if b.Email != nil {
		email = *b.Email
	}
	createdAt := ""
	if !b.CreatedAt.IsZero() {
		createdAt = b.CreatedAt.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	return []any{
		b.ID,
		b.CustomerName,
		b.PhoneNumber,
		email,
		b.ServiceName,
		b.PreferredDate,
		b.PreferredTime,
		b.Status,
		createdAt,
	}
}

func (c *Client) ensureSheetReady(ctx context.Context) error {
	if c.tabName == "" {
		var meta struct {
			Sheets []struct {
				Properties struct {
					Title string `json:"title"`
				} `json:"properties"`
			} `json:"sheets"`
		}
		endpoint := fmt.Sprintf("%s/%s?fields=sheets.properties.title",
			c.sheetsBaseURL, url.PathEscape(c.spreadsheetID))
		if err := c.doSheetsJSON(ctx, http.MethodGet, endpoint, nil, &meta); err != nil {
			return fmt.Errorf("fetch spreadsheet metadata: %w", err)
		}
		if len(meta.Sheets) > 0 && strings.TrimSpace(meta.Sheets[0].Properties.Title) != "" {
			c.tabName = meta.Sheets[0].Properties.Title
		} else {
			c.tabName = "Sheet1"
		}
	}

	if c.headersEnsured {
		return nil
	}

	headerRange := a1Range(c.tabName, "A1:I1")
	getURL := fmt.Sprintf("%s/%s/values/%s",
		c.sheetsBaseURL, url.PathEscape(c.spreadsheetID), url.PathEscape(headerRange))
	var existing valuesResponse
	if err := c.doSheetsJSON(ctx, http.MethodGet, getURL, nil, &existing); err != nil {
		return fmt.Errorf("read header row: %w", err)
	}
	if len(existing.Values) == 0 || len(existing.Values[0]) == 0 {
		putURL := fmt.Sprintf("%s/%s/values/%s?valueInputOption=RAW",
			c.sheetsBaseURL, url.PathEscape(c.spreadsheetID), url.PathEscape(headerRange))
		payload := map[string]any{"values": [][]any{HeaderColumns}}
		if err := c.doSheetsJSON(ctx, http.MethodPut, putURL, payload, nil); err != nil {
			return fmt.Errorf("write header row: %w", err)
		}
	}
	c.headersEnsured = true
	return nil
}

func (c *Client) findRowByBookingID(ctx context.Context, bookingID int) (int, error) {
	idRange := a1Range(c.tabName, "A:A")
	endpoint := fmt.Sprintf("%s/%s/values/%s",
		c.sheetsBaseURL, url.PathEscape(c.spreadsheetID), url.PathEscape(idRange))
	var colA valuesResponse
	if err := c.doSheetsJSON(ctx, http.MethodGet, endpoint, nil, &colA); err != nil {
		return 0, fmt.Errorf("lookup booking id column: %w", err)
	}
	target := strconv.Itoa(bookingID)
	for i := 1; i < len(colA.Values); i++ {
		if len(colA.Values[i]) == 0 {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(colA.Values[i][0])) == target {
			return i + 1, nil
		}
	}
	return 0, nil
}

type valuesResponse struct {
	Values [][]any `json:"values"`
}

func (c *Client) doSheetsJSON(ctx context.Context, method, endpoint string, body any, out any) error {
	var bodyBytes []byte
	if body != nil {
		var err error
		bodyBytes, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}

	for attempt := 0; attempt < 2; attempt++ {
		token, err := c.getAccessToken(ctx, attempt > 0)
		if err != nil {
			return err
		}
		var reader io.Reader
		if bodyBytes != nil {
			reader = bytes.NewReader(bodyBytes)
		}
		req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if bodyBytes != nil {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return err
		}
		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return readErr
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			c.invalidateToken()
			continue
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			return fmt.Errorf("sheets api status=%d body=%s", resp.StatusCode, strings.TrimSpace(string(respBytes)))
		}
		if out != nil && len(respBytes) > 0 {
			if err := json.Unmarshal(respBytes, out); err != nil {
				return fmt.Errorf("decode sheets response: %w", err)
			}
		}
		return nil
	}
	return errors.New("sheets api unauthorized after token refresh")
}

func (c *Client) invalidateToken() {
	c.tokenMu.Lock()
	c.accessToken = ""
	c.tokenExpiry = time.Time{}
	c.tokenMu.Unlock()
}

func (c *Client) getAccessToken(ctx context.Context, forceRefresh bool) (string, error) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	if !forceRefresh && c.accessToken != "" && time.Now().Add(60*time.Second).Before(c.tokenExpiry) {
		return c.accessToken, nil
	}

	now := time.Now()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iss":   c.clientEmail,
		"scope": sheetsScope,
		"aud":   c.tokenURL,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	assertion, err := tok.SignedString(c.privateKey)
	if err != nil {
		return "", fmt.Errorf("sign service account jwt: %w", err)
	}

	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request google oauth token: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var tokenResp struct {
		AccessToken      string `json:"access_token"`
		ExpiresIn        int    `json:"expires_in"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(respBody, &tokenResp); err != nil {
		return "", fmt.Errorf("decode google oauth token response: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || tokenResp.AccessToken == "" {
		return "", fmt.Errorf("google oauth token error status=%d error=%s description=%s",
			resp.StatusCode, tokenResp.Error, tokenResp.ErrorDescription)
	}

	ttl := time.Duration(tokenResp.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	c.accessToken = tokenResp.AccessToken
	c.tokenExpiry = now.Add(ttl)
	return c.accessToken, nil
}

func loadServiceAccount(cfg *config.Config) (serviceAccountJSON, error) {
	if raw := strings.TrimSpace(cfg.GoogleServiceAccountJSON); raw != "" {
		decoded, err := decodeServiceAccountPayload(raw)
		if err != nil {
			return serviceAccountJSON{}, fmt.Errorf("invalid GOOGLE_SERVICE_ACCOUNT_JSON: %w", err)
		}
		return decoded, nil
	}
	if path := strings.TrimSpace(cfg.GoogleCredentialsFile); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return serviceAccountJSON{}, fmt.Errorf("read service account file %q: %w", path, err)
		}
		decoded, err := decodeServiceAccountPayload(string(data))
		if err != nil {
			return serviceAccountJSON{}, fmt.Errorf("invalid service account file %q: %w", path, err)
		}
		return decoded, nil
	}
	if cfg.GoogleClientEmail != "" && cfg.GooglePrivateKey != "" {
		return serviceAccountJSON{
			ClientEmail: cfg.GoogleClientEmail,
			PrivateKey:  cfg.GooglePrivateKey,
		}, nil
	}
	return serviceAccountJSON{}, errors.New("no Google service account credentials found (set GOOGLE_SERVICE_ACCOUNT_JSON, GOOGLE_APPLICATION_CREDENTIALS, or GOOGLE_CLIENT_EMAIL + GOOGLE_PRIVATE_KEY)")
}

func decodeServiceAccountPayload(raw string) (serviceAccountJSON, error) {
	trimmed := strings.TrimSpace(raw)
	payload := []byte(trimmed)
	if !strings.HasPrefix(trimmed, "{") {
		if b, err := base64.StdEncoding.DecodeString(trimmed); err == nil {
			payload = b
		} else if b, err := base64.RawStdEncoding.DecodeString(trimmed); err == nil {
			payload = b
		}
	}
	var sa serviceAccountJSON
	if err := json.Unmarshal(payload, &sa); err != nil {
		return serviceAccountJSON{}, err
	}
	if strings.TrimSpace(sa.ClientEmail) == "" || strings.TrimSpace(sa.PrivateKey) == "" {
		return serviceAccountJSON{}, errors.New("service account JSON must include client_email and private_key")
	}
	return sa, nil
}

func parseRSAPrivateKey(pemStr string) (*rsa.PrivateKey, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(pemStr), `\n`, "\n")
	if normalized == "" {
		return nil, errors.New("service account private_key is required")
	}
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, errors.New("failed to decode service account private_key PEM")
	}
	if key, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rsaKey, ok := key.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("service account private_key is not an RSA key")
		}
		return rsaKey, nil
	}
	if rsaKey, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rsaKey, nil
	}
	return nil, errors.New("unable to parse service account RSA private key")
}

func a1Range(sheetTitle, cellRange string) string {
	escaped := strings.ReplaceAll(sheetTitle, "'", "''")
	return "'" + escaped + "'!" + cellRange
}
