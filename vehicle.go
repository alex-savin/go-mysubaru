package mysubaru

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultClimateTemp = "65"
	DefaultRunTime     = "10"
	DefaultFanSpeed    = "7"
	DefaultAirMode     = "FEET_WINDOW"
	DefaultSeatHeat    = "HIGH_COOL"
	DefaultCirculation = "outsideAir"
	DefaultStartConfig = "START_ENGINE_ALLOW_KEY_IN_IGNITION"

	// Service request constants
	MaxServiceRequestAttempts = 15
	ServiceRequestPollDelay   = 5 * time.Second

	// maxScheduledPolls limits how long a scheduled command is followed (at three
	// times the poll delay each, i.e. 75 minutes for a delay of up to 60).
	maxScheduledPolls = 300
)

// Vehicle represents a Subaru vehicle with various attributes and methods to interact with it.
type Vehicle struct {
	CarId                int64
	Vin                  string   // SELECT CAR REQUEST > "vin": "4S4BTGND3L3100001"
	CarName              string   // SELECT CAR REQUEST > "vehicleName": "Subaru Outback LXT"
	CarNickname          string   // SELECT CAR REQUEST > "nickname": "Subaru Outback LXT"
	ExtDescrip           string   // SELECT CAR REQUEST > "extDescrip": "Abyss Blue Pearl"
	IntDescrip           string   // SELECT CAR REQUEST > "intDescrip": "Gray"
	ModelName            string   // SELECT CAR REQUEST > "modelName": "Outback",
	ModelYear            string   // SELECT CAR REQUEST > "modelYear": "2020"
	ModelCode            string   // SELECT CAR REQUEST > "modelCode": "LDJ"
	TransCode            string   // SELECT CAR REQUEST > "transCode": "CVT"
	EngineSize           float64  // SELECT CAR REQUEST > "engineSize": 2.4
	VehicleKey           int64    // SELECT CAR REQUEST > "vehicleKey": 1000002
	LicensePlate         string   // SELECT CAR REQUEST > "licensePlate": "ABC1234"
	LicensePlateState    string   // SELECT CAR REQUEST > "licensePlateState": "NY"
	Features             []string // SELECT CAR REQUEST > "features": ["ATF_MIL","11.6MMAN","ABS_MIL","CEL_MIL","ACCS","RCC","REARBRK","TEL_MIL","VDC_MIL","TPMS_MIL","WASH_MIL","BSDRCT_MIL","OPL_MIL","EYESIGHT","RAB_MIL","SRS_MIL","ESS_MIL","RESCC","EOL_MIL","BSD","EBD_MIL","EPB_MIL","RES","RHSF","AWD_MIL","NAV_TOMTOM","ISS_MIL","RPOIA","EPAS_MIL","RPOI","AHBL_MIL","SRH_MIL","g2"],
	SubscriptionFeatures []string // SELECT CAR REQUEST > "subscriptionFeatures": ["REMOTE","SAFETY","Retail"]
	SubscriptionStatus   string   // SELECT CAR REQUEST > "subscriptionStatus": "ACTIVE"
	EngineState          string   // STATUS REQUEST     > "vehicleStateType": "IGNITION_OFF"
	Odometer             struct {
		Miles      int // STATUS REQUEST > "odometerValue": 24999
		Kilometers int // STATUS REQUEST > "odometerValueKilometers": 40223
	}
	DistanceToEmpty struct {
		Miles         int // STATUS REQUEST > "distanceToEmptyFuelMiles": 149.75
		Kilometers    int // STATUS REQUEST > "distanceToEmptyFuelKilometers": 241
		Miles10s      int // STATUS REQUEST > "distanceToEmptyFuelMiles10s": 150
		Kilometers10s int // STATUS REQUEST > "distanceToEmptyFuelKilometers10s": 240
		Percentage    int // > "remainingFuelPercent": 66
	}
	FuelConsumptionAvg struct {
		MPG     float64 // STATUS REQUEST > "avgFuelConsumptionMpg": 18.5
		LP100Km float64 // STATUS REQUEST > "avgFuelConsumptionLitersPer100Kilometers": 12.7
	}
	ClimateProfiles map[string]ClimateProfile
	Doors           map[string]Door    // CONDITION REQUEST >
	Windows         map[string]Window  // CONDITION REQUEST >
	Tires           map[string]Tire    // CONDITION AND STATUS REQUEST >
	Troubles        map[string]Trouble //
	GeoLocation     GeoLocation
	// EV-specific fields
	EVStatus struct {
		StateOfChargePercent        int    // Battery charge percentage (0-100)
		DistanceToEmptyMiles        int    // Electric range in miles
		DistanceToEmptyKm           int    // Electric range in kilometers
		DistanceToEmptyByStateMiles int    // Electric range by state in miles
		DistanceToEmptyByStateKm    int    // Electric range by state in kilometers
		IsPluggedIn                 bool   // Whether vehicle is plugged in
		ChargerStateType            string // Charger state (e.g., "CHARGING", "NOT_CHARGING")
		StateOfChargeMode           string // Charge mode
		TimeToFullyCharged          string // Time remaining to full charge
	}
	Updated time.Time
	client  *Client

	// lastCommandErr is the outcome of the last completed remote command;
	// locatedAt is when the position of the last locate result was taken;
	// reportedAt is when the vehicle sent the readings of the last status.
	lastCommandErr error
	locatedAt      time.Time
	reportedAt     time.Time

	// mu guards concurrent access to this vehicle's mutable state (the maps,
	// GeoLocation, EVStatus, Updated, etc.). Polling, location updates, and
	// command handlers run on independent goroutines and all touch the same
	// Vehicle, so reads (MarshalJSON) take RLock and writes take Lock. It is an
	// unexported value field, so it is never serialized and the zero value is
	// ready to use.
	mu sync.RWMutex
}

// MarshalJSON provides custom JSON serialization for Vehicle.
// It includes a computed "EV" field for backwards compatibility with clients
// that check this field to determine if the vehicle is electric, and the time of
// ReportedAt, if it is known.
func (v *Vehicle) MarshalJSON() ([]byte, error) {
	type VehicleAlias Vehicle // Alias to avoid infinite recursion

	// RLock for a consistent read while concurrent pollers/commands may be
	// mutating this vehicle. Embed a *pointer* alias so the lock is never
	// copied (which would defeat the lock and trip go vet's copylocks check).
	v.mu.RLock()
	defer v.mu.RUnlock()
	return json.Marshal(&struct {
		*VehicleAlias
		EV         bool      `json:"EV"` // Computed field for backwards compatibility
		ReportedAt time.Time `json:"ReportedAt,omitzero"`
	}{
		VehicleAlias: (*VehicleAlias)(v),
		EV:           slices.Contains(v.Features, FEATURE_PHEV),
		ReportedAt:   v.reportedAt,
	})
}

// ReportedAt returns when the vehicle sent the readings that GetVehicleStatus
// returned last (doors, locks, fuel, odometer). It is zero if that is not known.
//
// MySubaru only stores what the vehicle sent. A vehicle reports on some events,
// such as the end of a trip, and when it is asked to with GetLocation(ctx, true),
// but not every time it is locked or unlocked. Updated, in contrast, is when the
// readings were fetched, so it is recent even if they are old.
func (v *Vehicle) ReportedAt() time.Time {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.reportedAt
}

// Door represents a door of a Subaru vehicle with its position, sub-position, status, and lock state.
type Door struct {
	Position    string // front | rear | boot | enginehood
	SubPosition string // right | left
	Status      string // CLOSED | OPEN
	Lock        string // LOCKED | UNLOCKED
	Updated     time.Time
}

// Window represents a window of a Subaru vehicle with its position, sub-position, status, and last updated time.
type Window struct {
	Position    string
	SubPosition string
	Status      string // CLOSE | VENTED | OPEN
	Updated     time.Time
}

// Tire represents a tire of a Subaru vehicle with its position, sub-position, pressure, pressure in PSI, and last updated time.
type Tire struct {
	Position    string
	SubPosition string
	Pressure    int
	PressurePsi int
	Updated     time.Time
	// Status string
}

// Trouble represents a trouble or issue with a Subaru vehicle, containing a description of the trouble.
type Trouble struct {
	Description string
}

func normalizeClimateProfile(rp map[string]any) ClimateProfile {
	toString := func(v any) string {
		switch t := v.(type) {
		case string:
			return t
		case float64:
			return strconv.FormatFloat(t, 'f', -1, 64)
		case json.Number:
			return t.String()
		case bool:
			return strconv.FormatBool(t)
		default:
			return fmt.Sprint(t)
		}
	}

	toInt := func(v any) int {
		switch t := v.(type) {
		case json.Number:
			if i, err := t.Int64(); err == nil {
				return int(i)
			}
		case float64:
			return int(t)
		case string:
			if i, err := strconv.Atoi(strings.TrimSpace(t)); err == nil {
				return i
			}
		}
		return 0
	}

	return ClimateProfile{
		Name:                      toString(rp["name"]),
		VehicleType:               toString(rp["vehicleType"]),
		PresetType:                toString(rp["presetType"]),
		StartConfiguration:        toString(rp["startConfiguration"]),
		RunTimeMinutes:            toInt(rp["runTimeMinutes"]),
		HeatedRearWindowActive:    toString(rp["heatedRearWindowActive"]),
		HeatedSeatFrontRight:      toString(rp["heatedSeatFrontRight"]),
		HeatedSeatFrontLeft:       toString(rp["heatedSeatFrontLeft"]),
		ClimateZoneFrontTemp:      toInt(rp["climateZoneFrontTemp"]),
		ClimateZoneFrontAirMode:   toString(rp["climateZoneFrontAirMode"]),
		ClimateZoneFrontAirVolume: toString(rp["climateZoneFrontAirVolume"]),
		OuterAirCirculation:       toString(rp["outerAirCirculation"]),
		AirConditionOn:            toString(rp["airConditionOn"]),
		CanEdit:                   toString(rp["canEdit"]),
		Disabled:                  toString(rp["disabled"]),
	}
}

