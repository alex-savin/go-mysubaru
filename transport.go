package mysubaru

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxRequestRetries is how many times a failed read is repeated.
const maxRequestRetries = 3

// maxSessionAge forces a fresh login even when the backend still accepts the
// session: validateSession.json can keep accepting a session that every other
// endpoint already rejects.
const maxSessionAge = 240 * time.Minute

// loginBlockDuration is how long logins are withheld after the backend rejects
// the credentials. Repeating a rejected login counts towards an account lockout.
const loginBlockDuration = time.Hour

// versionProbeCooldown is how long a path that returned 404 on every candidate
// API version is left alone before it is allowed to trigger another probe.
const versionProbeCooldown = time.Hour

// apiRequest describes one MySubaru API call.
type apiRequest struct {
	method string
	url    string            // path including the default /g2vNN prefix
	params map[string]string // query (GET) or form/JSON body (POST)
	body   any               // JSON body; takes precedence over params
	asJSON bool              // send params as JSON rather than a form
	// session requests a live login before sending; vin additionally requests
	// that this vehicle is the one selected in the backend session.
	session bool
	vin     string
	// retries is the number of repeats allowed for a failed call.
	retries int
}

// preflightError marks a failure that happened before the request itself was
// sent (validating the session, logging in or selecting the vehicle), which
// makes repeating the call safe even if it changes state.
type preflightError struct{ err error }

func (e preflightError) Error() string { return e.err.Error() }
func (e preflightError) Unwrap() error { return e.err }

// do sends a request, repeating it when that is both useful and safe.
func (c *Client) do(ctx context.Context, r apiRequest) (*Response, error) {
	var resp *Response
	err := c.withRetry(ctx, r.url, r.method != GET, r.retries, func() error {
		var attemptErr error
		resp, attemptErr = c.attempt(ctx, r)
		return attemptErr
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// attempt performs one try. The session check, the vehicle selection and the
// request run under sessMu: the backend keeps a single selected vehicle per
// session, so they must not interleave with calls for another vehicle.
func (c *Client) attempt(ctx context.Context, r apiRequest) (*Response, error) {
	if r.session {
		c.sessMu.Lock()
		defer c.sessMu.Unlock()
		if err := c.ensureSession(ctx, r.vin); err != nil {
			return nil, preflightError{err}
		}
	}
	return c.executeOnce(ctx, r)
}

// withRetry runs fn until it succeeds, fails permanently or runs out of
// retries. An expired session is renewed and retried once, without delay.
func (c *Client) withRetry(ctx context.Context, name string, changesState bool, retries int, fn func() error) error {
	sessionRenewed := false
	for attempt := 0; ; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || attempt >= retries || !canRetry(err, changesState) {
			return unwrapPreflight(err)
		}

		c.metrics.RecordRetry(name, attempt+1)
		if IsSessionError(err) {
			if sessionRenewed {
				return unwrapPreflight(err)
			}
			sessionRenewed = true
			c.logger.Info("session rejected by MySubaru; logging in again", "error", err.Error())
			continue
		}

		wait := min(c.retryDelay<<attempt, 30*time.Second)
		if errors.Is(err, ErrServiceInProgress) {
			wait = 10 * c.retryDelay // the vehicle is busy with another command
		}
		c.logger.Debug("request failed, will retry", "attempt", attempt+1, "maxRetries", retries, "wait", wait, "error", err.Error())
		if sleepErr := sleepCtx(ctx, wait); sleepErr != nil {
			return sleepErr
		}
	}
}

// loginRejectedError marks a credentials error that came from the login itself,
// as opposed to a remote command rejected for its PIN with the same error code.
type loginRejectedError struct{ err error }

func (e loginRejectedError) Error() string { return e.err.Error() }
func (e loginRejectedError) Unwrap() error { return e.err }

func unwrapPreflight(err error) error {
	var pre preflightError
	if errors.As(err, &pre) {
		return pre.err
	}
	return err
}

// canRetry decides whether repeating a failed call is safe. A state-changing
// call (remote command, saved setting, roadside request, ...) is repeated only
// when it is certain the backend did not act on it: after a dropped connection
// the command may well have reached the vehicle.
func canRetry(err error, changesState bool) bool {
	if !IsRetryableError(err) {
		return false
	}
	var pre preflightError
	if !changesState || errors.As(err, &pre) {
		return true
	}
	var apiErr APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case apiErrors["API_ERROR_INVALID_TOKEN"],
		apiErrors["API_ERROR_SOA_403"],
		ErrInvalidSession.Code,
		ErrSessionExpired.Code,
		ErrServiceInProgress.Code,
		apiErrors["API_ERROR_VEHICLE_SETUP"]:
		return true
	}
	return false
}

// ensureSession makes sure the client is logged in and, when vin is set, that
// this vehicle is selected in the backend session. Callers must hold sessMu.
func (c *Client) ensureSession(ctx context.Context, vin string) error {
	if err := c.ensureLogin(ctx); err != nil {
		return err
	}
	if vin != "" && c.getSelectedVin() != vin {
		_, err := c.selectVehicle(ctx, vin)
		return err
	}
	return nil
}

func (c *Client) ensureLogin(ctx context.Context) error {
	loginAt := c.loginAt.Load()
	if loginAt == 0 || c.needsLogin.Load() {
		return c.login(ctx)
	}
	if time.Since(time.Unix(loginAt, 0)) > maxSessionAge {
		c.logger.Debug("session is older than the maximum age; logging in again")
		return c.login(ctx)
	}
	// Any successful API response proves the session alive for a while, so skip
	// the extra round-trip inside that window.
	if last := c.lastValidated.Load(); last > 0 && time.Since(time.Unix(last, 0)) < sessionValidityWindow {
		return nil
	}

	_, err := c.executeOnce(ctx, apiRequest{method: GET, url: MOBILE_API_VERSION + apiURLs["API_VALIDATE_SESSION"]})
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNetworkError) || ctx.Err() != nil {
		return err // logging in would fail the same way
	}
	c.logger.Debug("session is no longer valid; logging in again", "error", err.Error())
	return c.login(ctx)
}

