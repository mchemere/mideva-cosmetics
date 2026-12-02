package handlers

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/mchemere/gifted-hands/backend/internal/auth"
	"github.com/mchemere/gifted-hands/backend/internal/config"
	"github.com/mchemere/gifted-hands/backend/internal/models"
	"github.com/mchemere/gifted-hands/backend/internal/notify"
	"github.com/mchemere/gifted-hands/backend/internal/repository"
	"github.com/mchemere/gifted-hands/backend/internal/sheets"
	"github.com/mchemere/gifted-hands/backend/internal/util"
)

type BookingSheetSyncer interface {
	SyncBooking(b models.Booking)
}

type API struct {
	Cfg       *config.Config
	Admins    *repository.AdminRepository
	Services  *repository.ServiceRepository
	Bookings  *repository.BookingRepository
	Inquiries *repository.InquiryRepository
	Notifier  *notify.Notifier
	Sheets    BookingSheetSyncer
}

func (a *API) Health(w http.ResponseWriter, r *http.Request) {
	response := map[string]any{
		"status":                        "ok",
		"email_provider":                "disabled",
		"gmail_client_id_set":           false,
		"gmail_client_secret_set":       false,
		"gmail_refresh_token_set":       false,
		"smtp_set":                      false,
		"sms_provider":                  "disabled",
		"notify_email_set":              false,
		"notify_phone_set":              false,
		"textbee_api_key_set":           false,
		"textbee_device_id_set":         false,
		"google_sheets_enabled":         a.Sheets != nil,
		"google_sheets_spreadsheet_set": false,
		"google_sheets_credentials_set": false,
	}
	if a.Cfg != nil {
		response["gmail_client_id_set"] = a.Cfg.GmailClientID != ""
		response["gmail_client_secret_set"] = a.Cfg.GmailClientSecret != ""
		response["gmail_refresh_token_set"] = a.Cfg.GmailRefreshToken != ""
		response["smtp_set"] = a.Cfg.SMTPUser != "" && a.Cfg.SMTPPass != ""
		response["sms_provider"] = a.Cfg.SMSProvider
		response["notify_email_set"] = a.Cfg.NotifyEmail != ""
		response["notify_phone_set"] = a.Cfg.NotifyPhone != ""
		response["textbee_api_key_set"] = a.Cfg.TextbeeAPIKey != ""
		response["textbee_device_id_set"] = a.Cfg.TextbeeDeviceID != ""
		response["google_sheets_spreadsheet_set"] = a.Cfg.GoogleSheetsSpreadsheetID != ""
		response["google_sheets_credentials_set"] = sheets.HasCredentials(a.Cfg)
		if a.Cfg.GmailClientID != "" && a.Cfg.GmailClientSecret != "" && a.Cfg.GmailRefreshToken != "" {
			response["email_provider"] = "gmail"
		} else if a.Cfg.SMTPUser != "" && a.Cfg.SMTPPass != "" {
			response["email_provider"] = "smtp"
		}
	}
	util.JSON(w, http.StatusOK, response)
}

// Public: list active services
func (a *API) ListServices(w http.ResponseWriter, r *http.Request) {
	items, err := a.Services.ListActive(r.Context())
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to load services")
		return
	}
	util.JSON(w, http.StatusOK, items)
}

const SlotTakenMessage = "Sorry! This appointment slot has already been booked. Please select another available time."

type createBookingReq struct {
	CustomerName  string  `json:"customer_name"`
	PhoneNumber   string  `json:"phone_number"`
	Email         *string `json:"email"`
	ServiceID     *int    `json:"service_id"`
	ServiceName   string  `json:"service_name"`
	PreferredDate string  `json:"preferred_date"`
	PreferredTime string  `json:"preferred_time"`
	Message       *string `json:"message"`
}

func (a *API) CreateBooking(w http.ResponseWriter, r *http.Request) {
	var req createBookingReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.CustomerName = util.Clean(req.CustomerName)
	req.PhoneNumber = util.Clean(req.PhoneNumber)
	req.ServiceName = util.Clean(req.ServiceName)
	req.PreferredDate = util.Clean(req.PreferredDate)
	req.PreferredTime = util.Clean(req.PreferredTime)
	if req.Email != nil {
		e := util.Clean(*req.Email)
		req.Email = &e
	}
	if req.Message != nil {
		m := util.Clean(*req.Message)
		req.Message = &m
	}
	if req.CustomerName == "" || !util.ValidPhone(req.PhoneNumber) || req.ServiceName == "" || req.PreferredDate == "" || req.PreferredTime == "" {
		util.Error(w, http.StatusBadRequest, "please provide valid name, phone number, service, date and time")
		return
	}
	if req.Email != nil && *req.Email != "" && !util.ValidEmail(*req.Email) {
		util.Error(w, http.StatusBadRequest, "please provide a valid email address")
		return
	}
	if _, err := time.Parse("2006-01-02", req.PreferredDate); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid preferred date")
		return
	}
	normalizedTime, ok := util.NormalizeTime(req.PreferredTime)
	if !ok {
		util.Error(w, http.StatusBadRequest, "invalid preferred time")
		return
	}
	req.PreferredTime = normalizedTime
	b := &models.Booking{
		CustomerName: req.CustomerName, PhoneNumber: req.PhoneNumber, Email: req.Email,
		ServiceID: req.ServiceID, ServiceName: req.ServiceName,
		PreferredDate: req.PreferredDate, PreferredTime: req.PreferredTime, Message: req.Message,
	}
	if err := a.Bookings.Create(r.Context(), b); err != nil {
		if errors.Is(err, repository.ErrSlotTaken) {
			util.Error(w, http.StatusConflict, SlotTakenMessage)
			return
		}
		util.Error(w, http.StatusInternalServerError, "failed to submit booking request")
		return
	}
	if a.Notifier != nil {
		a.Notifier.Booking(*b)
	}
	if a.Sheets != nil {
		a.Sheets.SyncBooking(*b)
	}
	util.JSON(w, http.StatusCreated, map[string]any{"message": "Booking request received. We will contact you to confirm.", "booking": b})
}