func (v *Vehicle) String() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	var vString string
	vString += "=== INFORMATION =====================\n"
	vString += "Nickname: " + v.CarNickname + "\n"
	vString += "Car Name: " + v.CarName + "\n"
	vString += "Model: " + v.ModelName + "\n"

	vString += "=== ODOMETER =====================\n"
	vString += "Miles: " + strconv.Itoa(v.Odometer.Miles) + "\n"
	vString += "Kilometers: " + strconv.Itoa(v.Odometer.Kilometers) + "\n"

	vString += "=== DISTANCE TO EMPTY =====================\n"
	vString += "Miles: " + strconv.Itoa(v.DistanceToEmpty.Miles) + "\n"
	vString += "Kilometers: " + strconv.Itoa(v.DistanceToEmpty.Kilometers) + "\n"

	vString += "=== FUEL =============================\n"
	vString += "Tank (%): " + fmt.Sprintf("%v", v.DistanceToEmpty.Percentage) + "\n"
	vString += "MPG: " + fmt.Sprintf("%v", v.FuelConsumptionAvg.MPG) + "\n"
	vString += "Litres per 100 km: " + fmt.Sprintf("%v", v.FuelConsumptionAvg.LP100Km) + "\n"

	if v.IsEV() {
		vString += "=== ELECTRIC VEHICLE =================\n"
		vString += "Battery (%): " + fmt.Sprintf("%d", v.EVStatus.StateOfChargePercent) + "\n"
		vString += "Range (Miles): " + fmt.Sprintf("%d", v.EVStatus.DistanceToEmptyMiles) + "\n"
		vString += "Range (Km): " + fmt.Sprintf("%d", v.EVStatus.DistanceToEmptyKm) + "\n"
		vString += "Range by State (Miles): " + fmt.Sprintf("%d", v.EVStatus.DistanceToEmptyByStateMiles) + "\n"
		vString += "Range by State (Km): " + fmt.Sprintf("%d", v.EVStatus.DistanceToEmptyByStateKm) + "\n"
		vString += "Plugged In: " + fmt.Sprintf("%t", v.EVStatus.IsPluggedIn) + "\n"
		vString += "Charger State: " + v.EVStatus.ChargerStateType + "\n"
		vString += "Charge Mode: " + v.EVStatus.StateOfChargeMode + "\n"
		vString += "Time to Full Charge: " + v.EVStatus.TimeToFullyCharged + "\n"
	}

	vString += "=== GPS LOCATION ==============\n"
	vString += "Latitude: " + fmt.Sprintf("%v", v.GeoLocation.Latitude) + "\n"
	vString += "Longitude: " + fmt.Sprintf("%v", v.GeoLocation.Longitude) + "\n"
	vString += "Heading: " + fmt.Sprintf("%v", v.GeoLocation.Heading) + "\n"

	vString += "=== WINDOWS ===================\n"
	for k, v := range v.Windows {
		vString += fmt.Sprintf("%s >> %+v\n", k, v)
	}

	vString += "=== DOORS =====================\n"
	for k, v := range v.Doors {
		vString += fmt.Sprintf("%s >> %+v\n", k, v)
	}

	vString += "=== TIRES =====================\n"
	for k, v := range v.Tires {
		vString += fmt.Sprintf("%s >> %+v\n", k, v)
	}

	vString += "=== CLIMATE PROFILES ==========\n"
	for k, v := range v.ClimateProfiles {
		vString += fmt.Sprintf("%s >> %+v\n", k, v)
	}

	vString += "=== TROUBLES =====================\n"
	for k, v := range v.Troubles {
		vString += fmt.Sprintf("%s >> %+v\n", k, v)
	}

	vString += "=== FEATURES =====================\n"
	for i, f := range v.Features {
		if !strings.HasSuffix(f, "_MIL") {
			if _, ok := features[f]; ok {
				vString += fmt.Sprintf("%d >> %+v || %s\n", i+1, f, features[f])
			} else {
				vString += fmt.Sprintf("%d >> %+v\n", i+1, f)
			}
		}
	}
	return vString
}

// Lock
// Sends a command to lock doors.
func (v *Vehicle) Lock(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay":         "0",
		"vin":           v.Vin,
		"pin":           v.client.pin(),
		"forceKeyInCar": "false"}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_LOCK"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// Unlock
// Send command to unlock doors.
func (v *Vehicle) Unlock(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay":          "0",
		"vin":            v.Vin,
		"pin":            v.client.pin(),
		"unlockDoorType": "ALL_DOORS_CMD"} // FRONT_LEFT_DOOR_CMD | ALL_DOORS_CMD
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_UNLOCK"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// EngineStart
// Sends a command to start engine and set climate control.
func (v *Vehicle) EngineStart(ctx context.Context, run, delay int, horn bool) (chan string, error) {
	return v.EngineStartWithProfile(ctx, run, delay, horn, "")
}

