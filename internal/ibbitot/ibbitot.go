// Package ibbitot provides a service that determines if Bailey is in the office
package ibbitot

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"github.com/baely/txn/internal/balance"
)

// Melbourne timezone for all operations
var melbourneLocation = must(time.LoadLocation("Australia/Melbourne"))

// PresenceService tracks presence based on manual admin updates
type PresenceService struct {
	router          chi.Router
	logger          *slog.Logger
	mutex           sync.RWMutex
	webInOffice     bool // shown on the web page (and Slack)
	jsonInOffice    bool // returned by /raw and /json
	subtitle        string
	lastUpdated     time.Time
	indexPage       []byte
	slackWebhookURL string
	adminSecretCode string
	apiKey          string
	cacheFilePath   string
}

// Config contains configuration for the PresenceService
type Config struct {
	Logger          *slog.Logger
	SlackWebhookURL string
	AdminSecretCode string
	CacheDir        string
	APIKey          string
}

// DefaultConfig returns the default service configuration
func DefaultConfig() *Config {
	cacheDir := os.Getenv("CACHE_DIR")
	if cacheDir == "" {
		cacheDir = "/data"
	}
	return &Config{
		Logger:          slog.Default(),
		SlackWebhookURL: os.Getenv("SLACK_WEBHOOK"),
		AdminSecretCode: os.Getenv("ADMIN_SECRET_CODE"),
		CacheDir:        cacheDir,
		APIKey:          os.Getenv("IBBITOT_API_KEY"),
	}
}

// New creates a new PresenceService with default configuration
func New() *PresenceService {
	return NewWithConfig(DefaultConfig())
}

// NewWithConfig creates a new PresenceService with custom configuration
func NewWithConfig(cfg *Config) *PresenceService {
	s := &PresenceService{
		logger:          cfg.Logger,
		slackWebhookURL: strings.TrimSpace(cfg.SlackWebhookURL),
		adminSecretCode: strings.TrimSpace(cfg.AdminSecretCode),
		apiKey:          strings.TrimSpace(cfg.APIKey),
		cacheFilePath:   filepath.Join(cfg.CacheDir, "ibbitot-cache.json"),
	}

	// Setup router with standard middleware
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)

	// Register routes
	r.Get("/raw", s.handleRawStatus)
	r.Get("/json", s.handleJSONStatus)
	r.Get("/", s.handleIndexPage)
	r.Get("/favicon.ico", s.handleFavicon)
	r.Get("/admin", s.handleAdminPage)
	r.Post("/admin", s.handleAdminPage)
	r.Post("/admin/update", s.handleAdminUpdate)
	r.Post("/api/update", s.handleAPIUpdate)

	s.router = r

	// Load cached state from file if it exists
	s.loadCacheFromFile()

	// Initialize page
	s.refreshPage()

	// Start daily refresher
	go s.runDailyRefresher()

	return s
}

// Chi returns the router for this service
func (s *PresenceService) Chi() chi.Router {
	return s.router
}

// HandleEvent processes transaction events from the webhook service
// It implements the balance.TransactionEventHandler interface
// This is now a no-op since we don't use transaction data anymore
func (s *PresenceService) HandleEvent(event balance.TransactionEvent) error {
	s.logger.Debug("Received transaction event (ignored)",
		"description", event.Transaction.Attributes.Description,
		"amount", event.Transaction.Attributes.Amount.Value)
	return nil
}

// Embedded static assets
var (
	//go:embed index.html
	indexHTML string

	//go:embed admin.html
	adminHTML string

	adminTemplate = template.Must(template.New("admin").Parse(adminHTML))

	redirectTemplate = template.Must(template.New("redirect").Parse(`<!DOCTYPE html>
<html>
<head><title>Redirecting...</title></head>
<body>
<form id="redirect" method="POST" action="/admin">
<input type="hidden" name="secret_code" value="{{.}}">
</form>
<script>document.getElementById('redirect').submit();</script>
</body>
</html>`))

	//go:embed coffee-cup.png
	coffeeCup []byte
)

