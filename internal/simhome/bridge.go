package simhome

import (
	"time"

	"oikade.dev/internal/devicetype"
)

// FromHome turns an oikade.Home into a Home that runs in zone. Package oikade fills it in, because
// its compiled form is internal, and nothing outside it can reach that without being in its public
// API.
var FromHome func(home any, zone *time.Location) (Home, error)

// FromWrite reads an oikade.Write as one device's value, for a test to report, and fails for a
// room's or a group's. Package oikade fills it in, as it does FromHome.
var FromWrite func(write any) (device, capability string, value any, err error)

// TypeOf is an oikade.DeviceType's name, or empty for nil. Package oikade fills it in, as it does
// FromHome.
var TypeOf func(t any) devicetype.Type
