# MySubaru Go Client

[![CI](https://github.com/alex-savin/go-mysubaru/actions/workflows/ci.yml/badge.svg)](https://github.com/alex-savin/go-mysubaru/actions/workflows/ci.yml)
[![Go Report Card](https://goreportcard.com/badge/github.com/alex-savin/go-mysubaru)](https://goreportcard.com/report/github.com/alex-savin/go-mysubaru)
[![Go Reference](https://pkg.go.dev/badge/github.com/alex-savin/go-mysubaru/v2.svg)](https://pkg.go.dev/github.com/alex-savin/go-mysubaru/v2)

A Go client library for the MySubaru API: authentication, vehicle status, remote commands, climate presets, alerts, trips and more.

It is an unofficial library, not affiliated with Subaru. Release notes are in [CHANGELOG.md](CHANGELOG.md), and a runnable program is in [example/](example/).

## Features

- **Authentication**: login, two-factor verification, automatic session renewal
- **Vehicle status**: odometer, fuel level, tire pressure, doors, windows and locks, and when the vehicle reported them
- **Remote commands**: lock/unlock, remote start/stop, horn and lights, sent once and confirmed by the vehicle
- **Climate presets**: use Subaru's presets, and manage your own
- **Alerts and valet mode**: geofence, speed fence, curfew
- **EV support**: battery status, charging, charge schedules
- **Health**: trouble codes, warning lights, recalls

It supports the G1 to G4 telematics generations and the servers for the USA and Canada. G4 has not been tested with a real vehicle.

## Installation

Requires Go 1.26 or newer.

```bash
go get github.com/alex-savin/go-mysubaru/v2
```

## Quick Start

```go
package main

import (
    "context"
    "log"
    "log/slog"

    "github.com/alex-savin/go-mysubaru/v2"
    "github.com/alex-savin/go-mysubaru/v2/config"
)

func main() {
    cfg := &config.Config{
        MySubaru: config.MySubaru{
            Credentials: config.Credentials{
                Username:   "your-email@example.com",
                Password:   "your-password",
                PIN:        "1234",
                DeviceID:   "your-device-id",
                DeviceName: "My Go App",
            },
            Region: "USA", // or "CAN"
        },
        Logger: slog.Default(),
    }

    client, err := mysubaru.New(cfg)
    if err != nil {
        log.Fatal(err)
    }

    ctx := context.Background()

    // Authenticate
    ok, needs2FA, authErr := client.Authenticate(ctx)
    if needs2FA {
        log.Fatal("Device not registered; see Two-Factor Authentication below")
    }
    if !ok || authErr != nil {
        log.Fatal("Authentication failed:", authErr)
    }

    // Get vehicles
    vehicles, err := client.GetVehicles(ctx)
    if err != nil {
        log.Fatal(err)
    }

    for _, v := range vehicles {
        log.Printf("Vehicle: %s (%s)", v.CarNickname, v.Vin)
    }
}
```

## Configuration

### From File (YAML or JSON)

```go
data, err := os.ReadFile("config.yaml")
if err != nil {
    log.Fatal(err)
}
cfg, err := config.FromBytes(data)
if err != nil {
    log.Fatal(err)
}
client, err := mysubaru.New(cfg)
```

### Example config.yaml

```yaml
mysubaru:
  credentials:
    username: your-email@example.com
    password: "your-password"
    pin: "1234"
    deviceid: your-device-id
    devicename: My Go App
  region: USA
  # base_url: https://mobileapi.qa.subarucs.com  # optional host override (QA, mocks)

logging:
  level: info
  output: TEXT  # or JSON
```

Keep the same `deviceid` between runs: MySubaru asks for a verification code for every device that it doesn't know.

## Two-Factor Authentication

If `Authenticate` returns `needs2FA`, register the device once:

```go
// For example {"userName": "j**e@example.com", "phone": "***-***-1234"}
fmt.Println(client.ContactMethods())

if err := client.RequestAuthCodeVia(ctx, "userName"); err != nil {
    log.Fatal(err)
}

var code string
fmt.Print("Verification code: ")
fmt.Scanln(&code)

// true remembers the device; false registers it for this session only.
if err := client.SubmitAuthCode(ctx, code, true); err != nil {
    log.Fatal(err)
}
```

## Metrics

The client supports pluggable metrics collection via the `MetricsRecorder` interface:

```go
type MetricsRecorder interface {
    RecordRequest(method, endpoint string, duration time.Duration, success bool)
    RecordError(errorType string)
    RecordRetry(endpoint string, attempt int)
}
```

### Prometheus Example

```go
import (
    "strconv"
    "time"

    "github.com/prometheus/client_golang/prometheus"
    "github.com/alex-savin/go-mysubaru/v2/config"
)

type PrometheusMetrics struct {
    requestDuration *prometheus.HistogramVec
    requestTotal    *prometheus.CounterVec
    errorTotal      *prometheus.CounterVec
    retryTotal      *prometheus.CounterVec
}

func NewPrometheusMetrics() *PrometheusMetrics {
    m := &PrometheusMetrics{
        requestDuration: prometheus.NewHistogramVec(
            prometheus.HistogramOpts{
                Name:    "mysubaru_request_duration_seconds",
                Help:    "Duration of MySubaru API requests",
                Buckets: prometheus.DefBuckets,
            },
            []string{"method", "endpoint"},
        ),
        requestTotal: prometheus.NewCounterVec(
            prometheus.CounterOpts{
                Name: "mysubaru_requests_total",
                Help: "Total MySubaru API requests",
            },
            []string{"method", "endpoint", "status"},
        ),
        errorTotal: prometheus.NewCounterVec(
            prometheus.CounterOpts{
                Name: "mysubaru_errors_total",
                Help: "Total MySubaru API errors by type",
            },
            []string{"error_type"},
        ),
        retryTotal: prometheus.NewCounterVec(
            prometheus.CounterOpts{
                Name: "mysubaru_retries_total",
                Help: "Total MySubaru API retry attempts",
            },
            []string{"endpoint", "attempt"},
        ),
    }

    prometheus.MustRegister(m.requestDuration, m.requestTotal, m.errorTotal, m.retryTotal)
    return m
}

func (p *PrometheusMetrics) RecordRequest(method, endpoint string, duration time.Duration, success bool) {
    status := "success"
    if !success {
        status = "failure"
    }
    p.requestDuration.WithLabelValues(method, endpoint).Observe(duration.Seconds())
    p.requestTotal.WithLabelValues(method, endpoint, status).Inc()
}

func (p *PrometheusMetrics) RecordError(errorType string) {
    p.errorTotal.WithLabelValues(errorType).Inc()
}

func (p *PrometheusMetrics) RecordRetry(endpoint string, attempt int) {
    p.retryTotal.WithLabelValues(endpoint, strconv.Itoa(attempt)).Inc()
}
```

### Using Metrics

```go
cfg := &config.Config{
    MySubaru: config.MySubaru{
        Credentials: credentials,
        Region:      "USA",
    },
    Logger:  slog.Default(),
    Metrics: NewPrometheusMetrics(),
}

client, err := mysubaru.New(cfg)
```

If no `Metrics` is provided, a no-op recorder is used.

## API Reference

### Client Methods

#### Authentication

| Method | Description |
|--------|-------------|
| `Authenticate(ctx) (ok bool, needs2FA bool, err error)` | Authenticates with MySubaru |
| `ContactMethods() map[string]string` | Where a 2FA verification code can be sent, by method |
| `RequestAuthCodeVia(ctx, method string) error` | Requests a 2FA verification code with one of these methods |
| `RequestAuthCode(ctx, email string) error` | Requests a 2FA verification code by email |
| `SubmitAuthCode(ctx, code string, permanent bool) error` | Submits the 2FA verification code |
| `GetAppStatus(ctx) (bool, error)` | Checks the API availability / maintenance gate (no auth required) |
| `Logout(ctx) error` | Invalidates the session on the backend and clears local auth state |
| `UpdatePIN(pin string) error` | Replaces the PIN and allows commands again after a rejected PIN |
| `PINRejected() bool` | Whether commands are blocked because MySubaru rejected the PIN |

A login that MySubaru rejects is not sent again for an hour, so that the account doesn't get locked. Expired sessions are renewed automatically.

#### Vehicle Management

| Method | Description |
|--------|-------------|
| `GetVehicles(ctx) ([]*Vehicle, error)` | Returns all vehicles associated with the account |
| `GetVehicleByVin(ctx, vin string) (*Vehicle, error)` | Returns a specific vehicle by VIN |
| `SelectVehicle(ctx, vin string) (*VehicleData, error)` | Selects a vehicle for subsequent operations |
| `RefreshVehicles(ctx) error` | Refreshes the account's list of vehicles from the API |

All methods that call the API take a `context.Context` as their first argument,
which bounds the request (including retries and command polling) and allows
cancellation. The methods are safe for concurrent use. The fields of a `Vehicle`
are not: don't read them while another goroutine refreshes the same vehicle.

### Vehicle Methods

#### Remote Commands

All remote commands return `(chan string, error)`. The channel receives states such as `started` or `scheduled` as the command progresses. The last one is always `finished` (the vehicle confirmed the command) or `error`; then the channel is closed. After `error`, `vehicle.LastCommandError()` tells why, for example `mysubaru.ErrDoorNotClosed`.

A command is sent only once: after a network error the vehicle may still have received it, so check its state before sending it again. After a rejected PIN, further commands are refused until `client.UpdatePIN(pin)` is called, because repeated attempts lock the PIN.

```go
// Lock/Unlock
vehicle.Lock(ctx)
vehicle.Unlock(ctx)

// Remote Start with climate settings
vehicle.EngineStart(ctx, runMinutes, delayMinutes, honkHorn)
vehicle.EngineStartWithProfile(ctx, runMinutes, delayMinutes, honkHorn, profileName)
vehicle.EngineStop(ctx)

// Horn & Lights
vehicle.HornStart(ctx)
vehicle.HornStop(ctx)
vehicle.LightsStart(ctx)
vehicle.LightsStop(ctx)

// EV Charging (plug-in hybrids only)
vehicle.ChargeOn(ctx)

// Cancel a pending command
vehicle.LockCancel(ctx)
vehicle.UnlockCancel(ctx)
vehicle.EngineStartCancel(ctx)
vehicle.LightsCancel(ctx)
vehicle.HornLightsCancel(ctx)
```

`runMinutes` must be 0, 1, 5 or 10, and `delayMinutes` 0 to 60. `profileName` is a key of `vehicle.ClimateProfiles`, such as `"subaru_preset_full_heat"`. The defaults are used if there is no such profile.

#### Vehicle Information

```go
// Basic info
vehicle.Vin              // "4S4BTGND3L3100001"
vehicle.CarName          // "Subaru Outback LXT"
vehicle.CarNickname      // "My Outback"
vehicle.ModelYear        // "2020"
vehicle.ModelName        // "Outback"

// Status
vehicle.EngineState      // "IGNITION_OFF", "IGNITION_ON", etc.
vehicle.Odometer.Miles   // 24999
vehicle.DistanceToEmpty.Miles      // 149
vehicle.DistanceToEmpty.Percentage // 66

// Fuel economy
vehicle.FuelConsumptionAvg.MPG     // 18.5
vehicle.FuelConsumptionAvg.LP100Km // 12.7

// Component states
vehicle.Doors["door_front_left"].Status       // "CLOSED" or "OPEN"
vehicle.Doors["door_front_left"].Lock         // "LOCKED" or "UNLOCKED"; empty if not reported
vehicle.Windows["window_front_left"].Status   // "CLOSE", "VENTED" or "OPEN"
vehicle.Tires["tire_front_left"].PressurePsi  // 32

// Location
vehicle.GeoLocation.Latitude  // 40.7128
vehicle.GeoLocation.Longitude // -74.0060
vehicle.GeoLocation.Heading   // 180

// EV Status (plug-in hybrids)
vehicle.IsEV()                           // true/false
vehicle.EVStatus.StateOfChargePercent    // 80
vehicle.EVStatus.DistanceToEmptyMiles    // 25
vehicle.EVStatus.IsPluggedIn             // true
vehicle.EVStatus.ChargerStateType        // "CHARGING"

// Trouble codes
for code, trouble := range vehicle.Troubles {
    fmt.Printf("%s: %s\n", code, trouble.Description)
}
```

`GetVehicles` loads all of this. To load it again, use `GetVehicleStatus(ctx)` (locks, fuel, odometer, tires, position), `GetVehicleCondition(ctx)` (doors, windows, EV battery) and `GetVehicleHealth(ctx)` (trouble codes).

`vehicle.LockState()` returns whether all doors are locked, and whether that is known at all, because not every vehicle reports it.

#### How Current Is the Data?

MySubaru only stores what the vehicle last sent. The vehicle sends its state on some events, such as the end of a trip, but not every time it is locked or unlocked. `vehicle.ReportedAt()` is when the vehicle sent its readings; `vehicle.Updated` is only when they were fetched.

`vehicle.GetLocation(ctx, true)` makes the vehicle send its position and current state. It wakes up the vehicle and uses its battery, so don't call it often. Call `GetVehicleStatus` afterwards to load the new readings.

#### Climate Profiles

```go
// GetVehicles loads all presets. To load them again:
vehicle.GetClimatePresets(ctx)      // Subaru's own presets
vehicle.GetClimateUserPresets(ctx)  // user-defined presets
vehicle.GetClimateQuickPresets(ctx) // the preset of the app's quick start button

// Access presets
for name, profile := range vehicle.ClimateProfiles {
    fmt.Printf("%s: %d°F, Fan %s\n", name, profile.ClimateZoneFrontTemp, profile.ClimateZoneFrontAirVolume)
}

// Delete a user preset by name
err := vehicle.DeleteClimateUserPreset(ctx, "My Winter Preset")

// Save a list of user presets (overwrites existing)
presets := []mysubaru.ClimateProfile{
    {
        Name:                      "Morning Commute",
        RunTimeMinutes:            10,
        ClimateZoneFrontTemp:      72,
        ClimateZoneFrontAirMode:   "AUTO",
        ClimateZoneFrontAirVolume: "AUTO",
        HeatedSeatFrontLeft:       "MEDIUM_HEAT",
        HeatedSeatFrontRight:      "OFF",
        HeatedRearWindowActive:    "true",
        OuterAirCirculation:       "outsideAir",
        AirConditionOn:            "false",
    },
}
err = vehicle.SaveClimateUserPresets(ctx, presets)
```

The keys of `ClimateProfiles` are made of the type and the name of a preset, for example `subaru_preset_full_cool` or `user_preset_morning_commute`.

#### Alerts, Trips and Other Services

| Area | Methods |
|------|---------|
| Valet mode | `ValetModeStart`, `ValetModeStop`, `GetValetModeStatus`, `GetValetModeSettings`, `SaveValetModeSettings` |
| Geofence | `SetGeoFence`, `UpdateGeoFence`, `DeleteGeoFence`, `ActivateGeoFence`, `DeactivateGeoFence`, `GetGeoFenceSettings`, `SaveGeoFenceSettings` |
| Speed fence | `SetSpeedFence`, `ActivateSpeedFence`, `DeactivateSpeedFence`, `GetSpeedFenceSettings`, `SaveSpeedFenceSettings` |
| Curfew | `SetCurfew`, `ActivateCurfew`, `DeactivateCurfew`, `GetCurfewSettings`, `SaveCurfewSettings` |
| Trips | `TripLogStart`, `TripLogStop`, `GetTrips`, `DeleteTrip` |
| Destinations | `SendPOI`, `GetFavoritePOIs`, `SaveFavoritePOI` |
| EV charging | `ChargeOn`, `FetchEVChargeSettings`, `SaveEVChargeSettings`, `DeleteEVChargeSchedule` |
| Information | `GetRecalls`, `GetWarningLights`, `GetModelInfo`, `GetRoadsideAssistance`, `RequestRoadsideAssistance` |

What works depends on the vehicle and on its subscription. The full reference is on [pkg.go.dev](https://pkg.go.dev/github.com/alex-savin/go-mysubaru/v2).

### Example: Remote Start with Status Tracking

```go
// Start the engine for 10 minutes with one of Subaru's climate presets
statusChan, err := vehicle.EngineStartWithProfile(ctx, 10, 0, false, "subaru_preset_full_heat")
if err != nil {
    log.Fatal(err)
}

// Track the command; "finished" or "error" comes last
var status string
for status = range statusChan {
    fmt.Println("Status:", status)
}
if status == "error" {
    if err := vehicle.LastCommandError(); errors.Is(err, mysubaru.ErrDoorNotClosed) {
        log.Println("Close the doors first")
    } else {
        log.Println("Remote start failed:", err)
    }
}
```

### Example: Monitor Vehicle Location

```go
// The last known location
fmt.Printf("Location: %f, %f\n", vehicle.GeoLocation.Latitude, vehicle.GeoLocation.Longitude)

// Force refresh from vehicle
statusChan, err := vehicle.GetLocation(ctx, true)
if err != nil {
    log.Fatal(err)
}

for status := range statusChan {
    fmt.Printf("Location update: %s\n", status)
}

// Now access updated location
fmt.Printf("Updated: %f, %f (heading %d°)\n",
    vehicle.GeoLocation.Latitude,
    vehicle.GeoLocation.Longitude,
    vehicle.GeoLocation.Heading)
```

### Example: Check Door and Window States

```go
// Check all doors
for name, door := range vehicle.Doors {
    status := "closed"
    if door.Status != "CLOSED" {
        status = "OPEN"
    }
    fmt.Printf("%s: %s, %s\n", name, status, door.Lock)
}

// Check all windows
for name, window := range vehicle.Windows {
    fmt.Printf("%s: %s\n", name, window.Status)
}

// Check tire pressures
for name, tire := range vehicle.Tires {
    fmt.Printf("%s: %d PSI\n", name, tire.PressurePsi)
}
```

### Example: Manage Climate Presets

```go
// List available presets
fmt.Println("Available climate presets:")
for key, profile := range vehicle.ClimateProfiles {
    fmt.Printf("  %s (%s): %d°F, Fan: %s, Mode: %s\n",
        profile.Name,
        key,
        profile.ClimateZoneFrontTemp,
        profile.ClimateZoneFrontAirVolume,
        profile.ClimateZoneFrontAirMode)
}

// Create a new user preset
newPreset := mysubaru.ClimateProfile{
    Name:                      "My Morning Commute",
    RunTimeMinutes:            10,
    ClimateZoneFrontTemp:      72,
    ClimateZoneFrontAirMode:   "AUTO",
    ClimateZoneFrontAirVolume: "AUTO",
    HeatedSeatFrontLeft:       "MEDIUM_HEAT",
    HeatedSeatFrontRight:      "OFF",
    HeatedRearWindowActive:    "true",
    OuterAirCirculation:       "outsideAir",
    AirConditionOn:            "false",
}

// Get existing user presets and add the new one
if err := vehicle.GetClimateUserPresets(ctx); err != nil {
    log.Fatal(err)
}
var userPresets []mysubaru.ClimateProfile
for _, p := range vehicle.ClimateProfiles {
    if p.PresetType == "userPreset" {
        userPresets = append(userPresets, p)
    }
}
userPresets = append(userPresets, newPreset)

// Save (max 4 user presets allowed)
if err := vehicle.SaveClimateUserPresets(ctx, userPresets); err != nil {
    log.Printf("Failed to save presets: %v", err)
}

// Delete a preset by name
if err := vehicle.DeleteClimateUserPreset(ctx, "My Morning Commute"); err != nil {
    log.Printf("Failed to delete preset: %v", err)
}
```

### Error Handling

The library provides typed errors for common API failures:

```go
_, _, err := client.Authenticate(ctx)
if err != nil {
    var apiErr mysubaru.APIError
    if errors.As(err, &apiErr) {
        switch apiErr.Code {
        case "INVALID_CREDENTIALS":
            log.Fatal("Wrong username or password")
        case "ACCOUNT_LOCKED":
            log.Fatal("Account is locked, contact Subaru support")
        case "RATE_LIMITED":
            log.Println("Too many attempts, wait before trying again")
        }
    }
}

// Check if the username or password was rejected
if mysubaru.IsCredentialsError(err) {
    // Don't try again with the same ones: that can lock the account.
}

// Check if the vehicle refused a command, for example ErrDoorNotClosed or ErrIgnitionOn
if mysubaru.IsNegativeAckError(vehicle.LastCommandError()) {
    // Trying again doesn't help until the reason is gone.
}

// Check if error is retryable
if mysubaru.IsRetryableError(err) {
    // The failure may be temporary. Don't repeat remote commands blindly, though:
    // the vehicle may have received the first one.
}
```

## Related Projects

- [hassio-integration-mysubaru](https://github.com/alex-savin/hassio-integration-mysubaru): a Home Assistant integration that uses this library through the [MySubaru Websocket app](https://github.com/alex-savin/hassio-apps/tree/main/mysubaru-ws)

## Contributing

Contributions are welcome! Please feel free to submit a Pull Request.

1. Fork the repository
2. Create your feature branch (`git checkout -b feature/amazing-feature`)
3. Commit your changes (`git commit -m 'Add some amazing feature'`)
4. Push to the branch (`git push origin feature/amazing-feature`)
5. Open a Pull Request

## License

[MIT](LICENSE)
