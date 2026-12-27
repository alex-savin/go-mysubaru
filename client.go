package mysubaru

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alex-savin/go-mysubaru/v2/config"
	"resty.dev/v3"
)

// ErrDeviceNotRegistered indicates the device must complete 2FA/registration
// before authentication can succeed. Callers can detect it with errors.Is.
var ErrDeviceNotRegistered = errors.New("device is not registered")

// apiVersionRetryLimit is how many versions ahead of the current one are probed
// when an endpoint returns HTTP 404.
const apiVersionRetryLimit = 5

// requestTimeout bounds each individual HTTP attempt (the caller's context can
// impose a stricter overall deadline across retries).
const requestTimeout = 30 * time.Second

// sessionValidityWindow is how long a session is trusted after the last
// successful API response before ensureLogin makes a real round-trip.
// The backend expires idle sessions after 5 minutes; 4 leaves a safety margin.
const sessionValidityWindow = 4 * time.Minute

var (
	// apiVersionPrefixRe matches the leading /g2vNN version segment of a path.
	apiVersionPrefixRe = regexp.MustCompile(`^/g2v\d+`)
	// apiVersionNumRe matches the trailing version number of a version prefix.
	apiVersionNumRe = regexp.MustCompile(`\d+$`)
)

// Client represents a MySubaru API client that interacts with the MySubaru API.
type Client struct {
	credentials config.Credentials
	httpClient  *resty.Client
	country     string // USA | CA
	// stateMu guards session state mutated by auth/re-auth on background
	// goroutines while pollers/commands read it. It is a leaf lock: no other lock
	// is acquired while it is held.
	stateMu        sync.RWMutex
	contactMethods map[string]string // where 2FA codes can be sent, masked
	currentVin     string            // default vehicle (first on the account)
	selectedVin    string            // vehicle selected in the backend session; "" = unknown
	listOfVins     []string
	// loginBlockedErr is returned instead of logging in until loginBlockedUntil,
	// after the backend rejected the credentials.
	loginBlockedErr   error
	loginBlockedUntil time.Time
	// Liveness/auth flags are written from both inside and outside the request
	// lock, so they are atomic to stay race-free without lock-ordering concerns.
	isAuthenticated atomic.Bool
	isRegistered    atomic.Bool
	isAlive         atomic.Bool
	// apiVer holds the current API version prefix (e.g. "/g2v33"), advanced when
	// Subaru retires a version. versionProbes (guarded by reqMu) remembers paths
	// that returned 404 on every version, and until when not to probe them again.
	apiVer         atomic.Pointer[string]
	versionProbes  map[string]time.Time
	updateInterval int // seconds, DEFAULT_UPDATE_INTERVAL
	fetchInterval  int // seconds, DEFAULT_FETCH_INTERVAL
	logger         *slog.Logger
	metrics        config.MetricsRecorder
	// baseURL is the resolved API host: the config override when set, otherwise
	// the regional default from mobileAPIServer.
	baseURL string
	// loginAt is the unix time of the last login; needsLogin is set once the
	// backend rejected the session.
	loginAt    atomic.Int64
	needsLogin atomic.Bool
	// pinRejected blocks further remote commands after an invalid PIN, because
	// repeated attempts lock the PIN.
	pinRejected atomic.Bool
	// retryDelay is the first retry delay (doubled each time); commandPollDelay
	// is the interval between remote command status checks.
	retryDelay       time.Duration
	commandPollDelay time.Duration
	// lastValidated holds the unix time of the last proof the session is alive
	// (any successful API response). ensureLogin uses it to skip redundant
	// round-trips within sessionValidityWindow.
	lastValidated atomic.Int64
	// sessMu makes "validate session, select vehicle, send request" one atomic
	// step, because the selected vehicle is server-side session state shared by
	// all callers. Lock order: sessMu, reqMu, stateMu.
	sessMu sync.Mutex
	// reqMu serializes all HTTP requests and guards httpClient, which
	// clearSession swaps for one with a fresh cookie jar.
	reqMu sync.Mutex
}

// session-state accessors (guarded by stateMu) ------------------------------

func (c *Client) getCurrentVin() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.currentVin
}

func (c *Client) setCurrentVin(vin string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.currentVin = vin
}

func (c *Client) getSelectedVin() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.selectedVin
}

