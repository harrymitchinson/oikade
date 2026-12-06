<!-- Generated from internal/capability by its tests: go test ./internal/capability -update -->

# Capabilities

Every capability Oikade knows, named as a person would say them rather than as a protocol does. A home names them through `oikade`'s constants and its devices' handles, and a plugin through `contract/v1`'s. Any other name is unknown. [Devices](devices.md#capabilities) says what each one means, and how the Matter bridge shows it.

A `name` capability's value is one of its names. The number in brackets after each is what claims hold and the `oikade_capability_value` gauge exports, and names are only ever added, so a number keeps its name.

A light's colour is one value in a home, `color`, written as `White(kelvin)` or `HS(hue, saturation)`. A device doesn't report it: a plugin reports its parts, `color-temperature` while the light shows a white, and `hue` and `saturation`.

| Name | In a home | Type | Range | Writable | Matter |
|---|---|---|---|---|---|
| `battery` | `oikade.Battery` | number | 0 to 100% |  | Power Source (0x002F) BatPercentRemaining (0x000C) |
| `brightness` | `oikade.Brightness` | number | 0 to 100% | yes | Level Control (0x0008) CurrentLevel (0x0000) |
| `color` | `oikade.Color` | colour | `White(kelvin)` or `HS(hue, saturation)` | yes | none |
| `color-temperature` | in `oikade.Color` | number | 1000 to 20000 K | yes | Color Control (0x0300) ColorTemperatureMireds (0x0007) |
| `hue` | in `oikade.Color` | number | 0 to 360° | yes | Color Control (0x0300) CurrentHue (0x0000) |
| `humidity` | `oikade.Humidity` | number | 0 to 100% |  | Relative Humidity Measurement (0x0405) MeasuredValue (0x0000) |
| `illuminance` | `oikade.Illuminance` | number | 0 to 3576000 lux |  | Illuminance Measurement (0x0400) MeasuredValue (0x0000) |
| `link-quality` | `oikade.LinkQuality` | number | 0 to 255 |  | none |
| `locked` | `oikade.Locked` | bool |  | yes | Door Lock (0x0101) LockState (0x0000) |
| `mode` | `oikade.Mode` | name | `auto` (0), `heat` (1), `cool` (2), `dry` (3), `fan` (4) | yes | Thermostat (0x0201) SystemMode (0x001C) |
| `occupied` | `oikade.Occupied` | bool |  |  | Occupancy Sensing (0x0406) Occupancy (0x0000) |
| `on` | `oikade.On` | bool |  | yes | On/Off (0x0006) OnOff (0x0000) |
| `open` | `oikade.Open` | bool |  |  | Boolean State (0x0045) StateValue (0x0000), inverted |
| `position` | `oikade.Position` | number | 0 to 100% | yes | Window Covering (0x0102) CurrentPositionLiftPercent100ths (0x000E) |
| `saturation` | in `oikade.Color` | number | 0 to 100% | yes | Color Control (0x0300) CurrentSaturation (0x0001) |
| `setpoint` | `oikade.Setpoint` | number | 0 to 50°C | yes | Thermostat (0x0201) OccupiedHeatingSetpoint (0x0012) |
| `temperature` | `oikade.Temperature` | number | -273.15 to 1000°C |  | Temperature Measurement (0x0402) MeasuredValue (0x0000) |