// handleRawStatus returns a simple yes/no response indicating presence
func (s *PresenceService) handleRawStatus(w http.ResponseWriter, r *http.Request) {
	s.logger.Info("Raw status request received")

	status := s.getPresenceStatus()
	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write([]byte(status))
}

// handleJSONStatus returns the presence status as JSON
func (s *PresenceService) handleJSONStatus(w http.ResponseWriter, r *http.Request) {
	s.mutex.RLock()
	payload := struct {
		Status      string `json:"status"`
		Description string `json:"description"`
	}{Status: yesNo(s.jsonInOffice)}
	if s.jsonInOffice {
		payload.Description = s.subtitle
	}
	s.mutex.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		s.logger.Error("Failed to write JSON status", "error", err)
	}
}

// handleIndexPage serves the main HTML page
func (s *PresenceService) handleIndexPage(w http.ResponseWriter, r *http.Request) {
	s.logger.Info("Index page request received")

	s.mutex.RLock()
	page := s.indexPage
	s.mutex.RUnlock()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Pragma", "no-cache")
	w.Header().Set("Expires", "0")
	w.Write(page)
}

// handleFavicon serves the favicon
func (s *PresenceService) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
	w.Write(coffeeCup)
}

// handleAdminPage serves the admin interface
func (s *PresenceService) handleAdminPage(w http.ResponseWriter, r *http.Request) {
	s.logger.Info("Admin page request received", "method", r.Method)

	// Check secret code
	var providedCode string
	if r.Method == "POST" {
		r.ParseForm()
		providedCode = r.FormValue("secret_code")
	} else {
		providedCode = r.URL.Query().Get("code")
	}

	// If no code provided or wrong code, show password entry
	if providedCode != s.adminSecretCode || s.adminSecretCode == "" {
		s.logger.Warn("Invalid admin access attempt")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`<!DOCTYPE html>
<html>
<head>
	<title>Admin Access</title>
	<style>
		body { font-family: 'Helvetica Neue', Arial, sans-serif; max-width: 400px; margin: 100px auto; padding: 20px; }
		input[type="password"] { width: 100%; padding: 10px; margin: 10px 0; font-size: 16px; }
		button { width: 100%; padding: 12px; background: #007AFF; color: white; border: none; font-size: 16px; cursor: pointer; border-radius: 5px; }
		button:hover { background: #0051D5; }
	</style>
</head>
<body>
	<h2>Admin Access Required</h2>
	<form method="POST">
		<input type="password" name="secret_code" placeholder="Enter secret code" required>
		<button type="submit">Access</button>
	</form>
</body>
</html>`))
		return
	}

	// Valid code - show admin interface
	s.mutex.RLock()
	data := struct {
		SecretCode   string
		WebInOffice  bool
		JSONInOffice bool
		Subtitle     string
	}{
		SecretCode:   providedCode,
		WebInOffice:  s.webInOffice,
		JSONInOffice: s.jsonInOffice,
		Subtitle:     s.subtitle,
	}
	s.mutex.RUnlock()

	var page bytes.Buffer
	if err := adminTemplate.Execute(&page, data); err != nil {
		s.logger.Error("Failed to render admin page", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Write(page.Bytes())
}

// handleAdminUpdate processes admin form submissions
func (s *PresenceService) handleAdminUpdate(w http.ResponseWriter, r *http.Request) {
	s.logger.Info("Admin update request received")

	r.ParseForm()

	// Verify secret code
	secretCode := r.FormValue("secret_code")
	if secretCode != s.adminSecretCode || s.adminSecretCode == "" {
		s.logger.Warn("Invalid admin update attempt")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	// Get form values
	webInOffice := r.FormValue("web_status") == "yes"
	jsonInOffice := r.FormValue("json_status") == "yes"
	subtitle := r.FormValue("subtitle")

	s.logger.Info("Updating office status",
		"web_in_office", webInOffice,
		"json_in_office", jsonInOffice,
		"subtitle", subtitle)

	s.updateStatus(webInOffice, jsonInOffice, subtitle)

	// Redirect back to admin page (send code via POST)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := redirectTemplate.Execute(w, secretCode); err != nil {
		s.logger.Error("Failed to render redirect", "error", err)
	}
}

// handleAPIUpdate processes JSON API updates with Bearer token auth
func (s *PresenceService) handleAPIUpdate(w http.ResponseWriter, r *http.Request) {
	s.logger.Info("API update request received")

	// Verify API key
	if s.apiKey == "" {
		s.logger.Warn("API update attempted but no API key configured")
		http.Error(w, "API not configured", http.StatusServiceUnavailable)
		return
	}

	auth := r.Header.Get("Authorization")
	if auth != "Bearer "+s.apiKey {
		s.logger.Warn("Invalid API key")
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	var body struct {
		Status      string `json:"status"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Invalid JSON", http.StatusBadRequest)
		return
	}

	if body.Status != "yes" && body.Status != "no" {
		http.Error(w, "Status must be \"yes\" or \"no\"", http.StatusBadRequest)
		return
	}

	isInOffice := body.Status == "yes"

	s.logger.Info("API updating office status",
		"is_in_office", isInOffice,
		"description", body.Description)

	s.updateStatus(isInOffice, isInOffice, body.Description)

	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"status":"ok"}`))
}

// updateStatus updates the web and JSON office statuses and the subtitle
func (s *PresenceService) updateStatus(webInOffice, jsonInOffice bool, subtitle string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.webInOffice = webInOffice
	s.jsonInOffice = jsonInOffice
	s.subtitle = strings.TrimSpace(subtitle)
	s.lastUpdated = time.Now()

	s.refreshPageWithoutLock()

	// Persist cache to file asynchronously
	go s.saveCacheToFile()
}

// getPresenceStatus returns the current machine-readable presence status
func (s *PresenceService) getPresenceStatus() string {
	s.mutex.RLock()
	defer s.mutex.RUnlock()

	return yesNo(s.jsonInOffice)
}

// refreshPage updates the index page with current data
func (s *PresenceService) refreshPage() {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.refreshPageWithoutLock()
}

// refreshPageWithoutLock updates the index page with current data without acquiring the mutex
// Caller must hold the mutex lock before calling this function
func (s *PresenceService) refreshPageWithoutLock() {
	status := yesNo(s.webInOffice)

	description := s.getPresenceDescription()
	newPage := []byte(fmt.Sprintf(indexHTML, status, description))

	// Check if the page content has changed
	changed := !bytes.Equal(s.indexPage, newPage)
	s.indexPage = newPage

	// Notify Slack if the page changed
	if changed && s.slackWebhookURL != "" {
		// Create local copies of variables needed for the goroutine
		statusCopy := status
		descCopy := description

		go func(status, description string) {
			s.notifySlack(status, description)
		}(statusCopy, descCopy)
	}
}

// getPresenceDescription returns the current subtitle
func (s *PresenceService) getPresenceDescription() string {
	if !s.webInOffice || s.subtitle == "" {
		return ""
	}
	return s.subtitle
}

// notifySlack sends a notification to Slack when presence status changes
func (s *PresenceService) notifySlack(status, description string) {
	if s.slackWebhookURL == "" {
		return
	}

	payload := struct {
		Status      string `json:"status"`
		Description string `json:"description"`
	}{
		Status:      status,
		Description: description,
	}

	data, err := json.Marshal(payload)
	if err != nil {
		s.logger.Error("Failed to marshal Slack payload", "error", err)
		return
	}

	resp, err := http.Post(s.slackWebhookURL, "application/json", bytes.NewReader(data))
	if err != nil {
		s.logger.Error("Failed to send Slack notification", "error", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		s.logger.Error("Slack notification failed", "status", resp.Status)
	}
}

// runDailyRefresher refreshes the page once per day at midnight and resets status
func (s *PresenceService) runDailyRefresher() {
	s.logger.Info("Starting daily page refresher")

	for {
		now := time.Now().In(melbourneLocation)
		nextMidnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 10, 0, melbourneLocation)
		timeToWait := nextMidnight.Sub(now)

		s.logger.Debug("Daily refresher cycle",
			"current_time", now.Format(time.RFC3339),
			"next_refresh", nextMidnight.Format(time.RFC3339),
			"wait_duration", timeToWait.String())

		// Wait until midnight
		time.Sleep(timeToWait)

		// Reset status to "no" at midnight
		s.logger.Info("Daily reset: setting status to 'no'")
		s.updateStatus(false, false, "")

		// Short sleep to avoid potential race conditions
		time.Sleep(time.Second)
	}
}

// Helper functions

// yesNo converts a presence flag to its "yes"/"no" representation
func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// must panics if the given error is not nil
func must[T any](t T, err error) T {
	if err != nil {
		panic(err)
	}
	return t
}

// cacheData represents the structure of the cached data file
type cacheData struct {
	// IsInOffice is the web page status (name kept for existing cache files)
	IsInOffice bool `json:"is_in_office"`
	// JSONInOffice is nil in cache files written before the statuses were split
	JSONInOffice *bool     `json:"json_in_office,omitempty"`
	Subtitle     string    `json:"subtitle"`
	LastUpdated  time.Time `json:"last_updated"`
}

// saveCacheToFile persists the cached state to disk
func (s *PresenceService) saveCacheToFile() {
	s.mutex.RLock()
	jsonInOffice := s.jsonInOffice
	cache := cacheData{
		IsInOffice:   s.webInOffice,
		JSONInOffice: &jsonInOffice,
		Subtitle:     s.subtitle,
		LastUpdated:  s.lastUpdated,
	}
	s.mutex.RUnlock()

	data, err := json.Marshal(cache)
	if err != nil {
		s.logger.Error("Failed to marshal cache data", "error", err)
		return
	}

	// Ensure the directory exists
	dir := filepath.Dir(s.cacheFilePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		s.logger.Error("Failed to create cache directory", "error", err, "path", dir)
		return
	}

	// Write the file
	if err := os.WriteFile(s.cacheFilePath, data, 0644); err != nil {
		s.logger.Error("Failed to write cache file", "error", err, "path", s.cacheFilePath)
		return
	}

	s.logger.Info("Cache saved to file", "path", s.cacheFilePath)
}

// loadCacheFromFile loads the cached state from disk
func (s *PresenceService) loadCacheFromFile() {
	data, err := os.ReadFile(s.cacheFilePath)
	if err != nil {
		if os.IsNotExist(err) {
			s.logger.Info("No cache file found, starting fresh", "path", s.cacheFilePath)
		} else {
			s.logger.Error("Failed to read cache file", "error", err, "path", s.cacheFilePath)
		}
		return
	}

	var cache cacheData
	if err := json.Unmarshal(data, &cache); err != nil {
		s.logger.Error("Failed to unmarshal cache data", "error", err)
		return
	}

	s.mutex.Lock()
	s.webInOffice = cache.IsInOffice
	s.jsonInOffice = cache.IsInOffice
	if cache.JSONInOffice != nil {
		s.jsonInOffice = *cache.JSONInOffice
	}
	s.subtitle = cache.Subtitle
	s.lastUpdated = cache.LastUpdated
	s.mutex.Unlock()

	s.logger.Info("Cache loaded from file",
		"path", s.cacheFilePath,
		"is_in_office", cache.IsInOffice,
		"subtitle", cache.Subtitle)
}