// EngineStartWithProfile starts the engine using either a selected climate profile or defaults.
// If profileName matches an entry in ClimateProfiles, its values override defaults.
//
// run is how long the engine runs: 1, 5 or 10 minutes, or 0 for the time of the
// profile (10 minutes without a profile).
func (v *Vehicle) EngineStartWithProfile(ctx context.Context, run, delay int, horn bool, profileName string) (chan string, error) {
	// Validate run time parameter
	validRunTimes := []int{0, 1, 5, 10}
	if !slices.Contains(validRunTimes, run) {
		return nil, fmt.Errorf("run time must be one of %v minutes, got %d", validRunTimes, run)
	}

	// Validate delay parameter (reasonable bounds)
	if delay < 0 || delay > 60 {
		return nil, fmt.Errorf("delay must be between 0 and 60 minutes, got %d", delay)
	}

	// Defaults
	startConfig := START_CONFIG_DEFAULT_RES
	if v.IsEV() {
		startConfig = START_CONFIG_DEFAULT_EV
	}

	params := map[string]string{
		"delay":                     strconv.Itoa(delay),
		"vin":                       v.Vin,
		"pin":                       v.client.pin(),
		"horn":                      strconv.FormatBool(horn),
		"climateSettings":           "climateSettings",
		"climateZoneFrontTemp":      DefaultClimateTemp,
		"climateZoneFrontAirMode":   DefaultAirMode,
		"climateZoneFrontAirVolume": DefaultFanSpeed,
		"heatedSeatFrontLeft":       DefaultSeatHeat,
		"heatedSeatFrontRight":      DefaultSeatHeat,
		"heatedRearWindowActive":    "false",
		"outerAirCirculation":       DefaultCirculation,
		"airConditionOn":            "true",
		"runTimeMinutes":            DefaultRunTime,
		"startConfiguration":        startConfig,
	}

	// Apply profile overrides if present
	if profileName != "" {
		v.mu.RLock()
		cp, ok := v.ClimateProfiles[profileName]
		v.mu.RUnlock()
		if ok {
			applyClimateProfile(params, cp)
		}
	}
	if run > 0 {
		params["runTimeMinutes"] = strconv.Itoa(run)
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_REMOTE_ENGINE_START"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// applyClimateProfile applies climate profile settings to the params map.
func applyClimateProfile(params map[string]string, cp ClimateProfile) {
	if cp.ClimateZoneFrontTemp != 0 {
		params["climateZoneFrontTemp"] = strconv.Itoa(cp.ClimateZoneFrontTemp)
	}
	if cp.ClimateZoneFrontAirMode != "" {
		params["climateZoneFrontAirMode"] = cp.ClimateZoneFrontAirMode
	}
	if cp.ClimateZoneFrontAirVolume != "" {
		params["climateZoneFrontAirVolume"] = cp.ClimateZoneFrontAirVolume
	}
	if cp.HeatedSeatFrontLeft != "" {
		params["heatedSeatFrontLeft"] = cp.HeatedSeatFrontLeft
	}
	if cp.HeatedSeatFrontRight != "" {
		params["heatedSeatFrontRight"] = cp.HeatedSeatFrontRight
	}
	if cp.HeatedRearWindowActive != "" {
		params["heatedRearWindowActive"] = cp.HeatedRearWindowActive
	}
	if cp.OuterAirCirculation != "" {
		params["outerAirCirculation"] = cp.OuterAirCirculation
	}
	if cp.AirConditionOn != "" {
		params["airConditionOn"] = cp.AirConditionOn
	}
	if cp.RunTimeMinutes != 0 {
		params["runTimeMinutes"] = strconv.Itoa(cp.RunTimeMinutes)
	}
	if cp.StartConfiguration != "" {
		params["startConfiguration"] = cp.StartConfiguration
	}
}

// EngineStop
// Sends a command to stop engine.
func (v *Vehicle) EngineStop(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_REMOTE_ENGINE_STOP"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// LightsStart
// Sends a command to flash lights.
func (v *Vehicle) LightsStart(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_LIGHTS"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// LightsStop
// Sends a command to stop flash lights.
func (v *Vehicle) LightsStop(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_LIGHTS_STOP"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// HornStart
// Send command to sound horn.
func (v *Vehicle) HornStart(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_HORN_LIGHTS"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// HornStop
// Send command to sound horn.
func (v *Vehicle) HornStop(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_HORN_LIGHTS_STOP"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// LockCancel
// Cancel an ongoing lock operation.
func (v *Vehicle) LockCancel(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_LOCK_CANCEL"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// UnlockCancel
// Cancel an ongoing unlock operation.
func (v *Vehicle) UnlockCancel(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_UNLOCK_CANCEL"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// EngineStartCancel
// Cancel an ongoing engine start operation.
func (v *Vehicle) EngineStartCancel(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_REMOTE_ENGINE_START_CANCEL"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// LightsCancel
// Cancel an ongoing lights operation.
func (v *Vehicle) LightsCancel(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_LIGHTS_CANCEL"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// HornLightsCancel
// Cancel an ongoing horn and lights operation.
func (v *Vehicle) HornLightsCancel(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_HORN_LIGHTS_CANCEL"], v.getAPIGen())
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	if v.getAPIGen() == FEATURE_G1_TELEMATICS {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_HORN_LIGHTS_STATUS"]
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// ChargeOn
// Sends a command to start charging the EV.
func (v *Vehicle) ChargeOn(ctx context.Context) (chan string, error) {
	if !v.IsEV() {
		v.client.logger.Error("vehicle is not an EV")
		return nil, errors.New("vehicle is not an EV")
	}

	params := map[string]string{
		"delay": "0",
		"vin":   v.Vin,
		"pin":   v.client.pin()}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_EV_CHARGE_NOW"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// GetEVChargeSettings checks that the EV charging settings can be retrieved.
// Use FetchEVChargeSettings to get the settings themselves.
func (v *Vehicle) GetEVChargeSettings(ctx context.Context) error {
	_, err := v.FetchEVChargeSettings(ctx)
	return err
}

// FetchEVChargeSettings returns the EV charging settings and schedules exactly
// as MySubaru reports them (JSON).
func (v *Vehicle) FetchEVChargeSettings(ctx context.Context) (json.RawMessage, error) {
	if !v.IsEV() {
		v.client.logger.Error("vehicle is not an EV")
		return nil, errors.New("vehicle is not an EV")
	}
	var settings json.RawMessage
	if err := v.fetchInto(ctx, GET, "API_EV_FETCH_CHARGE_SETTINGS", nil, false, &settings); err != nil {
		return nil, err
	}
	return settings, nil
}

// SaveEVChargeSettings
// Saves or updates the EV charging settings.
func (v *Vehicle) SaveEVChargeSettings(ctx context.Context, settings map[string]string) error {
	if !v.IsEV() {
		v.client.logger.Error("vehicle is not an EV")
		return errors.New("vehicle is not an EV")
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_EV_SAVE_CHARGE_SETTINGS"]
	resp, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, params: settings, asJSON: true})
	if err != nil {
		v.client.logger.Error("error executing SaveEVChargeSettings request", "error", err.Error())
		return err
	}

	v.client.logger.Debug("Save EV charge settings response", "data", string(resp.Data))

	return nil
}

// DeleteEVChargeSchedule
// Deletes an EV charging schedule.
func (v *Vehicle) DeleteEVChargeSchedule(ctx context.Context, scheduleID string) error {
	if !v.IsEV() {
		v.client.logger.Error("vehicle is not an EV")
		return errors.New("vehicle is not an EV")
	}

	params := map[string]string{
		"scheduleId": scheduleID,
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_EV_DELETE_CHARGE_SCHEDULE"]
	resp, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, params: params, asJSON: true})
	if err != nil {
		v.client.logger.Error("error executing DeleteEVChargeSchedule request", "error", err.Error())
		return err
	}

	v.client.logger.Debug("Delete EV charge schedule response", "data", string(resp.Data))

	return nil
}

// GetLocation retrieves the current location of the vehicle.
// If force is true, it sends a locate command to get real-time position.
// If force is false, it reports the last known location from Subaru's records.
// Returns a channel that will receive status updates about the location request.
func (v *Vehicle) GetLocation(ctx context.Context, force bool) (chan string, error) {
	var reqUrl, pollingUrl string
	var params map[string]string
	if force { // Sends a locate command to the vehicle to get real time position
		reqUrl = MOBILE_API_VERSION + apiURLs["API_G2_LOCATE_UPDATE"]
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_G2_LOCATE_STATUS"]
		params = map[string]string{
			"vin": v.Vin,
			"pin": v.client.pin()}
		if v.getAPIGen() == FEATURE_G1_TELEMATICS {
			reqUrl = MOBILE_API_VERSION + apiURLs["API_G1_LOCATE_UPDATE"]
			pollingUrl = MOBILE_API_VERSION + apiURLs["API_G1_LOCATE_STATUS"]
		}
	} else { // Reports the last location the vehicle has reported to Subaru
		params = map[string]string{
			"vin": v.Vin,
			"pin": v.client.pin()}
		reqUrl = MOBILE_API_VERSION + urlToGen(apiURLs["API_LOCATE"], v.getAPIGen())
	}

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// GetClimatePresets connects to the MySubaru API to download available climate presets.
// It first attempts to establish a connection with the MySubaru API.
// If successful and climate presets are found for the user's vehicle,
// it downloads them. If no presets are available, or if the connection fails,
// appropriate handling should be implemented within the function.
func (v *Vehicle) GetClimatePresets(ctx context.Context) error {
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_FETCH_RES_SUBARU_PRESETS"]
	resp, err := v.request(ctx, apiRequest{method: GET, url: reqUrl})
	if err != nil {
		v.client.logger.Error("error executing GetClimatePresets request", "error", err.Error())
		return err
	}

	result := presetJSON(resp.Data)

	var cProfiles []ClimateProfile
	err = json.Unmarshal([]byte(result), &cProfiles)
	if err != nil {
		v.client.logger.Error("error while parsing json", "request", "GetClimatePresets", "error", err.Error())
		return err
	}

	v.mu.Lock()
	v.processClimateProfiles(cProfiles)
	v.Updated = time.Now()
	v.mu.Unlock()
	return nil
}

// GetClimateQuickPresets
// Used while user uses "quick start engine" button in the app
func (v *Vehicle) GetClimateQuickPresets(ctx context.Context) error {
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_FETCH_RES_QUICK_START_SETTINGS"]
	resp, err := v.request(ctx, apiRequest{method: GET, url: reqUrl})
	if err != nil {
		v.client.logger.Error("error executing GetClimateQuickPresets request", "error", err.Error())
		return err
	}

	result := presetJSON(resp.Data)
	if result == "null" {
		return nil // no quick start preset saved
	}

	var cp ClimateProfile
	err = json.Unmarshal([]byte(result), &cp)
	if err != nil {
		v.client.logger.Error("error while parsing climate quick presets json", "request", "GetClimateQuickPresets", "error", err.Error())
		return err
	}

	re := regexp.MustCompile(`([A-Z])`)
	cpn := strings.ToLower("quick_" + re.ReplaceAllString(cp.PresetType, "_$1") + "_" + strings.ReplaceAll(cp.Name, " ", "_"))

	v.mu.Lock()
	if v.ClimateProfiles == nil {
		v.ClimateProfiles = make(map[string]ClimateProfile)
	}
	v.ClimateProfiles[cpn] = cp
	v.Updated = time.Now()
	v.mu.Unlock()
	return nil
}

// UpdateClimateQuickPresets
// Updates the quick climate presets by fetching them from the MySubaru API.
// {"success":true,"data":null}
func (v *Vehicle) UpdateClimateQuickPresets(ctx context.Context) error {
	params := map[string]string{
		"name":                      "Cooling",
		"runTimeMinutes":            "10",
		"climateSettings":           "climateSettings",                    // climateSettings
		"climateZoneFrontTemp":      "65",                                 // 60-86
		"climateZoneFrontAirMode":   "FEET_WINDOW",                        // FEET_FACE_BALANCED | FEET_WINDOW | WINDOW | FEET
		"climateZoneFrontAirVolume": "7",                                  // 1-7
		"heatedSeatFrontLeft":       "HIGH_COOL",                          // OFF | LOW_HEAT | MEDIUM_HEAT | HIGH_HEAT | LOW_COOL | MEDIUM_COOL |  HIGH_COOL
		"heatedSeatFrontRight":      "HIGH_COOL",                          // ---//---
		"heatedRearWindowActive":    "false",                              // boolean
		"outerAirCirculation":       "outsideAir",                         // outsideAir | recirculation
		"airConditionOn":            "false",                              // boolean
		"startConfiguration":        "START_ENGINE_ALLOW_KEY_IN_IGNITION", // START_ENGINE_ALLOW_KEY_IN_IGNITION | ONLY FOR PHEV > START_CLIMATE_CONTROL_ONLY_ALLOW_KEY_IN_IGNITION
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SAVE_RES_QUICK_START_SETTINGS"]
	if _, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, params: params, asJSON: true}); err != nil {
		v.client.logger.Error("error executing UpdateClimateQuickPresets request", "error", err.Error())
		return err
	}

	return nil
}

// GetClimateUserPresets retrieves user-defined climate presets from the MySubaru API.
// These are custom presets created by the user through the Subaru app.
func (v *Vehicle) GetClimateUserPresets(ctx context.Context) error {
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_FETCH_RES_USER_PRESETS"]
	resp, err := v.request(ctx, apiRequest{method: GET, url: reqUrl})
	if err != nil {
		v.client.logger.Error("error executing GetClimateUserPresets request", "error", err.Error())
		return err
	}

	result := presetJSON(resp.Data)

	var rawProfiles []map[string]any
	if err := json.Unmarshal([]byte(result), &rawProfiles); err != nil {
		v.client.logger.Error("error while parsing json", "request", "GetClimateUserPresets", "error", err.Error())
		return err
	}

	profiles := make([]ClimateProfile, 0, len(rawProfiles))
	for _, rp := range rawProfiles {
		profiles = append(profiles, normalizeClimateProfile(rp))
	}

	v.mu.Lock()
	// Replace the cached user presets, so that deleted ones disappear.
	for name := range v.ClimateProfiles {
		if strings.EqualFold(v.ClimateProfiles[name].PresetType, "userPreset") {
			delete(v.ClimateProfiles, name)
		}
	}
	v.processClimateProfiles(profiles)
	v.Updated = time.Now()
	v.mu.Unlock()
	return nil
}

// UpdateClimateUserPresets
// Updates the user's climate presets by fetching them from the MySubaru API.
func (v *Vehicle) UpdateClimateUserPresets(ctx context.Context) error {
	params := map[string]string{
		"presetType":                "userPreset",
		"name":                      "Cooling",
		"runTimeMinutes":            "10",
		"climateZoneFrontTemp":      "65",
		"climateZoneFrontAirMode":   "FEET_FACE_BALANCED",
		"climateZoneFrontAirVolume": "7",
		"outerAirCirculation":       "outsideAir",
		"heatedRearWindowActive":    "false",
		"heatedSeatFrontLeft":       "HIGH_COOL",
		"airConditionOn":            "false",
		"startConfiguration":        "START_ENGINE_ALLOW_KEY_IN_IGNITION",
		// "canEdit":                   "true",
		// "disabled":                  "false",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SAVE_RES_SETTINGS"]
	if _, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, params: params}); err != nil {
		v.client.logger.Error("error executing UpdateClimateUserPresets request", "error", err.Error())
		return err
	}

	return nil
}

// SaveClimateUserPresets saves a list of user-defined climate presets to MySubaru.
// This overwrites all existing user presets with the provided list.
// Maximum of 4 user presets are allowed.
func (v *Vehicle) SaveClimateUserPresets(ctx context.Context, presets []ClimateProfile) error {
	if !v.getRemoteOptionsStatus() {
		v.client.logger.Error(appErrors["SUBSCRIPTION_REQUIRED"])
		return errors.New(appErrors["SUBSCRIPTION_REQUIRED"])
	}

	if len(presets) > 4 {
		return errors.New("maximum of 4 user presets allowed")
	}

	// Work on a copy, so the caller's presets are left alone. An empty list must
	// be sent as [] (delete all), not as null.
	body := append(make([]ClimateProfile, 0, len(presets)), presets...)
	for i := range body {
		body[i].PresetType = "userPreset"
		body[i].CanEdit = "true"
		body[i].Disabled = "false"
		if v.IsEV() {
			body[i].StartConfiguration = START_CONFIG_DEFAULT_EV
		} else {
			body[i].StartConfiguration = START_CONFIG_DEFAULT_RES
		}
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SAVE_RES_SETTINGS"]
	if _, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, body: body}); err != nil {
		v.client.logger.Error("error saving climate presets", "error", err.Error())
		return err
	}

	// Refresh the presets after saving
	return v.GetClimateUserPresets(ctx)
}

// DeleteClimateUserPreset removes a user-defined climate preset by name.
// This works by fetching all user presets, removing the target, and saving the updated list.
func (v *Vehicle) DeleteClimateUserPreset(ctx context.Context, presetName string) error {
	if !v.getRemoteOptionsStatus() {
		v.client.logger.Error(appErrors["SUBSCRIPTION_REQUIRED"])
		return errors.New(appErrors["SUBSCRIPTION_REQUIRED"])
	}

	// Ensure we have the latest presets
	if err := v.GetClimateUserPresets(ctx); err != nil {
		return fmt.Errorf("failed to fetch user presets: %w", err)
	}

	// Find and collect user presets, excluding the one to delete
	var updatedPresets []ClimateProfile
	found := false

	v.mu.RLock()
	for _, profile := range v.ClimateProfiles {
		if strings.EqualFold(profile.PresetType, "userPreset") {
			if strings.EqualFold(profile.Name, presetName) {
				found = true
				continue // Skip this preset (delete it)
			}
			updatedPresets = append(updatedPresets, profile)
		}
	}

	v.mu.RUnlock()
	slices.SortFunc(updatedPresets, func(a, b ClimateProfile) int { return strings.Compare(a.Name, b.Name) })

	if !found {
		return fmt.Errorf("user preset '%s' not found", presetName)
	}

	v.client.logger.Info("deleting climate preset", "name", presetName, "remaining", len(updatedPresets))

	// Save the updated list (without the deleted preset)
	return v.SaveClimateUserPresets(ctx, updatedPresets)
}

// updateVehicleFromStatus updates basic vehicle fields from VehicleStatus data.
// has reports whether a (JSON) field carried a usable value; the last known
// value is kept for the others.
func (v *Vehicle) updateVehicleFromStatus(vs *VehicleStatus, has func(string) bool) {
	setIf(vs.EventDate.Unix() > 0, &v.reportedAt, vs.EventDate.UTC())
	if has("vehicleStateType") {
		v.EngineState = normalizeEngineState(vs.VehicleStateType)
	}
	setIf(has("odometerValue"), &v.Odometer.Miles, vs.OdometerValue)
	setIf(has("odometerValueKilometers"), &v.Odometer.Kilometers, vs.OdometerValueKm)
	setIf(has("distanceToEmptyFuelMiles"), &v.DistanceToEmpty.Miles, int(vs.DistanceToEmptyFuelMiles))
	setIf(has("distanceToEmptyFuelKilometers"), &v.DistanceToEmpty.Kilometers, vs.DistanceToEmptyFuelKilometers)
	setIf(has("distanceToEmptyFuelMiles10s"), &v.DistanceToEmpty.Miles10s, vs.DistanceToEmptyFuelMiles10s)
	setIf(has("distanceToEmptyFuelKilometers10s"), &v.DistanceToEmpty.Kilometers10s, vs.DistanceToEmptyFuelKilometers10s)
	setIf(has("remainingFuelPercent") && vs.RemainingFuelPercent >= 0 && vs.RemainingFuelPercent <= 100,
		&v.DistanceToEmpty.Percentage, vs.RemainingFuelPercent)
	setIf(has("avgFuelConsumptionMpg"), &v.FuelConsumptionAvg.MPG, vs.AvgFuelConsumptionMpg)
	setIf(has("avgFuelConsumptionLitersPer100Kilometers"), &v.FuelConsumptionAvg.LP100Km, vs.AvgFuelConsumptionLitersPer100Kilometers)

	// Skip a position that is older than the last locate result.
	if has("latitude") && has("longitude") && isValidLocation(vs.Latitude, vs.Longitude) &&
		(vs.EventDate.Unix() <= 0 || !vs.EventDate.Before(v.locatedAt)) {
		v.GeoLocation.Latitude = vs.Latitude
		v.GeoLocation.Longitude = vs.Longitude
		setIf(has("positionHeadingDegree"), &v.GeoLocation.Heading, vs.Heading)
		if vs.EventDate.Unix() > 0 {
			v.GeoLocation.Updated = CustomTime1{vs.EventDate.UTC()}
		}
	}
}

// updateEVStatusFromStatus updates EV-specific fields if this is an EV.
func (v *Vehicle) updateEVStatusFromStatus(vs *VehicleStatus, has func(string) bool) {
	if !v.IsEV() {
		return
	}
	setIf(has("evStateOfChargePercent"), &v.EVStatus.StateOfChargePercent, int(vs.EvStateOfChargePercent))
	setIf(has("evDistanceToEmptyMiles"), &v.EVStatus.DistanceToEmptyMiles, vs.EvDistanceToEmptyMiles)
	setIf(has("evDistanceToEmptyKilometers"), &v.EVStatus.DistanceToEmptyKm, vs.EvDistanceToEmptyKilometers)
	setIf(has("evDistanceToEmptyByStateMiles"), &v.EVStatus.DistanceToEmptyByStateMiles, vs.EvDistanceToEmptyByStateMiles)
	setIf(has("evDistanceToEmptyByStateKilometers"), &v.EVStatus.DistanceToEmptyByStateKm, vs.EvDistanceToEmptyByStateKilometers)
}

func setIf[T any](ok bool, dst *T, val T) {
	if ok {
		*dst = val
	}
}

// normalizeEngineState maps the older "IGN-ON" to "IGNITION_ON".
func normalizeEngineState(state string) string {
	if state == "IGN-ON" {
		return IGNITION_ON
	}
	return state
}

// isValidLocation rejects the placeholders sent when the position is unknown:
// some vehicles push 90/180 after shutdown.
func isValidLocation(lat, lon float64) bool {
	if lat == 90 && lon == 180 || lat == 0 && lon == 0 {
		return false
	}
	return ValidateCoordinates(lat, lon) == nil
}

// unmarshalSensors decodes a JSON object of sensor readings into out, leaving
// out the fields that hold null or a "no data" placeholder. The returned
// function reports whether a field carried a usable value.
func unmarshalSensors(data json.RawMessage, out any) (has func(string) bool, err error) {
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for name, raw := range fields {
		if isNoData(raw) {
			delete(fields, name)
		}
	}
	clean, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(clean, out); err != nil {
		return nil, err
	}
	return func(name string) bool {
		_, ok := fields[name]
		return ok
	}, nil
}

// isNoData reports whether a raw sensor reading is null or one of the values
// that stand for "no reading".
func isNoData(raw json.RawMessage) bool {
	switch strings.ToUpper(strings.TrimSpace(strings.Trim(string(raw), `"`))) {
	case "", "NULL", "NONE", "UNKNOWN", "NOT_EQUIPPED", "16383", "32767", "65535", "-64":
		return true
	}
	return false
}

// updateLocation applies the result of a locate request, if it has a position.
func (v *Vehicle) updateLocation(result json.RawMessage) {
	var loc struct {
		Latitude  *float64    `json:"latitude"`
		Longitude *float64    `json:"longitude"`
		Heading   json.Number `json:"heading"`
		Speed     json.Number `json:"speed"`
		Timestamp json.Number `json:"locationTimestamp"` // Unix time in milliseconds
	}
	if err := json.Unmarshal(result, &loc); err != nil {
		v.client.logger.Debug("locate result has no readable position", "error", err.Error())
		return
	}
	if loc.Latitude == nil || loc.Longitude == nil || !isValidLocation(*loc.Latitude, *loc.Longitude) {
		v.client.logger.Debug("vehicle position is not available; keeping the last known one")
		return
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	v.GeoLocation.Latitude = *loc.Latitude
	v.GeoLocation.Longitude = *loc.Longitude
	if heading, err := loc.Heading.Float64(); err == nil {
		v.GeoLocation.Heading = int(heading)
	}
	if speed, err := loc.Speed.Float64(); err == nil {
		v.GeoLocation.Speed = int(speed)
	}
	if ms, err := loc.Timestamp.Int64(); err == nil && ms > 0 {
		v.locatedAt = time.UnixMilli(ms).UTC()
		v.GeoLocation.Updated = CustomTime1{v.locatedAt}
	}
	v.Updated = time.Now()
}

// isPartField checks if a field name represents a parseable vehicle part.
func isPartField(name string) bool {
	return (strings.HasPrefix(name, "Door") && strings.HasSuffix(name, "Position")) ||
		(strings.HasPrefix(name, "Door") && strings.HasSuffix(name, "LockStatus")) ||
		(strings.HasPrefix(name, "Window") && strings.HasSuffix(name, "Status")) ||
		strings.HasPrefix(name, "TirePressure")
}

// GetVehicleStatus refreshes the readings that the vehicle last reported to
// Subaru (odometer, fuel, tires, doors, windows, locks, position).
func (v *Vehicle) GetVehicleStatus(ctx context.Context) error {
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_VEHICLE_STATUS"], v.getAPIGen())
	resp, err := v.request(ctx, apiRequest{method: GET, url: reqUrl})
	if err != nil {
		v.client.logger.Error("error while executing GetVehicleStatus request", "request", "GetVehicleStatus", "error", err.Error())
		return err
	}

	var vs VehicleStatus
	has, err := unmarshalSensors(resp.Data, &vs)
	if err != nil {
		v.client.logger.Error("error while parsing json", "request", "GetVehicleStatus", "error", err.Error())
		return err
	}

	// Guard the in-memory mutations against concurrent pollers/marshalers.
	v.mu.Lock()
	defer v.mu.Unlock()
	v.updateVehicleFromStatus(&vs, has)
	v.updateEVStatusFromStatus(&vs, has)

	val := reflect.ValueOf(vs)
	typeOfS := val.Type()
	for i := 0; i < val.NumField(); i++ {
		if isBadValue(val.Field(i).Interface()) {
			continue
		}
		name := typeOfS.Field(i).Name
		if isPartField(name) {
			v.parseParts(name, val.Field(i).Interface())
		}
	}
	v.Updated = time.Now()
	return nil
}

func isBadValue(val any) bool {
	switch t := val.(type) {
	case string:
		s := strings.TrimSpace(t)
		if s == "" {
			return true
		}
		upper := strings.ToUpper(s)
		if upper == "UNKNOWN" || upper == "NOT_EQUIPPED" {
			return true
		}
		if s == "None" || s == "16383" || s == "32767" || s == "65535" || s == "-64" {
			return true
		}
	case int:
		if t == 0 {
			return true
		}
	case float64:
		if t == 0 {
			return true
		}
	case nil:
		return true
	}
	return false
}

// GetVehicleCondition retrieves the current condition/status of various vehicle components
// such as doors, windows, and tires from the MySubaru API.
func (v *Vehicle) GetVehicleCondition(ctx context.Context) error {
	reqUrl := MOBILE_API_VERSION + urlToGen(apiURLs["API_CONDITION"], v.getAPIGen())
	resp, err := v.request(ctx, apiRequest{method: GET, url: reqUrl})
	if err != nil {
		v.client.logger.Error("error executing GetVehicleCondition request", "error", err.Error())
		return err
	}

	var sr ServiceRequest
	err = json.Unmarshal(resp.Data, &sr)
	if err != nil {
		v.client.logger.Error("error while parsing json", "request", "GetVehicleCondition", "error", err.Error())
		return err
	}
	if isJSONStringOrNull(sr.Result) {
		if sr.ErrorCode != "" {
			return ParseAPIError(sr.ErrorCode)
		}
		return errors.New("vehicle condition is not available")
	}

	var vc VehicleCondition
	has, err := unmarshalSensors(sr.Result, &vc)
	if err != nil {
		v.client.logger.Error("error while parsing json", "request", "GetVehicleCondition", "error", err.Error())
		return err
	}
	// Guard the in-memory mutations against concurrent pollers/marshalers.
	v.mu.Lock()
	defer v.mu.Unlock()

	// Parse EV-specific fields if this is an EV
	if v.IsEV() {
		setIf(has("evStateOfChargePercent"), &v.EVStatus.StateOfChargePercent, vc.EvStateOfChargePercent)
		setIf(has("evIsPluggedIn"), &v.EVStatus.IsPluggedIn, vc.EvIsPluggedIn)
		setIf(has("evChargerStateType"), &v.EVStatus.ChargerStateType, vc.EvChargerStateType)
		setIf(has("evStateOfChargeMode"), &v.EVStatus.StateOfChargeMode, vc.EvStateOfChargeMode)
		// Empty when unknown (e.g. not charging), so always update it.
		v.EVStatus.TimeToFullyCharged = vc.EvTimeToFullyCharged
	}

	val := reflect.ValueOf(vc)
	typeOfS := val.Type()

	for i := 0; i < val.NumField(); i++ {
		// v.client.logger.Debug("vehicle condition >> parsing a car part", "field", typeOfS.Field(i).Name, "value", val.Field(i).Interface(), "type", val.Field(i).Type())
		if isBadValue(val.Field(i).Interface()) {
			continue
		}

		name := typeOfS.Field(i).Name
		// Lock status must come from vehicleStatus; condition endpoint is position-only.
		if strings.HasPrefix(name, "Door") && strings.HasSuffix(name, "Position") ||
			strings.HasPrefix(name, "Window") && strings.HasSuffix(name, "Status") {
			v.parseParts(name, val.Field(i).Interface())
		}
		// if strings.HasPrefix(name, "TirePressure") {
		// 	v.parseParts(name, val.Field(i).Interface())
		// }
	}
	v.Updated = time.Now()
	return nil
}

// GetVehicleHealth
// Retrieves the vehicle health status from MySubaru API.
func (v *Vehicle) GetVehicleHealth(ctx context.Context) error {
	params := map[string]string{
		"vin": v.Vin,
		"_":   timestamp()}
	var vh VehicleHealth
	if err := v.fetchInto(ctx, GET, "API_VEHICLE_HEALTH", params, false, &vh); err != nil {
		return err
	}

	if vh.VehicleHealthItems == nil {
		return nil // no report; keep the last known one
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	// Start over, so that resolved troubles disappear.
	v.Troubles = make(map[string]Trouble)
	for i, vhi := range vh.VehicleHealthItems {
		// v.client.logger.Debug("vehicle health item", "id", i, "item", vhi)
		if vhi.IsTrouble {
			if _, ok := troubles[vhi.FeatureCode]; ok {
				t := Trouble{
					Description: troubles[vhi.FeatureCode],
				}
				v.Troubles[vhi.FeatureCode] = t
				v.client.logger.Debug("found troubled vehicle health item", "id", i, "item", vhi.FeatureCode, "description", troubles[vhi.FeatureCode])
			}
		}
	}
	return nil
}

// GetFeaturesList logs all vehicle features and their descriptions to the debug logger.
// This is primarily used for debugging and understanding what features are available.
func (v *Vehicle) GetFeaturesList() {
	for _, f := range v.Features {
		if _, ok := features[f]; ok {
			v.client.logger.Debug("vehicle features", "id", f, "feature", features[f])
		} else {
			v.client.logger.Debug("vehicle features", "id", f)
		}
	}
}

// actuate launches a remote service request on its own goroutine and returns a
// channel that receives its state transitions ("started", "stopping",
// "scheduled", ...). The last value is always "finished" (the vehicle confirmed
// the command) or "error" (see LastCommandError), after which the channel is
// closed. Cancelling ctx stops the polling goroutine; pass a context that
// outlives the command (not a short per-request one) if polling should run to
// completion.
func (v *Vehicle) actuate(ctx context.Context, params map[string]string, reqUrl, pollingUrl string) (chan string, error) {
	ch := make(chan string, MaxServiceRequestAttempts+2)
	// Never block on a caller that has stopped reading: drop intermediate states
	// once the buffer is full, always keeping room for the final one.
	progress := func(state string) {
		if len(ch) < cap(ch)-1 {
			ch <- state
		}
	}
	go func() {
		defer close(ch)
		err := v.runCommand(ctx, params, reqUrl, pollingUrl, progress)
		v.mu.Lock()
		v.lastCommandErr = err
		v.mu.Unlock()
		if err != nil {
			v.client.logger.Error("remote command failed", "request", reqUrl, "error", err.Error())
			ch <- "error"
			return
		}
		v.client.logger.Debug("remote command completed successfully", "request", reqUrl)
		ch <- "finished"
	}()
	return ch, nil
}

// LastCommandError returns why the most recently completed remote command
// failed, or nil if it succeeded. It is up to date once the command's channel
// has delivered its final state.
func (v *Vehicle) LastCommandError() error {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.lastCommandErr
}

// runCommand sends a remote command once and polls its status until it ends. It
// returns nil only if the vehicle confirmed the command.
func (v *Vehicle) runCommand(ctx context.Context, params map[string]string, reqUrl, pollingUrl string, progress func(string)) error {
	if v.client.pinRejected.Load() {
		return fmt.Errorf("command not sent, because the PIN was rejected before: %w", ErrInvalidPIN)
	}
	if pollingUrl == "" {
		pollingUrl = MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]
	}

	resp, err := v.request(ctx, apiRequest{method: POST, url: reqUrl, params: params, asJSON: true})
	if err != nil {
		return v.commandError(err)
	}

	var requestID string
	scheduledPolls := 0
	for polls := 0; polls < MaxServiceRequestAttempts; {
		// dataName field has the list of the states [ remoteServiceStatus | errorResponse ]
		if resp.DataName != "remoteServiceStatus" {
			return fmt.Errorf("unexpected response to a remote command: %q", resp.DataName)
		}
		sr, ok := v.parseServiceRequest(resp.Data)
		if !ok {
			return errors.New("error while parsing service request json")
		}
		if sr.ServiceRequestID != "" {
			requestID = sr.ServiceRequestID // absent once the request has finished
		}

		state := strings.ToLower(sr.RemoteServiceState)
		if state == "finished" || state == "failed" {
			if err = serviceRequestError(&sr, resp.Data); err != nil {
				return v.commandError(err)
			}
			if isLocateURL(reqUrl) {
				v.updateLocation(sr.Result)
			}
			return nil
		}
		if requestID == "" {
			return errors.New("remote command status cannot be tracked: no service request ID")
		}
		progress(state)

		wait := v.client.commandPollDelay
		if state == "scheduled" && scheduledPolls < maxScheduledPolls {
			// Waiting for a delayed start, which can take up to an hour.
			scheduledPolls++
			wait *= 3
		} else {
			polls++
		}
		v.client.logger.Debug("remote command is in progress", "state", state, "id", requestID)
		if err = sleepCtx(ctx, wait); err != nil {
			return err
		}
		resp, err = v.request(ctx, apiRequest{method: GET, url: pollingUrl, params: map[string]string{"serviceRequestId": requestID}})
		if err != nil {
			return fmt.Errorf("cannot get the status of the command: %w", v.commandError(err))
		}
	}
	return errors.New("the vehicle did not confirm the command in time")
}

// isLocateURL reports whether a command asks for the vehicle's position.
func isLocateURL(reqURL string) bool {
	for _, key := range []string{"API_LOCATE", "API_G1_LOCATE_UPDATE", "API_G2_LOCATE_UPDATE"} {
		for _, gen := range []string{FEATURE_G1_TELEMATICS, FEATURE_G2_TELEMATICS} {
			if strings.HasSuffix(reqURL, urlToGen(apiURLs[key], gen)) {
				return true
			}
		}
	}
	return false
}

// commandError recognizes a rejected PIN and blocks further commands until the
// PIN is changed, because repeated attempts lock it.
func (v *Vehicle) commandError(err error) error {
	var rejected loginRejectedError
	if errors.As(err, &rejected) {
		return err
	}
	if errors.Is(err, ErrInvalidCredentials) || errors.Is(err, ErrInvalidPIN) {
		v.client.pinRejected.Store(true)
		return ErrInvalidPIN
	}
	return err
}

// serviceRequestError returns why an ended service request failed, or nil if it
// succeeded. "finished" only means that processing has ended: a command the
// vehicle rejected also finishes, with success=false.
func serviceRequestError(sr *ServiceRequest, data json.RawMessage) error {
	var outcome struct {
		Success *bool `json:"success"`
	}
	_ = json.Unmarshal(data, &outcome) // parsed before
	failed := strings.EqualFold(sr.RemoteServiceState, "failed") || (outcome.Success != nil && !*outcome.Success)
	switch {
	case !failed:
		return nil
	case sr.ErrorCode != "":
		err := ParseAPIError(sr.ErrorCode)
		if sr.ErrorDescription != "" {
			return fmt.Errorf("%w (%s)", err, sr.ErrorDescription)
		}
		return err
	case sr.Cancelled:
		return ErrCommandCancelled
	default:
		return ErrCommandFailed
	}
}

// parseServiceRequest parses the JSON response from a service request into a ServiceRequest struct.
// Returns the parsed ServiceRequest and a boolean indicating success.
func (v *Vehicle) parseServiceRequest(b []byte) (ServiceRequest, bool) {
	var sr ServiceRequest
	err := json.Unmarshal(b, &sr)
	if err != nil {
		v.client.logger.Error("error while parsing service request json", "error", err.Error())
		return sr, false
	}
	return sr, true
}

// getAPIGen returns the Subaru telematics API generation (g1 to g4) for this vehicle
// based on the features present in the vehicle configuration.
func (v *Vehicle) getAPIGen() string {
	if slices.Contains(v.Features, FEATURE_G1_TELEMATICS) {
		return "g1"
	}
	if slices.Contains(v.Features, FEATURE_G2_TELEMATICS) {
		return "g2"
	}
	if slices.Contains(v.Features, FEATURE_G3_TELEMATICS) {
		return "g3"
	}
	if slices.Contains(v.Features, FEATURE_G4_TELEMATICS) {
		return "g4"
	}
	return "unknown"
}

// IsEV returns true if this vehicle is an electric vehicle (PHEV).
func (v *Vehicle) IsEV() bool {
	return slices.Contains(v.Features, FEATURE_PHEV)
}

// getRemoteOptionsStatus returns true if this vehicle has remote service options available
// (requires appropriate subscription features).
func (v *Vehicle) getRemoteOptionsStatus() bool {
	return slices.Contains(v.SubscriptionFeatures, FEATURE_REMOTE) ||
		slices.Contains(v.SubscriptionFeatures, FEATURE_COMPANION_PLUS)
}

// checkAlertSupport returns an error unless the vehicle supports the named alert
// feature, which needs G2 or newer telematics and a safety subscription.
func (v *Vehicle) checkAlertSupport(feature string) error {
	switch v.getAPIGen() {
	case FEATURE_G2_TELEMATICS, FEATURE_G3_TELEMATICS, FEATURE_G4_TELEMATICS:
	default:
		return errors.New(feature + " feature requires G2 telematics")
	}
	if !slices.Contains(v.SubscriptionFeatures, FEATURE_SAFETY) &&
		!slices.Contains(v.SubscriptionFeatures, FEATURE_COMPANION) {
		return errors.New(feature + " feature requires Safety Plus subscription")
	}
	return nil
}

// parseParts parses vehicle component data from API responses and updates the corresponding
// vehicle structures (doors, windows, tires) based on the field name and value.
func (v *Vehicle) parseParts(name string, value any) {
	re := regexp.MustCompile(`([Dd]oor|[Ww]indow|[Tt]ire)(?:[Pp]ressure)?([Ff]ront|[Rr]ear|[Bb]oot|[Ee]ngine[Hh]ood|[Ss]unroof)([Ll]eft|[Rr]ight)?([Pp]osition|[Ss]tatus|[Ll]ock[Ss]tatus|[Pp]si)?`)
	grps := re.FindStringSubmatch(name)

	if len(grps) < 2 {
		return
	}

	pn := strings.ToLower(grps[1] + "_" + grps[2])
	if len(grps[3]) > 0 {
		pn = pn + "_" + strings.ToLower(grps[3])
	}

	partType := strings.ToLower(grps[1])
	switch partType {
	case "door":
		v.parseDoor(pn, grps, value)
	case "window":
		v.parseWindow(pn, grps, value)
	case "tire":
		v.parseTire(pn, grps, value)
	}
}

// parseDoor handles door-specific parsing logic.
func (v *Vehicle) parseDoor(pn string, grps []string, value any) {
	d, exists := v.Doors[pn]
	if !exists {
		d = Door{
			Position:    grps[2],
			SubPosition: grps[3],
		}
	}

	v.applyDoorValue(&d, grps[4], value)
	d.Updated = time.Now()
	v.Doors[pn] = d
}

// applyDoorValue applies the value to the appropriate door field based on the field type.
func (v *Vehicle) applyDoorValue(d *Door, fieldType string, value any) {
	s, ok := value.(string)
	if !ok {
		return
	}
	normalized := strings.ToUpper(strings.TrimSpace(s))

	switch fieldType {
	case "Position":
		d.Status = normalized
	case "LockStatus":
		d.Lock = normalized
	}
}

// SetDoorLocks optimistically sets the lock state of the doors that report one,
// or of all doors but the hood if none does. Other parts are left alone, because
// no later report would correct them. It is
// used to reflect a confirmed remote lock/unlock command immediately, before
// the next status poll. Subaru only reports door lock status for some vehicles;
// for those, a later status poll overwrites this with the authoritative value,
// while for vehicles that never report lock status the value set here is
// preserved (GetVehicleStatus skips empty/UNKNOWN/NOT_EQUIPPED lock fields).
// It is safe for concurrent use.
func (v *Vehicle) SetDoorLocks(locked bool) {
	lockState := "UNLOCKED"
	if locked {
		lockState = "LOCKED"
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	reported := false
	for _, d := range v.Doors {
		reported = reported || hasLockState(d)
	}
	for name, d := range v.Doors {
		if name == "door_enginehood" || (reported && !hasLockState(d)) {
			continue
		}
		d.Lock = lockState
		d.Updated = time.Now()
		v.Doors[name] = d
	}
}

// hasLockState reports whether a usable lock value is known for a door.
func hasLockState(d Door) bool {
	switch strings.ToUpper(strings.TrimSpace(d.Lock)) {
	case "", "UNKNOWN", "NOT_EQUIPPED":
		return false
	}
	return true
}

// DoorLocks returns a snapshot copy of each door's reported lock state
// (e.g. "LOCKED"/"UNLOCKED"); doors with no reported lock value are omitted.
// It is safe for concurrent use.
func (v *Vehicle) DoorLocks() map[string]string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := make(map[string]string, len(v.Doors))
	for name, d := range v.Doors {
		if d.Lock != "" {
			out[name] = d.Lock
		}
	}
	return out
}

// LockState reports the aggregate door lock state. known is false when no door
// reports a usable lock value (e.g. the vehicle does not support lock status);
// otherwise locked is true only if every door reporting a value is LOCKED. It
// is safe for concurrent use.
func (v *Vehicle) LockState() (locked bool, known bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, d := range v.Doors {
		if !hasLockState(d) {
			continue
		}
		known = true
		if !strings.EqualFold(strings.TrimSpace(d.Lock), "LOCKED") {
			return false, true
		}
	}
	return known, known
}

// parseWindow handles window-specific parsing logic.
func (v *Vehicle) parseWindow(pn string, grps []string, value any) {
	w, exists := v.Windows[pn]
	if !exists {
		w = Window{
			Position:    grps[2],
			SubPosition: grps[3],
		}
	}

	if s, ok := value.(string); ok {
		w.Status = s
	}
	w.Updated = time.Now()
	v.Windows[pn] = w
}

// parseTire handles tire-specific parsing logic.
func (v *Vehicle) parseTire(pn string, grps []string, value any) {
	t, exists := v.Tires[pn]
	if !exists {
		t = Tire{
			Position:    grps[2],
			SubPosition: grps[3],
		}
	}

	pressure := toInt(value)
	if grps[4] == "Psi" {
		t.PressurePsi = pressure
	} else {
		t.Pressure = pressure
	}
	t.Updated = time.Now()
	v.Tires[pn] = t
}

// toInt converts a value to int, supporting int and float64 types.
func toInt(value any) int {
	switch v := value.(type) {
	case int:
		return v
	case float64:
		return int(v)
	}
	return 0
}

// SetGeoFence sets up a geofence for the vehicle with specified parameters.
// This is a G2-only feature that requires Safety Plus subscription.
// Parameters:
//   - latitude: Center latitude of the geofence
//   - longitude: Center longitude of the geofence
//   - radius: Radius in meters (typically 100-1000)
//   - name: Name for the geofence
//   - enabled: Whether the geofence is active
//   - entryAlert: Alert when vehicle enters the geofence
//   - exitAlert: Alert when vehicle exits the geofence
func (v *Vehicle) SetGeoFence(ctx context.Context, latitude, longitude float64, radius int, name string, enabled, entryAlert, exitAlert bool) (chan string, error) {
	if err := v.checkAlertSupport("geofence"); err != nil {
		return nil, err
	}

	// Validate input parameters
	if err := ValidateCoordinates(latitude, longitude); err != nil {
		return nil, fmt.Errorf("invalid coordinates: %w", err)
	}

	if err := ValidateGeoFenceRadius(radius); err != nil {
		return nil, fmt.Errorf("invalid radius: %w", err)
	}

	if name == "" {
		return nil, errors.New("geofence name cannot be empty")
	}

	params := map[string]string{
		"delay":      "0",
		"vin":        v.Vin,
		"pin":        v.client.pin(),
		"latitude":   fmt.Sprintf("%.6f", latitude),
		"longitude":  fmt.Sprintf("%.6f", longitude),
		"radius":     strconv.Itoa(radius),
		"name":       name,
		"enabled":    strconv.FormatBool(enabled),
		"entryAlert": strconv.FormatBool(entryAlert),
		"exitAlert":  strconv.FormatBool(exitAlert),
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// UpdateGeoFence updates an existing geofence with new parameters.
// Parameters:
//   - fenceId: ID of the geofence to update
//   - latitude: New center latitude (optional, use 0 to keep current)
//   - longitude: New center longitude (optional, use 0 to keep current)
//   - radius: New radius in meters (optional, use 0 to keep current)
//   - name: New name (optional, use empty string to keep current)
//   - enabled: New enabled status
//   - entryAlert: New entry alert setting
//   - exitAlert: New exit alert setting
func (v *Vehicle) UpdateGeoFence(ctx context.Context, fenceId string, latitude, longitude float64, radius int, name string, enabled, entryAlert, exitAlert bool) (chan string, error) {
	if err := v.checkAlertSupport("geofence"); err != nil {
		return nil, err
	}

	params := map[string]string{
		"delay":      "0",
		"vin":        v.Vin,
		"pin":        v.client.pin(),
		"fenceId":    fenceId,
		"enabled":    strconv.FormatBool(enabled),
		"entryAlert": strconv.FormatBool(entryAlert),
		"exitAlert":  strconv.FormatBool(exitAlert),
	}

	// Only include optional parameters if they are provided
	if latitude != 0 {
		params["latitude"] = fmt.Sprintf("%.6f", latitude)
	}
	if longitude != 0 {
		params["longitude"] = fmt.Sprintf("%.6f", longitude)
	}
	if radius != 0 {
		params["radius"] = strconv.Itoa(radius)
	}
	if name != "" {
		params["name"] = name
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// DeleteGeoFence removes a geofence from the vehicle.
// Parameters:
//   - fenceId: ID of the geofence to delete
func (v *Vehicle) DeleteGeoFence(ctx context.Context, fenceId string) (chan string, error) {
	if err := v.checkAlertSupport("geofence"); err != nil {
		return nil, err
	}

	params := map[string]string{
		"delay":   "0",
		"vin":     v.Vin,
		"pin":     v.client.pin(),
		"fenceId": fenceId,
		"delete":  "true",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// GetGeoFenceStatus retrieves the current status of all geofences for the vehicle.
// This method fetches information about active geofences and their current status.
func (v *Vehicle) GetGeoFenceStatus(ctx context.Context) error {
	if err := v.checkAlertSupport("geofence"); err != nil {
		return err
	}

	// This would typically make a GET request to retrieve geofence status
	// For now, we'll implement it as a placeholder that could be expanded
	// based on the actual API response structure
	return errors.New("GetGeoFenceStatus not yet implemented - requires API research")
}

// SetSpeedFence sets up a speed fence for the vehicle.
// This is a G2-only feature that alerts when the vehicle exceeds a speed limit.
// Parameters:
//   - speedLimit: Speed limit in mph
//   - enabled: Whether the speed fence is active
//   - persistent: Whether to keep the setting across restarts
func (v *Vehicle) SetSpeedFence(ctx context.Context, speedLimit int, enabled, persistent bool) (chan string, error) {
	if err := v.checkAlertSupport("speed fence"); err != nil {
		return nil, err
	}

	// Validate input parameters
	if err := ValidateSpeedLimit(speedLimit); err != nil {
		return nil, fmt.Errorf("invalid speed limit: %w", err)
	}

	params := map[string]string{
		"delay":      "0",
		"vin":        v.Vin,
		"pin":        v.client.pin(),
		"speedLimit": strconv.Itoa(speedLimit),
		"enabled":    strconv.FormatBool(enabled),
		"persistent": strconv.FormatBool(persistent),
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SPEEDFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// SetCurfew sets up a curfew for the vehicle.
// This is a G2-only feature that restricts vehicle operation during specified times.
// Parameters:
//   - startTime: Start time in HH:MM format (24-hour)
//   - endTime: End time in HH:MM format (24-hour)
//   - daysOfWeek: Array of days (0=Sunday, 6=Saturday)
//   - enabled: Whether the curfew is active
func (v *Vehicle) SetCurfew(ctx context.Context, startTime, endTime string, daysOfWeek []int, enabled bool) (chan string, error) {
	if err := v.checkAlertSupport("curfew"); err != nil {
		return nil, err
	}

	// Validate input parameters
	if err := ValidateTimeRange(startTime, endTime); err != nil {
		return nil, fmt.Errorf("invalid time range: %w", err)
	}

	if err := ValidateDaysOfWeek(daysOfWeek); err != nil {
		return nil, fmt.Errorf("invalid days of week: %w", err)
	}

	// Convert daysOfWeek array to comma-separated string
	daysStr := ""
	for i, day := range daysOfWeek {
		if i > 0 {
			daysStr += ","
		}
		daysStr += strconv.Itoa(day)
	}

	params := map[string]string{
		"delay":      "0",
		"vin":        v.Vin,
		"pin":        v.client.pin(),
		"startTime":  startTime,
		"endTime":    endTime,
		"daysOfWeek": daysStr,
		"enabled":    strconv.FormatBool(enabled),
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_CURFEW"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// request sends an API call on behalf of this vehicle: it checks the
// subscription, then makes sure of a live session with this vehicle selected.
func (v *Vehicle) request(ctx context.Context, r apiRequest) (*Response, error) {
	if !v.getRemoteOptionsStatus() {
		v.client.logger.Error(appErrors["SUBSCRIPTION_REQUIRED"])
		return nil, errors.New(appErrors["SUBSCRIPTION_REQUIRED"])
	}
	r.session = true
	r.vin = v.Vin
	r.retries = maxRequestRetries
	return v.client.do(ctx, r)
}

// fetchInto sends a vehicle-scoped request and unmarshals the response data into
// out (skipped when out is nil).
func (v *Vehicle) fetchInto(ctx context.Context, method, urlKey string, params map[string]string, j bool, out any) error {
	reqUrl := MOBILE_API_VERSION + apiURLs[urlKey]
	resp, err := v.request(ctx, apiRequest{method: method, url: reqUrl, params: params, asJSON: j})
	if err != nil {
		v.client.logger.Error("error executing request", "endpoint", urlKey, "error", err.Error())
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(resp.Data, out); err != nil {
		v.client.logger.Error("error parsing response", "endpoint", urlKey, "error", err.Error())
		return err
	}
	return nil
}

// processClimateProfiles processes and stores climate profiles based on vehicle type
func (v *Vehicle) processClimateProfiles(cProfiles []ClimateProfile) {
	if len(cProfiles) == 0 {
		v.client.logger.Debug("couldn't find any climate presets")
		return
	}

	if v.ClimateProfiles == nil {
		v.ClimateProfiles = make(map[string]ClimateProfile)
	}

	for _, cp := range cProfiles {
		re := regexp.MustCompile(`([A-Z])`)
		cpn := strings.ToLower(re.ReplaceAllString(cp.PresetType, "_$1") + "_" + strings.ReplaceAll(cp.Name, " ", "_"))

		// Always keep user presets; be permissive on vehicleType to avoid dropping valid entries.
		allowed := cp.VehicleType == ""
		if v.IsEV() {
			allowed = allowed || cp.VehicleType == "phev"
		} else {
			allowed = allowed || cp.VehicleType == "gas"
		}
		if strings.EqualFold(cp.PresetType, "userPreset") {
			allowed = true
		}
		if allowed {
			v.ClimateProfiles[cpn] = cp
		}
	}
}

// presetJSON returns the climate presets of a response as JSON. MySubaru sends the
// user and quick start presets as a string that contains JSON, and its own presets
// as a list with such a string for each preset. No presets are returned as "null".
func presetJSON(data json.RawMessage) string {
	var presets []string
	if err := json.Unmarshal(data, &presets); err == nil && presets != nil {
		return "[" + strings.Join(presets, ",") + "]"
	}
	result := string(data)
	var nested string
	if err := json.Unmarshal(data, &nested); err == nil {
		result = nested
	}
	if strings.TrimSpace(result) == "" {
		return "null"
	}
	return result
}

// DetectModelFromCode detects the Subaru model and trim from the model code.
func DetectModelFromCode(modelCode string) (model string, trim string) {
	if len(modelCode) < 3 {
		return "Unknown", "Unknown"
	}

	// Convert to uppercase for consistency
	code := strings.ToUpper(modelCode)

	// Extract model indicator (first character)
	modelIndicator := string(code[0])

	// Extract trim indicator (second and third characters combined)
	trimIndicator := string(code[1:3])

	// Model mapping based on first character
	modelMap := map[string]string{
		"P": "Outback",
		"S": "Forester",
		"L": "Legacy",
		"C": "Crosstrek",
		"K": "Crosstrek", // Older model code for Crosstrek (pre-2023)
		"A": "Ascent",
		"W": "WRX",
		"I": "Impreza",
		"B": "BRZ",
		"T": "Solterra",
	}

	model = modelMap[modelIndicator]
	if model == "" {
		model = "Unknown"
	}

	// Trim mapping based on model and second/third characters
	trimMap := map[string]map[string]string{
		"Outback": {
			"DL": "Limited XT",
			"FL": "Limited",
			"CL": "Convenience",
			"BL": "Base",
			"DH": "Limited XT Hybrid",
			"FH": "Limited Hybrid",
			"CH": "Convenience Hybrid",
			"BH": "Base Hybrid",
		},
		"Forester": {
			"DL": "Limited",
			"FL": "Premier",
			"CL": "Convenience",
			"BL": "Base",
			"DH": "Limited Hybrid",
			"FH": "Premier Hybrid",
			"CH": "Convenience Hybrid",
			"BH": "Base Hybrid",
		},
		"Legacy": {
			"DL": "Limited",
			"FL": "Limited XT",
			"CL": "Convenience",
			"BL": "Base",
		},
		"Crosstrek": {
			"DL": "Limited",
			"FL": "Premier",
			"CL": "Convenience",
			"BL": "Base",
			"DH": "Limited Hybrid",
			"FH": "Premier Hybrid",
			"CH": "Convenience Hybrid",
			"BH": "Base Hybrid",
			"RH": "Convenience", // Older trim code for 2017+ Crosstrek
		},
		"Ascent": {
			"DL": "Limited",
			"FL": "Premier",
			"CL": "Convenience",
			"BL": "Base",
		},
		"WRX": {
			"DL": "Limited",
			"FL": "STI",
			"CL": "Convenience",
			"BL": "Base",
		},
		"Impreza": {
			"DL": "Limited",
			"FL": "Premier",
			"CL": "Convenience",
			"BL": "Base",
		},
		"BRZ": {
			"DL": "Limited",
			"FL": "STI",
			"CL": "Convenience",
			"BL": "Base",
		},
		"Solterra": {
			"DL": "Limited",
			"FL": "Premier",
			"CL": "Convenience",
			"BL": "Base",
		},
	}

	if modelTrims, exists := trimMap[model]; exists {
		if trimName, exists := modelTrims[trimIndicator]; exists {
			trim = trimName
		} else {
			trim = "Unknown"
		}
	} else {
		trim = "Unknown"
	}

	return model, trim
}

// GetModelInfo returns the detected model name and trim level based on the model code.
func (v *Vehicle) GetModelInfo() (model string, trim string) {
	return DetectModelFromCode(v.ModelCode)
}

// =============================================================================
// Valet Mode
// =============================================================================

// ValetModeSettings represents the valet mode configuration
type ValetModeSettings struct {
	Enabled        bool    `json:"enabled"`
	SpeedLimit     int     `json:"speedLimit,omitempty"`
	SpeedUnit      string  `json:"speedUnit,omitempty"` // MPH or KPH
	GeoFenceOn     bool    `json:"geoFenceOn,omitempty"`
	GeoFenceLat    float64 `json:"geoFenceLat,omitempty"`
	GeoFenceLng    float64 `json:"geoFenceLng,omitempty"`
	GeoFenceRadius int     `json:"geoFenceRadius,omitempty"`
}

// GetValetModeStatus retrieves the current valet mode status
func (v *Vehicle) GetValetModeStatus(ctx context.Context) (*ValetModeSettings, error) {
	return v.fetchValetSettings(ctx, "API_VEHICLE_VALET_STATUS", map[string]string{"vin": v.Vin})
}

// GetValetModeSettings retrieves the valet mode custom settings
func (v *Vehicle) GetValetModeSettings(ctx context.Context) (*ValetModeSettings, error) {
	return v.fetchValetSettings(ctx, "API_G2_VALET_SETTINGS_FETCH", map[string]string{})
}

// fetchValetSettings fetches a valet configuration, tolerating backends that
// return the `data` field as a plain JSON string (or null) for vehicles that
// don't have valet mode provisioned. Those responses are reported as a disabled
// (zero-value) configuration rather than surfaced as an unmarshal error.
func (v *Vehicle) fetchValetSettings(ctx context.Context, urlKey string, params map[string]string) (*ValetModeSettings, error) {
	var raw json.RawMessage
	if err := v.fetchInto(ctx, GET, urlKey, params, false, &raw); err != nil {
		return nil, err
	}
	if isJSONStringOrNull(raw) {
		v.client.logger.Debug("valet mode not configured for vehicle; backend returned non-object data",
			"endpoint", urlKey, "vin", v.Vin, "data", string(raw))
		return &ValetModeSettings{}, nil
	}
	var settings ValetModeSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		v.client.logger.Error("error parsing valet settings", "endpoint", urlKey, "error", err.Error())
		return nil, err
	}
	return &settings, nil
}

// ValetModeStart enables valet mode on the vehicle
func (v *Vehicle) ValetModeStart(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay":  "0",
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "start",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_VALET_MODE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// ValetModeStop disables valet mode on the vehicle
func (v *Vehicle) ValetModeStop(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"delay":  "0",
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "stop",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_VALET_MODE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// SaveValetModeSettings saves custom valet mode settings
func (v *Vehicle) SaveValetModeSettings(ctx context.Context, settings ValetModeSettings) (chan string, error) {
	params := map[string]string{
		"vin":        v.Vin,
		"pin":        v.client.pin(),
		"speedLimit": strconv.Itoa(settings.SpeedLimit),
		"speedUnit":  settings.SpeedUnit,
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_VALET_SETTINGS_SAVE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// =============================================================================
// Geo-Fence (Boundary Alerts)
// =============================================================================

// GeoFenceSettings represents a boundary alert configuration
type GeoFenceSettings struct {
	Enabled      bool    `json:"enabled"`
	Name         string  `json:"name,omitempty"`
	Latitude     float64 `json:"latitude"`
	Longitude    float64 `json:"longitude"`
	Radius       int     `json:"radius"` // in meters
	AlertOnExit  bool    `json:"alertOnExit"`
	AlertOnEntry bool    `json:"alertOnEntry"`
}

// GetGeoFenceSettings retrieves the current geo-fence (boundary alert) settings
func (v *Vehicle) GetGeoFenceSettings(ctx context.Context) (*GeoFenceSettings, error) {
	var settings GeoFenceSettings
	if err := v.fetchInto(ctx, GET, "API_G2_GEOFENCE_FETCH", map[string]string{}, false, &settings); err != nil {
		return nil, err
	}
	return &settings, nil
}

// SaveGeoFenceSettings saves geo-fence (boundary alert) settings
func (v *Vehicle) SaveGeoFenceSettings(ctx context.Context, settings GeoFenceSettings) error {
	params := map[string]string{
		"vin":          v.Vin,
		"latitude":     fmt.Sprintf("%f", settings.Latitude),
		"longitude":    fmt.Sprintf("%f", settings.Longitude),
		"radius":       strconv.Itoa(settings.Radius),
		"alertOnExit":  strconv.FormatBool(settings.AlertOnExit),
		"alertOnEntry": strconv.FormatBool(settings.AlertOnEntry),
		"enabled":      strconv.FormatBool(settings.Enabled),
	}
	if settings.Name != "" {
		params["name"] = settings.Name
	}
	return v.fetchInto(ctx, POST, "API_G2_GEOFENCE_SAVE", params, true, nil)
}

// ActivateGeoFence activates the geo-fence alert on the vehicle
func (v *Vehicle) ActivateGeoFence(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "activate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// DeactivateGeoFence deactivates the geo-fence alert on the vehicle
func (v *Vehicle) DeactivateGeoFence(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "deactivate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_GEOFENCE_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// =============================================================================
// Speed Fence (Speed Alerts)
// =============================================================================

// SpeedFenceSettings represents a speed alert configuration
type SpeedFenceSettings struct {
	Enabled    bool   `json:"enabled"`
	SpeedLimit int    `json:"speedLimit"`
	SpeedUnit  string `json:"speedUnit"` // MPH or KPH
}

// GetSpeedFenceSettings retrieves the current speed fence (speed alert) settings
func (v *Vehicle) GetSpeedFenceSettings(ctx context.Context) (*SpeedFenceSettings, error) {
	var settings SpeedFenceSettings
	if err := v.fetchInto(ctx, GET, "API_G2_SPEEDFENCE_FETCH", map[string]string{}, false, &settings); err != nil {
		return nil, err
	}
	return &settings, nil
}

// SaveSpeedFenceSettings saves speed fence (speed alert) settings
func (v *Vehicle) SaveSpeedFenceSettings(ctx context.Context, settings SpeedFenceSettings) error {
	params := map[string]string{
		"vin":        v.Vin,
		"speedLimit": strconv.Itoa(settings.SpeedLimit),
		"speedUnit":  settings.SpeedUnit,
		"enabled":    strconv.FormatBool(settings.Enabled),
	}
	return v.fetchInto(ctx, POST, "API_G2_SPEEDFENCE_SAVE", params, true, nil)
}

// ActivateSpeedFence activates the speed fence alert on the vehicle
func (v *Vehicle) ActivateSpeedFence(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "activate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SPEEDFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_SPEEDFENCE_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// DeactivateSpeedFence deactivates the speed fence alert on the vehicle
func (v *Vehicle) DeactivateSpeedFence(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "deactivate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SPEEDFENCE"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_SPEEDFENCE_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// =============================================================================
// Curfew Alerts
// =============================================================================

// CurfewSettings represents a curfew (time fence) alert configuration
type CurfewSettings struct {
	Enabled   bool     `json:"enabled"`
	Name      string   `json:"name,omitempty"`
	StartTime string   `json:"startTime"` // HH:MM format
	EndTime   string   `json:"endTime"`   // HH:MM format
	Days      []string `json:"days"`      // SUN, MON, TUE, WED, THU, FRI, SAT
}

// GetCurfewSettings retrieves the current curfew alert settings
func (v *Vehicle) GetCurfewSettings(ctx context.Context) (*CurfewSettings, error) {
	var settings CurfewSettings
	if err := v.fetchInto(ctx, GET, "API_G2_CURFEW_FETCH", map[string]string{}, false, &settings); err != nil {
		return nil, err
	}
	return &settings, nil
}

// SaveCurfewSettings saves curfew alert settings
func (v *Vehicle) SaveCurfewSettings(ctx context.Context, settings CurfewSettings) error {
	params := map[string]string{
		"vin":       v.Vin,
		"startTime": settings.StartTime,
		"endTime":   settings.EndTime,
		"days":      strings.Join(settings.Days, ","),
		"enabled":   strconv.FormatBool(settings.Enabled),
	}
	if settings.Name != "" {
		params["name"] = settings.Name
	}
	return v.fetchInto(ctx, POST, "API_G2_CURFEW_SAVE", params, true, nil)
}

// ActivateCurfew activates the curfew alert on the vehicle
func (v *Vehicle) ActivateCurfew(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "activate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_CURFEW"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_CURFEW_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// DeactivateCurfew deactivates the curfew alert on the vehicle
func (v *Vehicle) DeactivateCurfew(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "deactivate",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_CURFEW"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_CURFEW_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// =============================================================================
// Trip Tracker / Driving Journal
// =============================================================================

// Trip represents a trip record from the vehicle
type Trip struct {
	TripID         string    `json:"tripId,omitempty"`
	StartDate      time.Time `json:"tripStartDate"`
	StopDate       time.Time `json:"tripStopDate"`
	StartLatitude  float64   `json:"startLatitude,omitempty"`
	StartLongitude float64   `json:"startLongitude,omitempty"`
	EndLatitude    float64   `json:"endLatitude,omitempty"`
	EndLongitude   float64   `json:"endLongitude,omitempty"`
	DistanceMiles  float64   `json:"distanceMiles,omitempty"`
	DistanceKm     float64   `json:"distanceKm,omitempty"`
}

// GetTrips retrieves the list of trips for the vehicle
func (v *Vehicle) GetTrips(ctx context.Context) ([]Trip, error) {
	var trips []Trip
	if err := v.fetchInto(ctx, GET, "API_TRIPS_DISPLAY", map[string]string{"vin": v.Vin}, false, &trips); err != nil {
		return nil, err
	}
	return trips, nil
}

// TripLogStart starts trip logging on the vehicle
func (v *Vehicle) TripLogStart(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "start",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_TRIPLOG_COMMAND"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// TripLogStop stops trip logging on the vehicle
func (v *Vehicle) TripLogStop(ctx context.Context) (chan string, error) {
	params := map[string]string{
		"vin":    v.Vin,
		"pin":    v.client.pin(),
		"action": "stop",
	}
	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_TRIPLOG_COMMAND"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_REMOTE_SVC_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// DeleteTrip deletes a trip log by ID
func (v *Vehicle) DeleteTrip(ctx context.Context, tripID string) error {
	params := map[string]string{
		"vin":    v.Vin,
		"tripId": tripID,
	}
	return v.fetchInto(ctx, POST, "API_TRIP_DELETE", params, true, nil)
}

// =============================================================================
// POI / Destinations
// =============================================================================

// POI represents a Point of Interest that can be sent to the vehicle
type POI struct {
	Name      string  `json:"name"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Address   string  `json:"address,omitempty"`
	City      string  `json:"city,omitempty"`
	State     string  `json:"state,omitempty"`
	Zip       string  `json:"zip,omitempty"`
	Category  string  `json:"category,omitempty"`
}

// SendPOI sends a Point of Interest (destination) to the vehicle's navigation system
func (v *Vehicle) SendPOI(ctx context.Context, poi POI) (chan string, error) {
	params := map[string]string{
		"vin":       v.Vin,
		"pin":       v.client.pin(),
		"name":      poi.Name,
		"latitude":  fmt.Sprintf("%f", poi.Latitude),
		"longitude": fmt.Sprintf("%f", poi.Longitude),
	}
	if poi.Address != "" {
		params["address"] = poi.Address
	}
	if poi.City != "" {
		params["city"] = poi.City
	}
	if poi.State != "" {
		params["state"] = poi.State
	}
	if poi.Zip != "" {
		params["zip"] = poi.Zip
	}

	reqUrl := MOBILE_API_VERSION + apiURLs["API_G2_SEND_POI"]
	pollingUrl := MOBILE_API_VERSION + apiURLs["API_G2_SEND_POI_STATUS"]

	return v.actuate(ctx, params, reqUrl, pollingUrl)
}

// GetFavoritePOIs retrieves the list of favorite POIs saved for the vehicle
func (v *Vehicle) GetFavoritePOIs(ctx context.Context) ([]POI, error) {
	var pois []POI
	if err := v.fetchInto(ctx, GET, "API_POI_FAVORITE_RETRIEVE", map[string]string{"vin": v.Vin}, false, &pois); err != nil {
		return nil, err
	}
	return pois, nil
}

// SaveFavoritePOI saves a POI to favorites
func (v *Vehicle) SaveFavoritePOI(ctx context.Context, poi POI) error {
	params := map[string]string{
		"vin":       v.Vin,
		"name":      poi.Name,
		"latitude":  fmt.Sprintf("%f", poi.Latitude),
		"longitude": fmt.Sprintf("%f", poi.Longitude),
	}
	if poi.Address != "" {
		params["address"] = poi.Address
	}
	if poi.City != "" {
		params["city"] = poi.City
	}
	if poi.State != "" {
		params["state"] = poi.State
	}
	if poi.Zip != "" {
		params["zip"] = poi.Zip
	}
	return v.fetchInto(ctx, POST, "API_POI_CREATE", params, true, nil)
}

// =============================================================================
// Roadside Assistance
// =============================================================================

// RoadsideAssistanceInfo represents roadside assistance contact information
type RoadsideAssistanceInfo struct {
	PhoneNumber    string `json:"phoneNumber"`
	Available24x7  bool   `json:"available24x7"`
	CoverageActive bool   `json:"coverageActive"`
}

// GetRoadsideAssistance retrieves roadside assistance information for the vehicle
func (v *Vehicle) GetRoadsideAssistance(ctx context.Context) (*RoadsideAssistanceInfo, error) {
	var info RoadsideAssistanceInfo
	if err := v.fetchInto(ctx, GET, "API_ROADSIDE_ASSISTANCE", map[string]string{"vin": v.Vin}, false, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// RequestRoadsideAssistance submits a roadside assistance request
func (v *Vehicle) RequestRoadsideAssistance(ctx context.Context, latitude, longitude float64, description string) error {
	params := map[string]string{
		"vin":         v.Vin,
		"latitude":    fmt.Sprintf("%f", latitude),
		"longitude":   fmt.Sprintf("%f", longitude),
		"description": description,
	}
	return v.fetchInto(ctx, POST, "API_ROADSIDE_ASSISTANCE_REQUEST", params, true, nil)
}

// =============================================================================
// Recalls and Warnings
// =============================================================================

// Recall represents a vehicle recall notice
type Recall struct {
	RecallID    string `json:"recallId"`
	Title       string `json:"title"`
	Description string `json:"description"`
	DateIssued  string `json:"dateIssued"`
	Remedy      string `json:"remedy,omitempty"`
	Status      string `json:"status"` // OPEN, COMPLETED
}

// GetRecalls retrieves any active recalls for the vehicle
func (v *Vehicle) GetRecalls(ctx context.Context) ([]Recall, error) {
	var recalls []Recall
	if err := v.fetchInto(ctx, GET, "API_RECALLS_BY_VIN", map[string]string{"vin": v.Vin}, false, &recalls); err != nil {
		return nil, err
	}
	return recalls, nil
}

// WarningLight represents an active warning light on the dashboard
type WarningLight struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Severity    string `json:"severity"` // INFO, WARNING, CRITICAL
}

// GetWarningLights retrieves any active warning lights for the vehicle
func (v *Vehicle) GetWarningLights(ctx context.Context) ([]WarningLight, error) {
	var lights []WarningLight
	if err := v.fetchInto(ctx, GET, "API_WARNING_LIGHTS", map[string]string{"vin": v.Vin}, false, &lights); err != nil {
		return nil, err
	}
	return lights, nil
}