func (c *Client) setSelectedVin(vin string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.selectedVin = vin
}

// pin returns the PIN used for remote commands.
func (c *Client) pin() string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return c.credentials.PIN
}

// UpdatePIN replaces the PIN used for remote commands and lifts the block that
// a previously rejected PIN put on them.
func (c *Client) UpdatePIN(pin string) error {
	if err := ValidatePIN(pin); err != nil {
		return err
	}
	c.stateMu.Lock()
	c.credentials.PIN = pin
	c.stateMu.Unlock()
	c.pinRejected.Store(false)
	return nil
}

// PINRejected reports whether remote commands are blocked because MySubaru
// rejected the PIN. UpdatePIN lifts the block.
func (c *Client) PINRejected() bool {
	return c.pinRejected.Load()
}

func (c *Client) getVins() []string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return slices.Clone(c.listOfVins)
}

func (c *Client) hasVin(vin string) bool {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return slices.Contains(c.listOfVins, vin)
}

// setVins replaces the VIN list and returns the first VIN (or "" if empty).
func (c *Client) setVins(vins []string) string {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.listOfVins = vins
	if len(vins) > 0 {
		c.currentVin = vins[0]
		return vins[0]
	}
	return ""
}

// ContactMethods returns where MySubaru can send a verification code, for example
// {"userName": "j**e@example.com", "phone": "***-***-1234"}. The keys are the
// methods for RequestAuthCodeVia. It is empty unless Authenticate reported that
// 2FA is needed.
func (c *Client) ContactMethods() map[string]string {
	c.stateMu.RLock()
	defer c.stateMu.RUnlock()
	return maps.Clone(c.contactMethods)
}

func (c *Client) setContactMethods(dm map[string]string) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	c.contactMethods = dm
}

// getAPIVersion returns the current API version prefix, falling back to the
// package default when unset (e.g. a Client built without New, as in tests).
func (c *Client) getAPIVersion() string {
	if p := c.apiVer.Load(); p != nil && *p != "" {
		return *p
	}
	return MOBILE_API_VERSION
}

// applyAPIVersion rewrites a path's leading /g2vNN segment to the client's
// current version, so call sites can keep using the package default while the
// client transparently follows version bumps. Non-versioned paths pass through.
func (c *Client) applyAPIVersion(url string) string {
	if apiVersionPrefixRe.MatchString(url) {
		return apiVersionPrefixRe.ReplaceAllString(url, c.getAPIVersion())
	}
	return url
}

// newHTTPClient builds a resty client with the client's base URL and the
// mobile-app headers for its country. Used both at construction and when
// clearSession needs a fresh cookie jar.
func (c *Client) newHTTPClient() *resty.Client {
	httpClient := resty.New()
	httpClient.
		SetBaseURL(c.baseURL).
		SetHeaders(map[string]string{
			"User-Agent":       "Mozilla/5.0 (Linux; Android 10; Android SDK built for x86 Build/QSR1.191030.002; wv) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/74.0.3729.185 Mobile Safari/537.36",
			"Origin":           "file://",
			"X-Requested-With": mobileApp[c.country],
			"Accept-Language":  "en-US,en;q=0.9",
			"Accept-Encoding":  "gzip, deflate",
			"Accept":           "*/*"},
		)
	return httpClient
}

// New function creates a New MySubaru API client
func New(config *config.Config) (*Client, error) {
	metrics := config.Metrics
	if metrics == nil {
		metrics = &NoOpMetricsRecorder{}
	}

	client := &Client{
		credentials:    config.MySubaru.Credentials,
		country:        config.MySubaru.Region,
		updateInterval: DEFAULT_UPDATE_INTERVAL,
		fetchInterval:  DEFAULT_FETCH_INTERVAL,

		retryDelay:       time.Second,
		commandPollDelay: ServiceRequestPollDelay,
		logger:           config.Logger,
		metrics:          metrics,
	}
	client.baseURL = config.MySubaru.BaseURL
	if client.baseURL == "" {
		client.baseURL = mobileAPIServer[client.country]
	}
	initialVersion := MOBILE_API_VERSION
	client.apiVer.Store(&initialVersion)

	client.httpClient = client.newHTTPClient()

	// Don't authenticate during initialization - let Authenticate() method handle it
	return client, nil
}