// login starts a new backend session. Callers must hold sessMu.
func (c *Client) login(ctx context.Context) error {
	c.stateMu.RLock()
	blockedErr, blockedUntil := c.loginBlockedErr, c.loginBlockedUntil
	c.stateMu.RUnlock()
	if blockedErr != nil && time.Now().Before(blockedUntil) {
		return blockedErr
	}

	// Start from an empty cookie jar so a dead session cookie is never reused.
	c.clearSession()
	err := c.auth(ctx)
	if IsCredentialsError(err) {
		err = loginRejectedError{err}
		c.stateMu.Lock()
		c.loginBlockedErr, c.loginBlockedUntil = err, time.Now().Add(loginBlockDuration)
		c.stateMu.Unlock()
		c.logger.Error("MySubaru rejected the login; not trying again for a while to avoid locking the account",
			"retry_after", loginBlockDuration.String(), "error", err.Error())
	}
	return err
}

// selectVehicle selects vin in the backend session. Callers must hold sessMu.
func (c *Client) selectVehicle(ctx context.Context, vin string) (*VehicleData, error) {
	resp, err := c.executeOnce(ctx, apiRequest{
		method: GET,
		url:    MOBILE_API_VERSION + apiURLs["API_SELECT_VEHICLE"],
		params: map[string]string{"vin": vin, "_": timestamp()},
	})
	if err != nil {
		c.setSelectedVin("") // unknown: force a new selection next time
		return nil, fmt.Errorf("error while selecting vehicle: %w", err)
	}
	var vd VehicleData
	if err := json.Unmarshal(resp.Data, &vd); err != nil {
		c.setSelectedVin("")
		return nil, fmt.Errorf("error while parsing vehicle selection response: %w", err)
	}
	c.setSelectedVin(vin)
	return &vd, nil
}

