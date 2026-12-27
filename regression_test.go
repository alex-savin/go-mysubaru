package mysubaru

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alex-savin/go-mysubaru/v2/config"
)

// fakeBackend mimics the stateful part of the MySubaru backend: the vehicle to
// report on is whichever one the session selected last.
type fakeBackend struct {
	vins []string

	mu         sync.Mutex
	selected   string
	hits       map[string]int
	maxCookies int
	// override handles a request instead of the defaults if it returns true.
	override func(w http.ResponseWriter, r *http.Request, path string) bool
}

func testVin(i int) string {
	_, vin := vinCheck(fmt.Sprintf("4S4BTGND0L3%06d", 100000+i))
	return vin
}

func writeData(w http.ResponseWriter, name string, data any) {
	b, err := json.Marshal(map[string]any{"success": true, "dataName": name, "data": data})
	if err != nil {
		panic(err)
	}
	_, _ = w.Write(b)
}

func writeError(w http.ResponseWriter, code string) {
	_, _ = fmt.Fprintf(w, `{"success":false,"errorCode":%q,"data":null}`, code)
}

func (f *fakeBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path[strings.Index(r.URL.Path[1:], "/")+1:] // without the version
	f.hits[path]++
	f.maxCookies = max(f.maxCookies, len(r.Cookies()))
	http.SetCookie(w, &http.Cookie{Name: "AWSALB", Value: fmt.Sprint(time.Now().UnixNano()), Path: "/"})
	if f.override != nil && f.override(w, r, path) {
		return
	}
	switch path {
	case apiURLs["API_LOGIN"]:
		var vehicles []map[string]any
		for _, vin := range f.vins {
			vehicles = append(vehicles, map[string]any{"vin": vin})
		}
		f.selected = ""
		writeData(w, "sessionData", map[string]any{"deviceRegistered": true, "registeredDevicePermanent": true, "vehicles": vehicles})
	case apiURLs["API_SELECT_VEHICLE"]:
		f.selected = r.URL.Query().Get("vin")
		writeData(w, "vehicle", map[string]any{"vin": f.selected, "features": []string{"g2"}, "subscriptionFeatures": []string{"REMOTE", "SAFETY"}})
	case apiURLs["API_VEHICLE_STATUS"]:
		odometer := 0
		for i, vin := range f.vins {
			if vin == f.selected {
				odometer = (i + 1) * 1000
			}
		}
		writeData(w, "vehicleStatus", map[string]any{"odometerValue": odometer})
	default:
		writeData(w, "", nil)
	}
}

func (f *fakeBackend) setOverride(fn func(w http.ResponseWriter, r *http.Request, path string) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.override = fn
	f.hits = map[string]int{}
}

func (f *fakeBackend) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

