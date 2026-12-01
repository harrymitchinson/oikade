# Hue plugin

This plugin serves the lights and motion sensors on a Philips Hue bridge, over the bridge's own API on your network. Your home imports it once for each bridge.

Each device appears in `oikade list devices` as `hardware/<plugin>/<ID>`, where `<plugin>` is the name your home imports it by.

## Setting it up

1. **Import it** in your home's code, and deploy:

   ```go
   home.Plugin("hue", hue.New(hue.Config{})).
   	HideFromMatter() // the Hue bridge puts these in the Home app itself
   ```

   Until it has a key for the bridge, `oikade status` says `Plugin hue needs setup: run oikade setup hue`.
2. **Run setup,** from any machine that reaches the host, then press the link button on the bridge when it asks. The host keeps the key the bridge gives, with the bridge's ID, and the devices come online within seconds, with no deploy:

   ```sh
   $ oikade setup hue
   Looking for Hue bridges over mDNS
   Found Hue Bridge Pro C42996FFFEC84D62
   Press the link button on the bridge
   ✓ hue is set up: 60 devices
   ```

   Setup waits 2 minutes for the button. The bridge names the key `oikade#hue`, after the plugin.
3. **Run `oikade types`,** which adds a line to `devices.go` for each of the bridge's devices, in its room in the Hue app:

   ```go
   var HallLight = oikade.Device[oikade.OnOffLight]("hue/0x7cc6b6fffecb1814", Hall)
   ```

**Setup finds the bridge over mDNS** on the host's network, or at `Address`. With more than one bridge and no `Address`, it lists them and asks which, by ID, as it does when the bridge it set up before doesn't answer. Run again while its key works, it changes nothing. A key removed in the Hue app, or a new bridge, needs setup again, and the bridge's button pressed.

**A Hue bridge puts its devices in the Home app itself,** so on Oikade's Matter bridge too they'd show twice. `HideFromMatter()` keeps them off it ([Hiding a plugin's devices from Matter](../../docs/devices.md#hiding-a-plugins-devices-from-matter)).

| `hue.Config` field | What it is |
|---|---|
| `Address` | The bridge's IP address or host name, with its port if it isn't 443, for a bridge mDNS can't reach. Without it, the plugin finds the bridge over mDNS by its ID. |

**The bridge's certificate is checked,** so nothing else on your network can pose as the bridge and take its key. Philips Hue signs each bridge's certificate for its bridge ID, and the plugin carries Philips Hue's root certificates and checks the ID against the bridge it has a key for. A certificate it refuses shows in `oikade status`, with what it's for.

## What it reports

A device's ID is its Zigbee MAC, as Zigbee2MQTT writes it, such as `0x7cc6b6fffecb1814`. It stays the same on a new bridge, and when a device moves from the Hue bridge to Zigbee2MQTT, so only the plugin in its line's hardware changes, from `hue/0x7cc6b6fffecb1814` to `zigbee/0x7cc6b6fffecb1814`. Its manufacturer, model, firmware version, name and room are as the Hue app has them.

| On the bridge | Device type | Capabilities |
|---|---|---|
| A light that only turns on and off | `OnOffLight` | `on` |
| A light that dims, including colour lights | `DimmableLight` | `on`, `brightness` |
| A plug, such as the Hue smart plug | `OnOffPlugInUnit` | `on` |
| A motion sensor | | `occupied`, `temperature`, `battery` |

- **`brightness`** is in percent, from 0 to 100, as the bridge has it, such as `49.8`.
- **A motion sensor** turned off in the Hue app isn't `occupied`. A value a sensor hasn't got yet, such as one just added, is left out.
- **A device is offline while the bridge can't reach it over Zigbee,** as the Hue app shows it unreachable.

## Writes

A write turns a light on or off, sets its brightness, or both, and returns once the bridge has taken it, before the light has changed. The light's own report then shows it, within a second or so.

- **A write of `on` and `brightness` together is one light command,** so the light comes on at that brightness rather than at its last.
- **A brightness written to a light that's off leaves it off,** as what it comes on at, whoever turns it on. The bridge keeps it (checked on a Hue Play).

The bridge takes about ten light commands a second, so the plugin sends at most one every 100 ms, in the order they came. A write that's still waiting its turn after 4 seconds, as in a scene of many lights, goes when its turn comes. A newer write to the same light joins the one still waiting, each value at its newest, so the light ends where you last set it, in one command.

A write fails at once while the bridge doesn't answer. A bridge that doesn't answer a write within 5 seconds is taken as gone: every device goes offline, and the plugin finds and reads the bridge again. A write the bridge refuses, such as to a light it can't reach, fails with what the bridge said, and one refused after it stopped waiting is logged as `Could not write to Hue light`.

## Keeping up, and when things go wrong

The plugin reads everything on the bridge once, then follows the bridge's event stream, so a change shows in `oikade status` within a second or so. When a device or room is added, removed or changed in the Hue app, it reads everything again.

While the bridge doesn't answer, every device is offline and `oikade status` says why. The plugin tries again after 5 s, doubling up to a minute. A key the bridge refuses, as one removed in the Hue app, needs setup again, and is tried again every minute until then. A stream the bridge ends, after a minute or more, is opened again at once, with the devices online meanwhile.

## What it can't do

- **Colour, colour temperature and a motion sensor's light level aren't reported,** until Oikade has capabilities for them.
- **Dimmer switches and buttons aren't reported.** The host's log names each kind once, as does any device with more than one light.
- **MotionAware areas,** where lights sense movement, aren't reported.