// clearSession drops all cookies and forgets the login, so that the next call
// that needs a session logs in again.
func (c *Client) clearSession() {
	c.reqMu.Lock()
	c.httpClient = c.newHTTPClient()
	c.reqMu.Unlock()
	c.invalidateSession()
}

// invalidateSession marks the session unusable. Unlike clearSession it does not
// touch the HTTP client, so it is safe to call while a request is in flight.
func (c *Client) invalidateSession() {
	c.isAlive.Store(false)
	c.lastValidated.Store(0)
	c.needsLogin.Store(true)
	c.setSelectedVin("")
}

// httpResult is a fully read HTTP response.
type httpResult struct {
	status int
	body   []byte
}

// send performs one HTTP exchange. Callers must hold reqMu.
func (c *Client) send(ctx context.Context, r apiRequest, path string) (httpResult, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	req := c.httpClient.R().SetContext(ctx)
	if r.method == GET {
		req.SetQueryParams(r.params)
	} else {
		switch {
		case r.body != nil:
			req.SetHeader("Content-Type", "application/json").SetBody(r.body)
		case r.asJSON:
			req.SetBody(r.params)
		default:
			req.SetFormData(r.params)
		}
	}
	// Cookies are kept by the client's cookie jar.
	resp, err := req.Execute(r.method, path)
	if err != nil {
		return httpResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return httpResult{}, fmt.Errorf("failed to read response body: %w", err)
	}
	return httpResult{status: resp.StatusCode(), body: body}, nil
}

// sendVersioned sends the request with the current API version. Subaru retires
// old versions with a 404, so on a 404 it probes the next few versions, and
// switches only to one that really answers. A 404 that every version returns
// just means the endpoint does not exist. Callers must hold reqMu.
func (c *Client) sendVersioned(ctx context.Context, r apiRequest) (httpResult, error) {
	res, err := c.send(ctx, r, c.applyAPIVersion(r.url))
	if err != nil || res.status != http.StatusNotFound || !apiVersionPrefixRe.MatchString(r.url) {
		return res, err
	}
	if until, ok := c.versionProbes[r.url]; ok && time.Now().Before(until) {
		return res, nil
	}

	current := c.getAPIVersion()
	for step := 1; step <= apiVersionRetryLimit; step++ {
		candidate, ok := nextAPIVersion(current, step)
		if !ok {
			break
		}
		probe, probeErr := c.send(ctx, r, apiVersionPrefixRe.ReplaceAllString(r.url, candidate))
		if probeErr != nil {
			return probe, probeErr
		}
		if probe.status == http.StatusNotFound {
			continue
		}
		if probe.status == http.StatusUnauthorized || (isStatusSuccess(probe.status) && !isHTMLResponse(probe.body)) {
			c.apiVer.Store(&candidate)
			c.versionProbes = nil
			c.logger.Warn("MySubaru API version changed", "from", current, "to", candidate)
		}
		return probe, nil
	}

	if c.versionProbes == nil {
		c.versionProbes = make(map[string]time.Time)
	}
	c.versionProbes[r.url] = time.Now().Add(versionProbeCooldown)
	c.logger.Warn("endpoint not found on any known API version", "url", r.url, "version", current)
	return res, nil
}

// nextAPIVersion returns version advanced by step (e.g. /g2v33, 1 -> /g2v34).
func nextAPIVersion(version string, step int) (string, bool) {
	m := apiVersionNumRe.FindString(version)
	n, err := strconv.Atoi(m)
	if err != nil {
		return "", false
	}
	return strings.TrimSuffix(version, m) + strconv.Itoa(n+step), true
}

func isStatusSuccess(status int) bool { return status >= 200 && status < 300 }