// newFakeClient returns a client without real delays that is not logged in yet.
func newFakeClient(t *testing.T, vehicles int) (*fakeBackend, *Client) {
	t.Helper()
	f := &fakeBackend{hits: map[string]int{}}
	for i := range vehicles {
		f.vins = append(f.vins, testVin(i+1))
	}
	ts := httptest.NewServer(f)
	t.Cleanup(ts.Close)
	c, err := New(&config.Config{
		MySubaru: config.MySubaru{Region: "USA", BaseURL: ts.URL, Credentials: config.Credentials{PIN: "1234", DeviceID: "d"}},
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	c.retryDelay = time.Millisecond
	c.commandPollDelay = time.Millisecond
	return f, c
}

func newFakeVehicles(t *testing.T, n int) (*fakeBackend, *Client, []*Vehicle) {
	t.Helper()
	f, c := newFakeClient(t, n)
	if ok, _, err := c.Authenticate(context.Background()); !ok {
		t.Fatal(err)
	}
	vehicles, err := c.GetVehicles(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return f, c, vehicles
}

const lockPath = "/service/g2/lock/execute.json"

func isStatusPoll(path string) bool { return path == apiURLs["API_REMOTE_SVC_STATUS"] }

func runLock(t *testing.T, v *Vehicle) []string {
	t.Helper()
	ch, err := v.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return collect(ch)
}

func collect(ch chan string) (states []string) {
	for s := range ch {
		states = append(states, s)
	}
	return states
}

func last(states []string) string {
	if len(states) == 0 {
		return ""
	}
	return states[len(states)-1]
}

func TestVehiclesAreNotMixedUp(t *testing.T) {
	_, _, vs := newFakeVehicles(t, 2)
	var wg sync.WaitGroup
	for range 20 {
		for _, v := range vs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := v.GetVehicleStatus(context.Background()); err != nil {
					t.Error(err)
				}
				v.mu.RLock()
				defer v.mu.RUnlock()
				want := 1000
				if v == vs[1] {
					want = 2000
				}
				if v.Odometer.Miles != want {
					t.Errorf("odometer = %d, want %d", v.Odometer.Miles, want)
				}
			}()
		}
	}
	wg.Wait()
}

func TestMissingEndpointKeepsAPIVersion(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	path := apiURLs["API_WARNING_LIGHTS"]
	f.setOverride(func(w http.ResponseWriter, r *http.Request, p string) bool {
		if p == path || !strings.HasPrefix(r.URL.Path, "/g2v33/") {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		return false
	})
	for range 3 {
		if _, err := vs[0].GetWarningLights(context.Background()); err == nil {
			t.Fatal("expected an error for a missing endpoint")
		}
	}
	if got := f.count(path); got > apiVersionRetryLimit+3 {
		t.Errorf("missing endpoint was requested %d times; probing must not repeat", got)
	}
	if got := c.getAPIVersion(); got != "/g2v33" {
		t.Errorf("API version = %s, want /g2v33", got)
	}
	if err := vs[0].GetVehicleStatus(context.Background()); err != nil {
		t.Errorf("status failed after another endpoint returned 404: %v", err)
	}
}

func TestRetiredAPIVersionIsReplaced(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	f.setOverride(func(w http.ResponseWriter, r *http.Request, _ string) bool {
		if !strings.HasPrefix(r.URL.Path, "/g2v35/") {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		return false
	})
	if err := vs[0].GetVehicleStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := c.getAPIVersion(); got != "/g2v35" {
		t.Errorf("API version = %s, want /g2v35", got)
	}
}

// commandReplies answers the lock command and its status polls with the given
// service request states; the last one repeats.
func commandReplies(replies ...map[string]any) func(http.ResponseWriter, *http.Request, string) bool {
	i := 0
	return func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path != lockPath && !isStatusPoll(path) {
			return false
		}
		writeData(w, "remoteServiceStatus", replies[min(i, len(replies)-1)])
		i++
		return true
	}
}

func TestCommandOutcome(t *testing.T) {
	started := map[string]any{"serviceRequestId": "x", "success": false, "remoteServiceState": "started"}
	tests := []struct {
		name    string
		replies []map[string]any
		want    string
		wantErr error
	}{
		{"success", []map[string]any{started, {"success": true, "remoteServiceState": "finished"}}, "finished", nil},
		{"uppercase state without success field", []map[string]any{started, {"remoteServiceState": "FINISHED"}}, "finished", nil},
		{"unknown and scheduled states are followed", []map[string]any{
			{"serviceRequestId": "x", "remoteServiceState": "updating"},
			{"serviceRequestId": "x", "remoteServiceState": "scheduled"},
			{"success": true, "remoteServiceState": "finished"},
		}, "finished", nil},
		{"rejected by the vehicle", []map[string]any{started, {"success": false, "remoteServiceState": "finished", "errorCode": "NegativeAcknowledge:doorNotClosed"}}, "error", ErrDoorNotClosed},
		{"finished without success", []map[string]any{{"success": false, "remoteServiceState": "finished"}}, "error", ErrCommandFailed},
		{"cancelled", []map[string]any{started, {"success": false, "cancelled": true, "remoteServiceState": "finished"}}, "error", ErrCommandCancelled},
		{"failed", []map[string]any{started, {"remoteServiceState": "failed", "errorCode": "TimeframePassed:null"}}, "error", ErrCommandTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, vs := newFakeVehicles(t, 1)
			f.setOverride(commandReplies(tt.replies...))
			states := runLock(t, vs[0])
			if got := last(states); got != tt.want {
				t.Errorf("states = %v, want the last to be %q", states, tt.want)
			}
			if err := vs[0].LastCommandError(); !errors.Is(err, tt.wantErr) {
				t.Errorf("LastCommandError() = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestUnconfirmedCommandEndsWithError(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	c.commandPollDelay = 5 * time.Millisecond
	f.setOverride(commandReplies(map[string]any{"serviceRequestId": "x", "remoteServiceState": "updating"}))
	start := time.Now()
	if got := last(runLock(t, vs[0])); got != "error" {
		t.Errorf("last state = %q, want error", got)
	}
	if took, want := time.Since(start), MaxServiceRequestAttempts*c.commandPollDelay; took < want {
		t.Errorf("gave up after %v; polls must be spaced out over at least %v", took, want)
	}
}

func TestScheduledCommandDoesNotBlockOnUnreadChannel(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	c.commandPollDelay = 10 * time.Microsecond
	scheduled := map[string]any{"serviceRequestId": "x", "remoteServiceState": "scheduled"}
	replies := make([]map[string]any, 100)
	for i := range replies {
		replies[i] = scheduled
	}
	f.setOverride(commandReplies(append(replies, map[string]any{"success": true, "remoteServiceState": "finished"})...))
	ch, err := vs[0].Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for f.count(apiURLs["API_REMOTE_SVC_STATUS"]) < 100 {
		if time.Now().After(deadline) {
			t.Fatal("polling stopped while nobody was reading the channel")
		}
		time.Sleep(time.Millisecond)
	}
	if got := last(collect(ch)); got != "finished" {
		t.Errorf("last state = %q, want finished", got)
	}
}

func TestCommandIsSentOnce(t *testing.T) {
	tests := []struct {
		name  string
		reply func(w http.ResponseWriter)
		want  int
	}{
		{"dropped connection", func(http.ResponseWriter) { panic(http.ErrAbortHandler) }, 1},
		{"HTTP 500", func(w http.ResponseWriter) { w.WriteHeader(http.StatusInternalServerError) }, 1},
		{"unknown error", func(w http.ResponseWriter) { writeError(w, "somethingNew") }, 1},
		{"HTTP 401", func(w http.ResponseWriter) { w.WriteHeader(http.StatusUnauthorized) }, 1},
		// These replies say that the command was not carried out.
		{"invalid token", func(w http.ResponseWriter) { writeError(w, "InvalidToken") }, 2},
		{"vehicle busy", func(w http.ResponseWriter) { writeError(w, "ServiceAlreadyStarted") }, maxRequestRetries + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, _, vs := newFakeVehicles(t, 1)
			f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
				if path == lockPath {
					tt.reply(w)
					return true
				}
				return false
			})
			if got := last(runLock(t, vs[0])); got != "error" {
				t.Errorf("last state = %q, want error", got)
			}
			if got := f.count(lockPath); got != tt.want {
				t.Errorf("command was sent %d times, want %d", got, tt.want)
			}
		})
	}
}

func TestRejectedPINBlocksCommands(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path == lockPath {
			writeError(w, "InvalidCredentials")
			return true
		}
		return false
	})
	for range 3 {
		if got := last(runLock(t, vs[0])); got != "error" {
			t.Errorf("last state = %q, want error", got)
		}
		if err := vs[0].LastCommandError(); !errors.Is(err, ErrInvalidPIN) {
			t.Errorf("LastCommandError() = %v, want ErrInvalidPIN", err)
		}
	}
	if got := f.count(lockPath); got != 1 {
		t.Errorf("rejected PIN was sent %d times, want 1", got)
	}

	if !c.PINRejected() {
		t.Error("PINRejected() = false after a rejected PIN")
	}
	if err := c.UpdatePIN("4321"); err != nil {
		t.Fatal(err)
	}
	f.setOverride(commandReplies(map[string]any{"success": true, "remoteServiceState": "finished"}))
	if got := last(runLock(t, vs[0])); got != "finished" {
		t.Errorf("last state after the PIN change = %q, want finished", got)
	}
}

func TestRejectedLoginIsNotRepeated(t *testing.T) {
	for _, code := range []string{"InvalidCredentials", "passwordWarning", "accountLocked", "invalidAccount", "tooManyAttempts"} {
		t.Run(code, func(t *testing.T) {
			f, c, vs := newFakeVehicles(t, 1)
			f.setOverride(func(w http.ResponseWriter, _ *http.Request, _ string) bool {
				writeError(w, code)
				return true
			})
			for range 3 {
				ok, needs2FA, err := c.Authenticate(context.Background())
				if ok || needs2FA || !IsCredentialsError(err) {
					t.Fatalf("Authenticate() = %v, %v, %v, want a credentials error", ok, needs2FA, err)
				}
			}
			if got := f.count(apiURLs["API_LOGIN"]); got != 1 {
				t.Errorf("rejected login was sent %d times, want 1", got)
			}
			// A refused login says nothing about the PIN.
			runLock(t, vs[0])
			if c.pinRejected.Load() {
				t.Error("rejected login was mistaken for a rejected PIN")
			}
		})
	}
}

func TestExpiredSessionIsRenewed(t *testing.T) {
	for _, validateAccepts := range []bool{false, true} {
		t.Run(fmt.Sprintf("validateSession accepts=%v", validateAccepts), func(t *testing.T) {
			f, _, vs := newFakeVehicles(t, 1)
			expired := true
			f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
				if path == apiURLs["API_LOGIN"] {
					expired = false
				}
				if !expired || (validateAccepts && (path == apiURLs["API_VALIDATE_SESSION"] || path == apiURLs["API_SELECT_VEHICLE"])) {
					return false
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte("<!DOCTYPE html><html>401</html>"))
				return true
			})
			if err := vs[0].GetVehicleStatus(context.Background()); err != nil {
				t.Fatalf("status did not recover from an expired session: %v", err)
			}
			if got := f.count(apiURLs["API_LOGIN"]); got != 1 {
				t.Errorf("logins = %d, want 1", got)
			}
		})
	}
}