// GetVehicleByVin retrieves a vehicle by its VIN from the client's list of vehicles.
func (c *Client) GetVehicleByVin(ctx context.Context, vin string) (*Vehicle, error) {
	var vehicle *Vehicle
	if c.hasVin(vin) {
		vd, err := c.fetchVehicleData(ctx, vin)
		if err != nil {
			c.logger.Error("error while fetching vehicle", "request", "GetVehicleByVin", "error", err.Error())
			return nil, fmt.Errorf("error while executing GetVehicleByVin request: %w", err)
		}

		vehicle = &Vehicle{
			Vin:                  vin,
			CarName:              vd.VehicleName,
			CarNickname:          vd.Nickname,
			ModelName:            vd.ModelName,
			ModelYear:            vd.ModelYear,
			ModelCode:            vd.ModelCode,
			ExtDescrip:           vd.ExtDescrip,
			IntDescrip:           vd.IntDescrip,
			TransCode:            vd.TransCode,
			EngineSize:           vd.EngineSize,
			VehicleKey:           vd.VehicleKey,
			LicensePlate:         vd.LicensePlate,
			LicensePlateState:    vd.LicensePlateState,
			Features:             vd.Features,
			SubscriptionFeatures: vd.SubscriptionFeatures,
			SubscriptionStatus:   vd.SubscriptionStatus,
			client:               c,
		}
		vehicle.Doors = make(map[string]Door)
		vehicle.Windows = make(map[string]Window)
		vehicle.Tires = make(map[string]Tire)
		vehicle.ClimateProfiles = make(map[string]ClimateProfile)
		vehicle.Troubles = make(map[string]Trouble)

		// Populate vehicle state - log errors but don't fail the entire vehicle creation
		if err := vehicle.GetVehicleStatus(ctx); err != nil {
			c.logger.Warn("failed to get vehicle status during vehicle initialization", "vin", vin, "error", err.Error())
		}
		if err := vehicle.GetVehicleCondition(ctx); err != nil {
			c.logger.Warn("failed to get vehicle condition during vehicle initialization", "vin", vin, "error", err.Error())
		}
		if err := vehicle.GetVehicleHealth(ctx); err != nil {
			c.logger.Warn("failed to get vehicle health during vehicle initialization", "vin", vin, "error", err.Error())
		}

		// Get climate presets - log errors but don't fail the entire vehicle creation
		if err := vehicle.GetClimatePresets(ctx); err != nil {
			c.logger.Warn("failed to get climate presets during vehicle initialization", "vin", vin, "error", err.Error())
		}

		if err := vehicle.GetClimateUserPresets(ctx); err != nil {
			c.logger.Warn("failed to get climate user presets during vehicle initialization", "vin", vin, "error", err.Error())
		}

		if err := vehicle.GetClimateQuickPresets(ctx); err != nil {
			c.logger.Warn("failed to get climate quick presets during vehicle initialization", "vin", vin, "error", err.Error())
		}

		return vehicle, nil
	}
	c.logger.Error("vin code is not in the list of the available vin codes", "request", "GetVehicleByVIN")
	return nil, errors.New("vin code is not in the list of the available vin codes")
}

// RequestAuthCodeVia requests a verification code for two-factor authentication
// (2FA), sent with one of the ContactMethods.
func (c *Client) RequestAuthCodeVia(ctx context.Context, method string) error {
	if _, ok := c.ContactMethods()[method]; !ok {
		return fmt.Errorf("unknown contact method: %q", method)
	}
	params := map[string]string{
		"contactMethod":      method,
		"languagePreference": "EN"}
	reqURL := MOBILE_API_VERSION + apiURLs["API_2FA_SEND_VERIFICATION"]
	if _, err := c.executeOnce(ctx, apiRequest{method: POST, url: reqURL, params: params}); err != nil {
		return fmt.Errorf("error while requesting a verification code: %w", err)
	}
	return nil
}

