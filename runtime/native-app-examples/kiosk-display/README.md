# Kiosk Display

This dependency-free Node.js App shows simulated line speed, a local speed
comparison and equipment alarms in Chinese. It has no machine connection,
data grants, platform API key or equipment controls. Use Node.js 22.20 or later.

1. Put `meta.json`, `package.json`, `kiosk.json`, `server.mjs` and `index.html`
   at the root of a ZIP. Import the ZIP on the App page of a build with
   native kiosk support.
2. Open `/__tier0/kiosk/` in a separate screen browser profile. On an
   administrator's browser, open `/__tier0/kiosk/admin`, select Kiosk Display
   and the `line` view, review its three paths, then pair the screen.
3. Watch for 24 seconds. Every six seconds the simulation changes between
   no alarms, an axis fault, an axis and a sensor fault together, and the
   sensor fault alone. The cycle follows the server clock and can start in
   any phase. Speed and time keep updating every second throughout.
4. While axis 2 is healthy, select “设为本屏基准”. The difference starts at
   0.0 m/min. Watch it change with speed. The next axis 2 fault clears the
   reference. A sensor-only alarm allows a new comparison.
5. Reload the screen to reconnect. Revoke its grant to stop the display.
   When replacing an installed release, review and pair the new release
   as described in [kiosk access](../../../doc/native-app-kiosk.md).

## Sample format

Both `/sample` (latest JSON) and `/events` (SSE) deliver the same complete
snapshot. This example defines the following payload.

```json
{
  "at": 1767225612000,
  "speed": 84.4,
  "speedRun": null,
  "alarms": [
    { "axis": 2, "code": "E-017" },
    { "device": "出料传感器", "code": null }
  ]
}
```

- `at` is the sample time in Unix milliseconds. The screen displays UTC+8.
  `speed` is a finite value from 0 to 120 m/min.
- `alarms` lists all active alarms, up to 16 in this example. Each has
  either a nonnegative integer `axis` or a `device` label. Send `code` as
  text to preserve leading zeros, or `null` for a fault without a reported
  code (“未上报码”). Labels and codes must be nonblank and at most 48 UTF-16
  code units. The page renders them as text.
- A fresh `alarms: []` clears all markers. A missing or malformed list
  invalidates the snapshot. The App never acknowledges or resets a fault.
- `speedRun` identifies samples that the App can compare. The example
  generates a new UUID at startup, after an axis 2 fault, on a non-increasing
  source clock or after a gap of at least five seconds. During an axis 2
  fault it sends `null`. Both read paths and all screens share the same
  source identifier. The reference value stays private to each screen.

## Per-screen speed reference

The button captures the current speed and sample time in this document.
It makes no request. Selecting it again replaces only this screen's
reference. A reading of 85.9 against a reference of 84.4 shows +1.5 m/min.

If both paths fail, the page hides the reading and difference and disables
the button. A newer valid sample can resume the comparison only before the
previous sample's original deadline, with a source gap under five seconds
and the same `speedRun`. Each accepted sample advances the deadline.
Duplicates never advance it. A conflicting copy at the same timestamp
disables comparison while the original speed and alarms retain their deadline.

After expiry, a source change, an invalid new sample or an axis 2 fault,
set a new reference. Older payloads with no `speedRun` can still show speed
and alarms. Comparison requires a string of 1–64 ASCII letters, digits,
underscores or hyphens. Reloading the page or replacing its iframe also
starts with no reference.

## Freshness and recovery

The sandboxed page requests both paths through the parent. “实时同步” describes
data freshness. The separate alarm strip shows equipment status. Only a
newer snapshot can replace the current reading and alarm list. Keep server
and browser clocks synchronized. The page rejects samples five seconds old
or more than one second ahead. Time in transit counts toward the five seconds.

On a stream error (including routine five-minute lease rotation), the page
requests `/sample` immediately and keeps the still-fresh reading and alarms
while the fallback check succeeds or until the five-second deadline. It also
polls `/sample` roughly every two seconds while updates are missing. A failed
fallback read does not clear a healthy live stream. When `/sample` also fails
after a stream error, fails as the active path, the sample expires or a newer
snapshot fails validation, the page hides speed and alarms together, marks
equipment state unknown and keeps the last valid time. A newer valid snapshot
restores the view automatically, including after a synchronized backward clock
step once the previous sample has expired. The parent handles authorization
and stream reconnection.

## Read-only boundary

The server binds to loopback only. The platform checks the device grant
and supplies `X-Tier0-Kiosk-View: line`. That header is a routing signal on
the trusted loopback hop, never a standalone credential. Do not expose
the internal port. The only public view paths are the exact GET routes
listed in `kiosk.json`, relative to `APP_BASE_PATH`. A normal Launchpad visit
does not open this kiosk-only page. The runtime uses `/healthz` internally.

## Regression tests

From the repository root, run the following command with Node.js. The tests
use loopback HTTP, simulated time and the actual inline page scripts.

```sh
node --test scripts/kiosk-display.test.mjs scripts/kiosk-screen.test.mjs
```