func TestOldSessionIsRenewed(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	f.setOverride(nil)
	c.loginAt.Store(time.Now().Add(-maxSessionAge - time.Minute).Unix())
	if err := vs[0].GetVehicleStatus(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := f.count(apiURLs["API_LOGIN"]); got != 1 {
		t.Errorf("logins = %d, want 1", got)
	}
}

func TestCookiesDoNotAccumulate(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	for range 50 {
		if err := vs[0].GetVehicleStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if f.maxCookies > 1 {
		t.Errorf("one request carried %d cookies, want 1", f.maxCookies)
	}
}

func TestResolvedTroubleDisappears(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	trouble := true
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path != apiURLs["API_VEHICLE_HEALTH"] {
			return false
		}
		writeData(w, "", map[string]any{"vehicleHealthItems": []any{map[string]any{"featureCode": "TPMS_MIL", "isTrouble": trouble}}})
		return true
	})
	for _, want := range []int{1, 0} {
		if err := vs[0].GetVehicleHealth(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(vs[0].Troubles); got != want {
			t.Errorf("troubles = %d, want %d", got, want)
		}
		f.mu.Lock()
		trouble = false
		f.mu.Unlock()
	}
}

func TestDeletedPresetsStayDeleted(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	presets := `[{"name":"one","presetType":"userPreset"},{"name":"two","presetType":"userPreset"}]`
	f.setOverride(func(w http.ResponseWriter, r *http.Request, path string) bool {
		switch path {
		case apiURLs["API_G2_SAVE_RES_SETTINGS"]:
			b, _ := io.ReadAll(r.Body)
			presets = strings.TrimSpace(string(b))
			writeData(w, "", nil)
		case apiURLs["API_G2_FETCH_RES_USER_PRESETS"]:
			writeData(w, "", presets)
		default:
			return false
		}
		return true
	})
	for i, name := range []string{"one", "two"} {
		if err := vs[0].DeleteClimateUserPreset(context.Background(), name); err != nil {
			t.Fatal(err)
		}
		if got, want := len(vs[0].ClimateProfiles), 1-i; got != want {
			t.Errorf("cached presets after deleting %q = %d, want %d", name, got, want)
		}
	}
	if presets != "[]" {
		t.Errorf("presets on the server = %s, want []", presets)
	}
}

func TestFailedPresetSaveIsReported(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path == apiURLs["API_G2_SAVE_RES_SETTINGS"] {
			w.WriteHeader(http.StatusInternalServerError)
			return true
		}
		return false
	})
	if err := vs[0].SaveClimateUserPresets(context.Background(), []ClimateProfile{{Name: "one"}}); err == nil {
		t.Error("expected an error when the backend refuses to save presets")
	}
}