// RequestAuthCode requests an authentication code for two-factor authentication (2FA).
// It only works for an email address. RequestAuthCodeVia works for all methods.
// (?!^).(?=.*@)
// (?!^): This is a negative lookbehind assertion. It ensures that the matched character is not at the beginning of the string.
// .: This matches any single character (except newline, by default).
// (?=.*@): This is a positive lookahead assertion. It ensures that the matched character is followed by any characters (.*) and then an "@" symbol. This targets the username part of the email address.
func (c *Client) RequestAuthCode(ctx context.Context, email string) error {
	email, err := emailMasking(email)
	if err != nil {
		c.logger.Error("error while hiding email", "request", "RequestAuthCode", "error", err.Error())
		return fmt.Errorf("error while hiding email: %w", err)
	}

	known := false
	for _, address := range c.ContactMethods() {
		known = known || strings.Contains(strings.ToLower(address), strings.ToLower(email))
	}
	if !known {
		c.logger.Error("email is not in the list of contact methods", "request", "RequestAuthCode", "email", email)
		return errors.New("email is not in the list of contact methods: " + email)
	}

	params := map[string]string{
		"contactMethod":      email,
		"languagePreference": "EN"}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_2FA_SEND_VERIFICATION"]
	resp, err := c.executeOnce(ctx, apiRequest{method: POST, url: reqUrl, params: params})
	if err != nil {
		c.logger.Error("error while executing RequestAuthCode request", "request", "RequestAuthCode", "error", err.Error())
		return fmt.Errorf("error while executing RequestAuthCode request: %w", err)
	}
	c.logger.Debug("http request output", "request", "RequestAuthCode", "body", resp)

	return nil
}

