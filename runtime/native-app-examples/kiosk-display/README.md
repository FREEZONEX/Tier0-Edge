# Kiosk Display

This dependency-free Node.js App shows a simulated line speed in Chinese.
It doesn't connect to a machine, request data grants or use a platform API key.

1. Put `meta.json`, `package.json`, `kiosk.json`, `server.mjs` and `index.html`
   at the root of a ZIP. Import the ZIP on the App page of a build with
   native kiosk support.
2. Open `/__tier0/kiosk/` in a separate screen browser profile. On an
   administrator's browser, open `/__tier0/kiosk/admin`, select Kiosk Display
   and the `line` view, review its three paths, then pair the screen.
3. Check that the sample time advances every second. Reload the screen to
   reconnect. Revoke its grant to stop the display.

The page runs inside the kiosk sandbox. The parent handles authorization and
reads. The page requests `/events` (SSE) and `/sample` (latest JSON) through
the parent. It discards out-of-order samples and clears readings five seconds
after the last fresh sample. Keep the server and browser clocks synchronized.
The last timestamp stays visible during a data interruption. The host handles
authorization failures separately.

The server binds to loopback only. The platform checks the device grant
and supplies `X-Tier0-Kiosk-View: line`. That header is a routing signal on
the trusted loopback hop, never a standalone credential. Do not expose
the internal port. The only public view paths are the exact GET routes
listed in `kiosk.json`, relative to `APP_BASE_PATH`. A normal Launchpad visit
does not open this kiosk-only page. The runtime uses `/healthz` internally.