func TestTelematicsGenerationsAndSubscriptions(t *testing.T) {
	tests := []struct {
		feature, subscription string
		want                  string
	}{
		{"g2", "REMOTE", "finished"},
		{"g3", "REMOTE", "finished"},
		{"g4", "REMOTE", "finished"},
		{"g4", "COMPANION_PLUS", "finished"},
		{"g4", "COMPANION", "error"},
	}
	for _, tt := range tests {
		t.Run(tt.feature+" "+tt.subscription, func(t *testing.T) {
			f, _, vs := newFakeVehicles(t, 1)
			vs[0].Features = []string{tt.feature}
			vs[0].SubscriptionFeatures = []string{tt.subscription}
			f.setOverride(commandReplies(map[string]any{"success": true, "remoteServiceState": "finished"}))
			if got := last(runLock(t, vs[0])); got != tt.want {
				t.Errorf("last state = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMissingReadingsKeepLastValue(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	v := vs[0]
	data := map[string]any{
		"remainingFuelPercent": 80, "odometerValue": 5000, "distanceToEmptyFuelMiles10s": 200,
		"avgFuelConsumptionMpg": 21.5, "latitude": 40.1, "longitude": -74.1, "vehicleStateType": "IGN-ON",
	}
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path != apiURLs["API_VEHICLE_STATUS"] {
			return false
		}
		writeData(w, "vehicleStatus", data)
		return true
	})
	refresh := func(changes map[string]any) {
		t.Helper()
		f.mu.Lock()
		for k, val := range changes {
			data[k] = val
		}
		f.mu.Unlock()
		if err := v.GetVehicleStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, fuel int) {
		t.Helper()
		if v.DistanceToEmpty.Percentage != fuel || v.Odometer.Miles != 5000 || v.DistanceToEmpty.Miles10s != 200 ||
			v.FuelConsumptionAvg.MPG != 21.5 || v.GeoLocation.Latitude != 40.1 || v.GeoLocation.Longitude != -74.1 ||
			v.EngineState != IGNITION_ON {
			t.Errorf("%s: fuel=%d odometer=%d range=%d mpg=%v location=%v,%v engine=%q", when, v.DistanceToEmpty.Percentage, v.Odometer.Miles,
				v.DistanceToEmpty.Miles10s, v.FuelConsumptionAvg.MPG, v.GeoLocation.Latitude, v.GeoLocation.Longitude, v.EngineState)
		}
	}
	refresh(nil)
	check("good readings", 80)
	refresh(map[string]any{"remainingFuelPercent": 0})
	check("empty tank is a real reading", 0)
	refresh(map[string]any{"odometerValue": nil, "distanceToEmptyFuelMiles10s": 16383, "avgFuelConsumptionMpg": "16383", "latitude": 90, "longitude": 180, "vehicleStateType": nil})
	check("placeholders", 0)
	refresh(map[string]any{"remainingFuelPercent": nil, "latitude": nil, "longitude": nil})
	check("nulls", 0)
}

func TestReportedAt(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	v := vs[0]
	data := map[string]any{"odometerValue": 5000}
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path != apiURLs["API_VEHICLE_STATUS"] {
			return false
		}
		writeData(w, "vehicleStatus", data)
		return true
	})
	check := func(when string, eventDate any, want time.Time) {
		t.Helper()
		f.mu.Lock()
		data["eventDate"] = eventDate
		f.mu.Unlock()
		if err := v.GetVehicleStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := v.ReportedAt(); !got.Equal(want) {
			t.Errorf("%s: ReportedAt() = %v, want %v", when, got, want)
		}
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ ReportedAt *time.Time }
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		if want.IsZero() != (out.ReportedAt == nil) || out.ReportedAt != nil && !out.ReportedAt.Equal(want) {
			t.Errorf("%s: ReportedAt in JSON = %v, want %v", when, out.ReportedAt, want)
		}
	}
	reported := time.UnixMilli(1700000000000)
	v.reportedAt = time.Time{}
	check("unknown", nil, time.Time{})
	check("known", 1700000000000, reported)
	check("missing keeps the last one", nil, reported)
}