// SubmitAuthCode submits the authentication code received from the RequestAuthCode method.
func (c *Client) SubmitAuthCode(ctx context.Context, code string, permanent bool) error {
	regex := regexp.MustCompile(`^\d{6}$`)
	if !regex.MatchString(code) {
		c.logger.Error("invalid verification code format", "request", "SubmitAuthCode", "code", code)
		return errors.New("invalid verification code format, must be 6 digits")
	}

	params := map[string]string{
		"deviceId":         c.credentials.DeviceID,
		"deviceName":       c.credentials.DeviceName,
		"verificationCode": code}
	if permanent {
		params["rememberDevice"] = "on"
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_2FA_AUTH_VERIFY"]
	resp, err := c.executeOnce(ctx, apiRequest{method: POST, url: reqUrl, params: params})
	if err != nil {
		c.logger.Error("error while executing SubmitAuthCode request", "request", "SubmitAuthCode", "error", err.Error())
		return fmt.Errorf("error while executing SubmitAuthCode request: %w", err)
	}
	c.logger.Debug("http request output", "request", "SubmitAuthCode", "body", resp)

	// Device registration does not always take effect immediately. The login
	// reuses the current session, because a device that is not remembered
	// permanently is registered for this session only.
	for attempt := 1; ; attempt++ {
		if err := sleepCtx(ctx, 3*c.retryDelay); err != nil {
			return err
		}
		c.sessMu.Lock()
		err := c.auth(ctx)
		c.sessMu.Unlock()
		if err == nil {
			break
		}
		if !errors.Is(err, ErrDeviceNotRegistered) || attempt == 5 {
			return fmt.Errorf("error while executing auth request: %w", err)
		}
	}

	return nil
}

// getContactMethods retrieves the available contact methods for two-factor authentication (2FA).
// {"success":true,"dataName":"dataMap","data":{"userName":"j**e@example.com","email":"j***n@example.com"}}
func (c *Client) getContactMethods(ctx context.Context) error {
	params := map[string]string{}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_2FA_CONTACT"]
	resp, err := c.executeOnce(ctx, apiRequest{method: POST, url: reqUrl, params: params})
	if err != nil {
		c.logger.Error("error while executing getContactMethods request", "request", "getContactMethods", "error", err.Error())
		return fmt.Errorf("error while executing getContactMethods request: %w", err)
	}
	c.logger.Debug("http request output", "request", "getContactMethods", "body", resp)

	var data map[string]any
	err = json.Unmarshal(resp.Data, &data)
	if err != nil {
		c.logger.Error("error while parsing json", "request", "getContactMethods", "error", err.Error())
		return fmt.Errorf("error while parsing contact methods response: %w", err)
	}
	methods := make(map[string]string)
	for method, address := range data {
		if s, ok := address.(string); ok && s != "" {
			methods[method] = s
		}
	}
	c.setContactMethods(methods)
	c.logger.Debug("contact methods successfully retrieved", "request", "getContactMethods", "methods", methods)

	return nil
}

// GetAppStatus queries the MySubaru availability/maintenance gate
// (appStatus.json). The mobile app checks it before login; a success=false
// reply means the backend is in a maintenance window, which is reported as
// (false, nil) — not an error — so callers can distinguish "API down for
// maintenance" from a transport failure. No authentication is required.
func (c *Client) GetAppStatus(ctx context.Context) (bool, error) {
	reqURL := MOBILE_API_VERSION + apiURLs["API_APP_STATUS"]
	// Single attempt: a "down for maintenance" reply must not be ground through
	// the retry/backoff loop before being reported.
	resp, err := c.executeOnce(ctx, apiRequest{method: GET, url: reqURL, params: map[string]string{"_": timestamp()}})
	if err != nil {
		var apiErr APIError
		if errors.As(err, &apiErr) && apiErr.Code != ErrNetworkError.Code && !strings.HasPrefix(apiErr.Code, "HTTP_") {
			// The backend answered with success=false: unavailable, not broken.
			c.logger.Warn("MySubaru API reports unavailable", "request", "GetAppStatus", "code", apiErr.Code)
			return false, nil
		}
		c.logger.Error("error while executing GetAppStatus request", "request", "GetAppStatus", "error", err.Error())
		return false, fmt.Errorf("GetAppStatus request failed: %w", err)
	}
	return resp.Success, nil
}

// Logout terminates the session on the MySubaru backend (invalidateSession.json)
// and clears the client's local auth state. Device registration is permanent and
// survives logout. A session that is already expired or invalid on the backend
// is treated as a successful logout.
func (c *Client) Logout(ctx context.Context) error {
	reqURL := MOBILE_API_VERSION + apiURLs["API_INVALIDATE_SESSION"]
	// Single attempt: retrying (or re-authenticating) while tearing the session
	// down would defeat the purpose.
	_, err := c.executeOnce(ctx, apiRequest{method: GET, url: reqURL, params: map[string]string{"_": timestamp()}})

	c.isAuthenticated.Store(false)
	c.invalidateSession()

	if err != nil && !IsSessionError(err) {
		c.logger.Warn("error while invalidating session", "request", "Logout", "error", err.Error())
		return fmt.Errorf("Logout request failed: %w", err)
	}
	c.logger.Debug("session invalidated", "request", "Logout")
	return nil
}

// Authenticate attempts to authenticate the client. needs2FA reports that the
// device must complete 2FA/device registration (via RequestAuthCode and
// SubmitAuthCode) before authentication can succeed; transport/parse errors are
// NOT treated as 2FA-required — they are genuine failures.
func (c *Client) Authenticate(ctx context.Context) (ok bool, needs2FA bool, err error) {
	err = c.withRetry(ctx, apiURLs["API_LOGIN"], false, maxRequestRetries, func() error {
		c.sessMu.Lock()
		defer c.sessMu.Unlock()
		return c.login(ctx)
	})
	return err == nil, errors.Is(err, ErrDeviceNotRegistered), err
}

// auth sends one login request. Callers must hold sessMu.
func (c *Client) auth(ctx context.Context) error {
	resp, err := c.executeOnce(ctx, apiRequest{
		method: POST,
		url:    MOBILE_API_VERSION + apiURLs["API_LOGIN"],
		params: map[string]string{
			"env":           "cloudprod",
			"deviceType":    "android",
			"loginUsername": c.credentials.Username,
			"password":      c.credentials.Password,
			"deviceId":      c.credentials.DeviceID,
			"passwordToken": "",
			"selectedVin":   "",
			"pushToken":     "",
		},
	})
	if err != nil {
		return fmt.Errorf("error while executing auth request: %w", err)
	}

	var sd SessionData
	if err := json.Unmarshal(resp.Data, &sd); err != nil {
		return fmt.Errorf("failed to parse auth response: %w", err)
	}

	if !sd.DeviceRegistered {
		if err := c.getContactMethods(ctx); err != nil {
			return fmt.Errorf("error while getting contact methods: %w", err)
		}
		c.logger.Error("device is not registered", "request", "auth", "deviceId", c.credentials.DeviceID)
		return fmt.Errorf("%w: %s", ErrDeviceNotRegistered, c.credentials.DeviceID)
	}
	c.updateRegistration(&sd)

	if len(sd.Vehicles) == 0 {
		return ErrNoVehicles
	}
	c.setVins(sessionVins(&sd)) // replaces (not appends) so re-auth doesn't duplicate VINs

	// The new session has no vehicle selected yet.
	c.setSelectedVin("")
	c.loginAt.Store(time.Now().Unix())
	c.needsLogin.Store(false)
	c.logger.Debug("MySubaru API client authenticated")
	return nil
}

func (c *Client) updateRegistration(sd *SessionData) {
	if sd.DeviceRegistered && sd.RegisteredDevicePermanent {
		c.isAuthenticated.Store(true)
		c.isRegistered.Store(true)
		c.isAlive.Store(true)
	}
}

func sessionVins(sd *SessionData) []string {
	vins := make([]string, 0, len(sd.Vehicles))
	for i := range sd.Vehicles {
		vins = append(vins, sd.Vehicles[i].Vin)
	}
	return vins
}

// validateSession reports whether a live session exists, logging in again when
// needed.
func (c *Client) validateSession(ctx context.Context) bool {
	c.sessMu.Lock()
	defer c.sessMu.Unlock()
	return c.ensureSession(ctx, "") == nil
}

// SelectVehicle selects a vehicle by its VIN. If no VIN is provided, it uses the current VIN.
func (c *Client) SelectVehicle(ctx context.Context, vin string) (*VehicleData, error) {
	if vin == "" {
		vin = c.getCurrentVin()
	}
	if err := ValidateVIN(vin); err != nil {
		return nil, err
	}
	return c.fetchVehicleData(ctx, vin)
}

// fetchVehicleData selects a vehicle and returns its details.
func (c *Client) fetchVehicleData(ctx context.Context, vin string) (*VehicleData, error) {
	var vd *VehicleData
	err := c.withRetry(ctx, apiURLs["API_SELECT_VEHICLE"], false, maxRequestRetries, func() error {
		c.sessMu.Lock()
		defer c.sessMu.Unlock()
		if err := c.ensureSession(ctx, ""); err != nil {
			return err
		}
		var err error
		vd, err = c.selectVehicle(ctx, vin)
		return err
	})
	return vd, err
}

// GetVehicles retrieves a list of vehicles associated with the client's account.
func (c *Client) GetVehicles(ctx context.Context) ([]*Vehicle, error) {
	var vehicles []*Vehicle
	for _, vin := range c.getVins() {
		vehicle, err := c.GetVehicleByVin(ctx, vin)
		if err != nil {
			return nil, fmt.Errorf("cannot get vehicle data: %w", err)
		}
		vehicles = append(vehicles, vehicle)
	}
	return vehicles, nil
}

// RefreshVehicles reloads the list of vehicles on the account.
func (c *Client) RefreshVehicles(ctx context.Context) error {
	resp, err := c.do(ctx, apiRequest{
		method:  GET,
		url:     MOBILE_API_VERSION + apiURLs["API_REFRESH_VEHICLES"],
		session: true,
		retries: maxRequestRetries,
	})
	if err != nil {
		return fmt.Errorf("RefreshVehicles request failed: %w", err)
	}
	var sd SessionData
	if err := json.Unmarshal(resp.Data, &sd); err != nil {
		return fmt.Errorf("failed to parse RefreshVehicles response: %w", err)
	}

	c.updateRegistration(&sd)
	vins := sessionVins(&sd)
	c.setVins(vins)
	c.setSelectedVin("") // refreshing may change the backend's selection
	c.logger.Info("vehicles refreshed successfully", "count", len(vins))
	return nil
}

// RemoteUnlock unlocks the vehicle remotely and waits for the vehicle to
// confirm it.
func (c *Client) RemoteUnlock(ctx context.Context, vin string) error {
	if !c.hasVin(vin) {
		return errors.New("VIN not in list")
	}
	vd, err := c.fetchVehicleData(ctx, vin)
	if err != nil {
		return fmt.Errorf("failed to select vehicle: %w", err)
	}
	v := &Vehicle{Vin: vin, Features: vd.Features, SubscriptionFeatures: vd.SubscriptionFeatures, client: c}
	ch, err := v.Unlock(ctx)
	if err != nil {
		return err
	}
	for range ch { //nolint:revive // drain until the command has ended
	}
	if err := v.LastCommandError(); err != nil {
		return fmt.Errorf("RemoteUnlock failed: %w", err)
	}
	c.logger.Info("Vehicle unlocked successfully", "vin", vin)
	return nil
}