// executeOnce sends one request and classifies the outcome.
func (c *Client) executeOnce(ctx context.Context, r apiRequest) (*Response, error) {
	start := time.Now()
	c.reqMu.Lock()
	defer c.reqMu.Unlock()

	fail := func(kind string, err error) (*Response, error) {
		c.metrics.RecordRequest(r.method, r.url, time.Since(start), false)
		if kind != "" {
			c.metrics.RecordError(kind)
		}
		c.isAlive.Store(false)
		return nil, err
	}

	res, err := c.sendVersioned(ctx, r)
	if err != nil {
		// Drop the URL from the error: its query string carries the VIN.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		c.logger.Error("error while executing HTTP request", "method", r.method, "url", r.url, "error", err.Error())
		return fail("network_error", fmt.Errorf("%w: %w", ErrNetworkError, err))
	}
	c.logger.Debug("received HTTP response", "method", r.method, "url", r.url, "status", res.status, "body", string(res.body))

	// An expired session is rejected either with a bare HTTP 401 or with an HTML
	// login page instead of JSON.
	html := isHTMLResponse(res.body)
	if res.status == http.StatusUnauthorized || (html && isStatusSuccess(res.status)) {
		c.invalidateSession()
		c.logger.Debug("session rejected", "method", r.method, "url", r.url, "status", res.status)
		return fail("unauthorized", fmt.Errorf("%w (HTTP %d for %s)", ErrUnauthorized, res.status, r.url))
	}

	var parsed Response
	parseErr := json.Unmarshal(res.body, &parsed)
	if parseErr != nil {
		if !isStatusSuccess(res.status) {
			return fail("http_error", httpStatusError(res.status, r.url))
		}
		c.logger.Error("error while parsing json", "url", r.url, "error", parseErr.Error())
		return fail("parse_error", fmt.Errorf("failed to parse response: %w", parseErr))
	}

	if isStatusSuccess(res.status) && parsed.Success {
		c.metrics.RecordRequest(r.method, r.url, time.Since(start), true)
		c.isAlive.Store(true)
		c.lastValidated.Store(time.Now().Unix())
		return &parsed, nil
	}

	code := c.errorCode(&parsed)
	c.logger.Debug("API returned success=false", "method", r.method, "url", r.url, "status", res.status, "errorCode", code, "dataName", parsed.DataName)

	if code == apiErrors["API_ERROR_VEHICLE_SETUP"] {
		if parsed.DataName == "vehicle" {
			// The account's vehicle setup is incomplete, but the data is usable.
			c.metrics.RecordRequest(r.method, r.url, time.Since(start), true)
			c.isAlive.Store(true)
			return &parsed, nil
		}
		c.logger.Warn("VEHICLESETUPERROR received without vehicle data; resetting session")
		c.invalidateSession()
		return fail("", APIError{Code: code, Message: "VEHICLESETUPERROR: session reset, please retry", Retryable: true})
	}
	if code != "" {
		apiErr := ParseAPIError(code)
		if IsSessionError(apiErr) {
			c.invalidateSession()
		}
		return fail("", apiErr)
	}
	if !isStatusSuccess(res.status) {
		return fail("http_error", httpStatusError(res.status, r.url))
	}
	return fail("", APIError{Code: "API_SUCCESS_FALSE", Message: "API request failed with success=false", Retryable: true})
}

// errorCode extracts the error code of a failed response, which is either the
// top-level errorCode or the label of an errorResponse payload.
func (c *Client) errorCode(r *Response) string {
	var er ErrorResponse
	if r.DataName == "errorResponse" {
		if err := json.Unmarshal(r.Data, &er); err != nil {
			c.logger.Debug("error parsing error response", "error", err.Error())
		} else if er.ErrorLabel != "" && !isKnownAPIErrorLabel(er.ErrorLabel) {
			c.logger.Warn("unknown API error", "label", er.ErrorLabel, "description", er.ErrorDescription)
		}
	}
	if r.ErrorCode != "" {
		return r.ErrorCode
	}
	return er.ErrorLabel
}

// httpStatusError builds the error for a non-JSON HTTP failure. Server-side
// failures (5xx) are usually transient and therefore retryable.
func httpStatusError(status int, path string) error {
	return APIError{
		Code:      fmt.Sprintf("HTTP_%d", status),
		Message:   fmt.Sprintf("request to %s failed with status %d", path, status),
		Retryable: status >= 500,
	}
}