func TestLocateUpdatesPosition(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	v := vs[0]
	result := map[string]any{"latitude": 40.5, "longitude": -74.5, "heading": 90, "speed": 0, "locationTimestamp": 1700000000000}
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		switch path {
		case apiURLs["API_G2_LOCATE_UPDATE"]:
			writeData(w, "remoteServiceStatus", map[string]any{"serviceRequestId": "x", "remoteServiceState": "started"})
		case apiURLs["API_G2_LOCATE_STATUS"]:
			writeData(w, "remoteServiceStatus", map[string]any{"success": true, "remoteServiceState": "finished", "result": result})
		case apiURLs["API_VEHICLE_STATUS"]:
			// An older position than the one that was just located.
			writeData(w, "vehicleStatus", map[string]any{"latitude": 1.5, "longitude": 1.5, "eventDate": 1600000000000})
		default:
			return false
		}
		return true
	})
	for range 2 {
		ch, err := v.GetLocation(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		if got := last(collect(ch)); got != "finished" {
			t.Fatalf("last state = %q, want finished", got)
		}
		if err := v.GetVehicleStatus(context.Background()); err != nil {
			t.Fatal(err)
		}
		if v.GeoLocation.Latitude != 40.5 || v.GeoLocation.Longitude != -74.5 || v.GeoLocation.Heading != 90 || v.GeoLocation.Updated.Unix() != 1700000000 {
			t.Errorf("location = %+v", v.GeoLocation)
		}
		f.mu.Lock()
		result = map[string]any{"latitude": 90, "longitude": 180}
		f.mu.Unlock()
	}
}