// Public: check booked time slots for a specific date
func (a *API) BookingAvailability(w http.ResponseWriter, r *http.Request) {
	date := util.Clean(r.URL.Query().Get("date"))
	if _, err := time.Parse("2006-01-02", date); err != nil {
		util.Error(w, http.StatusBadRequest, "valid date (YYYY-MM-DD) is required")
		return
	}
	times, err := a.Bookings.BookedTimesByDate(r.Context(), date)
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to load availability")
		return
	}
	util.JSON(w, http.StatusOK, map[string]any{"date": date, "booked_times": times})
}

type inquiryReq struct {
	Name        string  `json:"name"`
	PhoneNumber *string `json:"phone_number"`
	Email       *string `json:"email"`
	Subject     *string `json:"subject"`
	Message     string  `json:"message"`
}

func (a *API) CreateInquiry(w http.ResponseWriter, r *http.Request) {
	var req inquiryReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Name = util.Clean(req.Name)
	req.Message = util.Clean(req.Message)
	if req.PhoneNumber != nil {
		v := util.Clean(*req.PhoneNumber)
		req.PhoneNumber = &v
	}
	if req.Email != nil {
		v := util.Clean(*req.Email)
		req.Email = &v
	}
	if req.Subject != nil {
		v := util.Clean(*req.Subject)
		req.Subject = &v
	}
	if req.Name == "" || req.Message == "" {
		util.Error(w, http.StatusBadRequest, "name and message are required")
		return
	}
	if req.Email != nil && *req.Email != "" && !util.ValidEmail(*req.Email) {
		util.Error(w, http.StatusBadRequest, "please provide a valid email address")
		return
	}
	if req.PhoneNumber != nil && *req.PhoneNumber != "" && !util.ValidPhone(*req.PhoneNumber) {
		util.Error(w, http.StatusBadRequest, "please provide a valid phone number")
		return
	}
	in := &models.Inquiry{Name: req.Name, PhoneNumber: req.PhoneNumber, Email: req.Email, Subject: req.Subject, Message: req.Message}
	if err := a.Inquiries.Create(r.Context(), in); err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to submit inquiry")
		return
	}
	util.JSON(w, http.StatusCreated, map[string]any{"message": "Thank you for contacting Gifted Hands. We will get back to you soon."})
}

// Admin auth
type loginReq struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

func (a *API) AdminLogin(w http.ResponseWriter, r *http.Request) {
	var req loginReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Username = util.Clean(req.Username)
	if req.Username == "" || req.Password == "" {
		util.Error(w, http.StatusBadRequest, "username and password are required")
		return
	}
	admin, err := a.Admins.GetByUsername(r.Context(), req.Username)
	if err != nil {
		util.Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err := auth.CheckPassword(admin.PasswordHash, req.Password); err != nil {
		util.Error(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	token, err := auth.GenerateToken(admin.ID, admin.Username, a.Cfg.JWTSecret, a.Cfg.AdminSessionHours)
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	util.JSON(w, http.StatusOK, map[string]any{"token": token, "admin": map[string]any{"id": admin.ID, "username": admin.Username, "full_name": admin.FullName}})
}

func (a *API) AdminListBookings(w http.ResponseWriter, r *http.Request) {
	items, err := a.Bookings.List(r.Context())
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to load bookings")
		return
	}
	util.JSON(w, http.StatusOK, items)
}

type statusReq struct {
	Status     string  `json:"status"`
	AdminNotes *string `json:"admin_notes"`
}

func (a *API) AdminUpdateBookingStatus(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		util.Error(w, http.StatusBadRequest, "invalid booking id")
		return
	}
	var req statusReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.Status = strings.ToLower(util.Clean(req.Status))
	switch req.Status {
	case "pending", "approved", "rejected", "completed", "cancelled":
	default:
		util.Error(w, http.StatusBadRequest, "invalid status")
		return
	}
	if err := a.Bookings.UpdateStatus(r.Context(), id, req.Status, req.AdminNotes); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			util.Error(w, http.StatusNotFound, "booking not found")
			return
		}
		if errors.Is(err, repository.ErrSlotTaken) {
			util.Error(w, http.StatusConflict, SlotTakenMessage)
			return
		}
		util.Error(w, http.StatusInternalServerError, "failed to update booking")
		return
	}
	if a.Sheets != nil {
		updated, getErr := a.Bookings.GetByID(r.Context(), id)
		if getErr != nil {
			log.Printf("booking %d google sheets sync skipped after status update: %v", id, getErr)
		} else {
			a.Sheets.SyncBooking(*updated)
		}
	}
	util.JSON(w, http.StatusOK, map[string]string{"message": "booking updated"})
}