func TestFetchEVChargeSettings(t *testing.T) {
	f, _, vs := newFakeVehicles(t, 1)
	vs[0].Features = []string{"g2", FEATURE_PHEV}
	f.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path != apiURLs["API_EV_FETCH_CHARGE_SETTINGS"] {
			return false
		}
		writeData(w, "", map[string]any{"startTime": "22:00"})
		return true
	})
	got, err := vs[0].FetchEVChargeSettings(context.Background())
	if err != nil || string(got) != `{"startTime":"22:00"}` {
		t.Errorf("FetchEVChargeSettings() = %s, %v", got, err)
	}
}

func TestRemoteUnlock(t *testing.T) {
	f, c, vs := newFakeVehicles(t, 1)
	success := true
	var body map[string]string
	f.setOverride(func(w http.ResponseWriter, r *http.Request, path string) bool {
		if path != "/service/g2/unlock/execute.json" {
			return false
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeData(w, "remoteServiceStatus", map[string]any{"success": success, "remoteServiceState": "finished"})
		return true
	})
	if err := c.RemoteUnlock(context.Background(), vs[0].Vin); err != nil {
		t.Fatal(err)
	}
	if body["pin"] != "1234" {
		t.Errorf("unlock was sent without the PIN: %v", body)
	}
	f.mu.Lock()
	success = false
	f.mu.Unlock()
	if err := c.RemoteUnlock(context.Background(), vs[0].Vin); !errors.Is(err, ErrCommandFailed) {
		t.Errorf("RemoteUnlock() = %v, want ErrCommandFailed", err)
	}
}

func TestErrorCodeClassification(t *testing.T) {
	tests := []struct {
		code      string
		nack      bool
		retryable bool
		want      error
	}{
		{"NegativeAcknowledge_ignitionIsOn", true, false, ErrIgnitionOn},
		{"NegativeAcknowledge:ignitionIsOn", true, false, ErrIgnitionOn},
		{"NegativeAcknowledge:lowFuel", true, false, ErrFuelLevelLow},
		{"NegativeAcknowledge:somethingNew", true, false, nil},
		{"TimeframePassed:null", false, false, ErrCommandTimeout},
		{"passwordWarning", false, false, ErrPasswordWarning},
		{"accountNotFound", false, false, ErrInvalidAccount},
		{"tooManyAttempts", false, false, ErrRateLimited},
	}
	for _, tt := range tests {
		err := ParseAPIError(tt.code)
		if IsNegativeAckError(err) != tt.nack || IsRetryableError(err) != tt.retryable {
			t.Errorf("%s: nack=%v retryable=%v, want %v %v", tt.code, IsNegativeAckError(err), IsRetryableError(err), tt.nack, tt.retryable)
		}
		if tt.want != nil && !errors.Is(err, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.code, err, tt.want)
		}
	}
}

// MySubaru sends its own presets as a list of JSON strings, but the user and
// quick start presets as one JSON string.
func TestPresetsOfAllFormatsAreLoaded(t *testing.T) {
	files := map[string]string{
		apiURLs["API_G2_FETCH_RES_SUBARU_PRESETS"]: "climatePresetsSubaru.json",
		apiURLs["API_G2_FETCH_RES_USER_PRESETS"]:   "climatePresetsUser.json",
	}
	backend, _, vehicles := newFakeVehicles(t, 1)
	backend.setOverride(func(w http.ResponseWriter, _ *http.Request, path string) bool {
		if path == apiURLs["API_G2_FETCH_RES_QUICK_START_SETTINGS"] {
			writeData(w, "", `{"name":"Full Heat","presetType":"subaruPreset"}`)
			return true
		}
		if files[path] == "" {
			return false
		}
		b, err := os.ReadFile("fixtures/" + files[path])
		if err != nil {
			t.Error(err)
		}
		_, _ = w.Write(b)
		return true
	})

	v := vehicles[0]
	for _, load := range []func(context.Context) error{v.GetClimatePresets, v.GetClimateUserPresets, v.GetClimateQuickPresets} {
		if err := load(context.Background()); err != nil {
			t.Errorf("loading presets failed: %v", err)
		}
	}
	for _, name := range []string{
		"subaru_preset_auto", "subaru_preset_full_cool", "subaru_preset_full_heat",
		"user_preset_test_user_preset_1", "quick_subaru_preset_full_heat",
	} {
		if _, ok := v.ClimateProfiles[name]; !ok {
			t.Errorf("preset %s is missing, got %v", name, slices.Collect(maps.Keys(v.ClimateProfiles)))
		}
	}
}

func TestRequestAuthCodeVia(t *testing.T) {
	f, c := newFakeClient(t, 1)
	var sent []string
	f.setOverride(func(w http.ResponseWriter, r *http.Request, path string) bool {
		switch path {
		case apiURLs["API_LOGIN"]:
			writeData(w, "sessionData", map[string]any{"deviceRegistered": false})
		case apiURLs["API_2FA_CONTACT"]:
			writeData(w, "dataMap", map[string]any{"userName": "my_*********@example.com", "phone": "***-***-1234", "email": nil})
		case apiURLs["API_2FA_SEND_VERIFICATION"]:
			sent = append(sent, r.FormValue("contactMethod"))
			writeData(w, "", nil)
		default:
			return false
		}
		return true
	})
	if got := c.ContactMethods(); len(got) != 0 {
		t.Errorf("ContactMethods() before the login = %v", got)
	}
	if _, needs2FA, err := c.Authenticate(context.Background()); !needs2FA {
		t.Fatalf("needs2FA = false, err = %v", err)
	}
	want := map[string]string{"userName": "my_*********@example.com", "phone": "***-***-1234"}
	if got := c.ContactMethods(); !reflect.DeepEqual(got, want) {
		t.Errorf("ContactMethods() = %v, want %v", got, want)
	}
	if err := c.RequestAuthCodeVia(context.Background(), "phone"); err != nil {
		t.Error(err)
	}
	if err := c.RequestAuthCodeVia(context.Background(), "fax"); err == nil {
		t.Error("unknown method was accepted")
	}
	if !reflect.DeepEqual(sent, []string{"phone"}) {
		t.Errorf("codes requested via %v, want only phone", sent)
	}
}