func (a *API) AdminDeleteBooking(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		util.Error(w, http.StatusBadRequest, "invalid booking id")
		return
	}
	if err := a.Bookings.Delete(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			util.Error(w, http.StatusNotFound, "booking not found")
			return
		}
		util.Error(w, http.StatusInternalServerError, "failed to delete booking")
		return
	}
	util.JSON(w, http.StatusOK, map[string]string{"message": "booking deleted"})
}

func (a *API) AdminListInquiries(w http.ResponseWriter, r *http.Request) {
	items, err := a.Inquiries.List(r.Context())
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to load inquiries")
		return
	}
	util.JSON(w, http.StatusOK, items)
}

func (a *API) AdminListServices(w http.ResponseWriter, r *http.Request) {
	items, err := a.Services.ListAll(r.Context())
	if err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to load services")
		return
	}
	util.JSON(w, http.StatusOK, items)
}

type serviceReq struct {
	Name          string `json:"name"`
	Slug          string `json:"slug"`
	Category      string `json:"category"`
	Description   string `json:"description"`
	PriceLabel    string `json:"price_label"`
	DurationLabel string `json:"duration_label"`
	ImagePath     string `json:"image_path"`
	IsActive      *bool  `json:"is_active"`
}

func (a *API) AdminCreateService(w http.ResponseWriter, r *http.Request) {
	var req serviceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	s := models.Service{Name: util.Clean(req.Name), Slug: util.Clean(req.Slug), Category: util.Clean(req.Category), Description: util.Clean(req.Description), PriceLabel: util.Clean(req.PriceLabel), DurationLabel: util.Clean(req.DurationLabel), ImagePath: util.Clean(req.ImagePath), IsActive: true}
	if req.IsActive != nil {
		s.IsActive = *req.IsActive
	}
	if s.Name == "" || s.Slug == "" || s.Category == "" || s.Description == "" || s.ImagePath == "" {
		util.Error(w, http.StatusBadRequest, "name, slug, category, description and image_path are required")
		return
	}
	if s.PriceLabel == "" {
		s.PriceLabel = "Price on request"
	}
	if s.DurationLabel == "" {
		s.DurationLabel = "Duration on consultation"
	}
	if err := a.Services.Create(r.Context(), &s); err != nil {
		util.Error(w, http.StatusInternalServerError, "failed to create service")
		return
	}
	util.JSON(w, http.StatusCreated, s)
}

func (a *API) AdminUpdateService(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		util.Error(w, http.StatusBadRequest, "invalid service id")
		return
	}
	var req serviceReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		util.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	s := models.Service{ID: id, Name: util.Clean(req.Name), Slug: util.Clean(req.Slug), Category: util.Clean(req.Category), Description: util.Clean(req.Description), PriceLabel: util.Clean(req.PriceLabel), DurationLabel: util.Clean(req.DurationLabel), ImagePath: util.Clean(req.ImagePath), IsActive: true}
	if req.IsActive != nil {
		s.IsActive = *req.IsActive
	}
	if s.Name == "" || s.Slug == "" || s.Category == "" || s.Description == "" || s.ImagePath == "" {
		util.Error(w, http.StatusBadRequest, "name, slug, category, description and image_path are required")
		return
	}
	if s.PriceLabel == "" {
		s.PriceLabel = "Price on request"
	}
	if s.DurationLabel == "" {
		s.DurationLabel = "Duration on consultation"
	}
	if err := a.Services.Update(r.Context(), &s); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			util.Error(w, http.StatusNotFound, "service not found")
			return
		}
		util.Error(w, http.StatusInternalServerError, "failed to update service")
		return
	}
	util.JSON(w, http.StatusOK, map[string]string{"message": "service updated"})
}

func (a *API) AdminDeleteService(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		util.Error(w, http.StatusBadRequest, "invalid service id")
		return
	}
	if err := a.Services.Delete(r.Context(), id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			util.Error(w, http.StatusNotFound, "service not found")
			return
		}
		util.Error(w, http.StatusInternalServerError, "failed to delete service")
		return
	}
	util.JSON(w, http.StatusOK, map[string]string{"message": "service deleted"})
}
