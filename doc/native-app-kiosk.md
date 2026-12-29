# Native App kiosk access

A kiosk grant lets a browser display one reviewed view of one installed App
release. It has no user identity, platform API key or permission to open the
ordinary App, Launchpad or administration APIs. User login duration is unchanged.

## Pair a screen

1. Import a trusted native App that implements the [display protocol](#display-protocol)
   and includes [a kiosk declaration](../runtime/native-app-examples/README.md#declare-read-only-kiosk-views).
   Try [Kiosk Display](../runtime/native-app-examples/kiosk-display/) with simulated samples.
2. In a dedicated browser profile with persistent cookies and no user login,
   open `/__tier0/kiosk/` at the HTTPS platform origin (or use the
   [App-specific LAN address](#trusted-lan-http)). Use this stable URL as the
   startup page. The initial code lasts five minutes. A new code is issued if it expires.
3. From a separate browser, sign in to the same platform origin. In the App
   catalog choose **App access** for the installed App, then open **Shop floor displays**
   next to business roles. A workspace administrator with `uns.app.manage`
   and the App's required business role can approve a screen. Select the view,
   enter a recognizable name and the code, then choose 1–8760 hours (default
   24) or continuous display until revoked. Check the release, page and read
   paths before confirming. Verify the code on the intended physical screen.
   If the code is invalid or expired, enter the current code in the same
   dialog. A release or policy conflict requires a fresh review.
4. The display opens automatically. Refresh the admin list to see last contact.
   Revoking one grant cancels its streams and prevents renewal. A new pairing
   is required to restore that screen. Other screens have their own grants.

The business roles tab remains the default for existing access links. The
kiosk tab loads only the current App, using the operator's session at
`GET /__tier0/kiosk/admin/grants/{appId}`. It shows existing grants even if
the installed version no longer declares a view. Pairing requires a published
view and the release and scope reviewed by the operator. Refresh after a
release change. The standalone management page at `/__tier0/kiosk/admin`
remains available for operators managing multiple Apps.

Use HTTPS by default. The screen and the operator approving its code must
use the same public scheme, host and port. Direct loopback HTTP is available
for development when both the host and socket peer are local. For TLS
termination, list the actual proxy peers in `GATEWAY_TRUSTED_PROXY_CIDRS`.
The kiosk requires this list before accepting a forwarded HTTPS origin,
even if `GATEWAY_TRUST_PROXY_HEADERS` is enabled. Configure the proxy to
overwrite forwarding headers, pass the public host and scheme, preserve kiosk
paths and disable event-stream buffering.

## Trusted LAN HTTP

This option starts **off** for each installed App release. Use it only on an
isolated network where the operator accepts the risk of plaintext traffic.
Anyone on the traffic path could read or alter the display, pairing code,
device credentials or administrator session. A source subnet limits where
requests can originate. It provides no encryption or proof of device identity.

1. Sign in as a workspace administrator with `uns.app.manage`. In **App access**
   → **Shop floor displays**, enable HTTP for the selected App. Review the
   warning and enter one allowed **screen source network** per line. Save.
   For one fixed screen prefer a single address such as `192.168.8.20/32`
   or `fd12::20/128`. The gateway accepts 1–16 disjoint, aligned prefixes
   within `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16` or `fc00::/7`.
2. Open the platform directly on its private HTTP IP and port to see the
   App-specific startup URL `/__tier0/kiosk/screen/{appId}`. Use that
   address on the screen and confirm the code on the same HTTP origin
   as in step 3 above. HTTPS continues to show the standard HTTPS entry.
   LAN HTTP has no generic pairing page or standalone management page.
3. Keep one screen per dedicated browser profile. Use the IP address the
   gateway actually sees for that screen. Both the HTTP host and socket peer
   must be private IP addresses. The gateway rejects known proxies and
   forwarding metadata for LAN HTTP. DNS names and forwarded client addresses
   are unsupported. Avoid NAT and transparent intermediaries that collapse
   multiple screens onto the same source address.

The CIDRs apply to displays. A signed-in administrator can still configure
the App and revoke grants from a direct private address outside the display
subnets, including while HTTP is off. Configuration uses
`POST /__tier0/kiosk/admin/http-policy` with the App, release, revision,
enable flag and CIDRs from the access panel. Concurrent edits require a
refresh. The App audit log records the administrator and both policy versions.
Migration `V3.0.0_061__native_app_kiosk_http_policy.sql` adds this policy
without enabling any existing installation.

LAN pairing and renewal send `{"appId":"…"}` to the device endpoints. Pending
codes bind the screen address, App, release, origin and policy revision.
An edit invalidates pending LAN codes. Every read and renewal rechecks the
network. Open streams recheck every two seconds. Disabling HTTP clears its
allowed networks and suspends HTTP display without revoking devices. If the
network is permitted again, refresh to resume a still-valid grant. Revoke a
retired screen separately. A new release requires fresh opt-in and pairing.
The LAN device and view cookies use separate names from the HTTPS cookies.

### Switching a LAN screen to another App

Each browser profile shares one LAN device cookie and one LAN view cookie
for the host. Open the new App's startup URL only when you intend to switch
the display. The destination must allow the screen's address.

- If the previous grant is valid and its App still has HTTP enabled, renewal
  returns `403 app_mismatch`. The browser keeps its credentials even if the
  original subnet has changed. Use a separate profile to keep both bindings,
  or choose **Pair again** on the screen and approve the new code.
- If the previous grant was revoked, expired, lost its view or release, or
  the previous App has HTTP disabled, switching to the new App clears both
  LAN cookies and returns `401 unpaired`. The screen requests a new code.
  Switching does not revoke the old database record. Revoke it separately
  if the original device is retired. A temporary lookup failure preserves
  the cookies and returns `503 unavailable`.
- On the original App, a network restriction alone returns `403 network_denied`
  and preserves the credentials. A confirmed grant failure takes precedence
  on reads and renewals. If a concurrent policy edit still permits the screen,
  the gateway rechecks the grant and retries renewal once. A second conflict
  that still allows the screen returns `503 policy_changed`.

## Lifecycle

- Each pending code identifies one browser. It cannot be used to fetch data.
  A single gateway holds up to 256 pending codes in memory. Use a single
  gateway for pairing. Restarting it invalidates pending codes only.
- A confirmed grant persists in PostgreSQL. Migration
  `V3.0.0_060__native_app_kiosk_grants.sql` creates the table with no existing
  grants. Device credentials are opaque random values. The database stores a
  digest bound to the public origin. Pairing, revocation and identifiable
  renewal failures use the existing App audit log. Repeated failures for the
  same reason are coalesced until a successful renewal.
- A host-only HttpOnly, SameSite=Strict device cookie is scoped to the device
  endpoints. Each renewal refreshes its 180-day browser retention. The
  browser sends a separate five-minute sealed cookie for display reads. Both
  are Secure on HTTPS. The screen renews every 30 seconds, including after a
  page reload. A stale lease alone cannot renew. Deleting the profile, losing
  cookies or leaving the browser offline beyond its retention requires pairing
  again. This is a browser credential, not a hardware identity. Protect the profile.
- Some browsers report an isolated LAN as offline while the gateway is
  reachable. The screen removes live readings on an offline event and
  immediately checks the gateway. A pending pairing request is allowed to
  finish. A failed connection triggers retries even without an online event.
  For unattended startup, wait for the gateway to answer before launching
  the stable URL. A browser network error page cannot run the screen's retry
  logic. Preserve the dedicated profile across restarts.
- A lease cannot extend the administrator's deadline. Lease expiry is rounded
  down to whole seconds. Renewal returns `expired` when no usable lease can
  be issued, at most a fraction of a second early. Each read checks the
  grant, approved release and exact view digest. A release swap or changed
  view requires a new approval. A temporary App or authorization outage
  pauses display and triggers retries. Existing streams are also checked every
  two seconds. Each stream ends by its lease deadline and EventSource reconnects
  with the current cookie. Local revocation cancels open connections directly.
- Keep the platform authorization key stable and protect the database.
  The screen is a separate principal. Signing out of the approving user's
  browser does not revoke a screen. Revoke retired devices explicitly.

## Display protocol

Serve a self-contained HTML document at the declared entry path. The gateway
accepts exact GETs only and sends the App a fresh loopback request with
`X-Tier0-Kiosk-View` set to the reviewed key. It sends no browser cookies,
user/role headers or bearer credentials. A normal App request cannot set that
header. Keep the internal port private. The App server must check the view
and enforce the allowed operations and record scope for that view. Limit the
App's underlying grants accordingly. A GET declaration alone cannot guarantee
that a handler is read-only.

The page runs in a sandboxed iframe with an opaque origin. Use inline scripts
and styles. External assets, direct network requests, redirects and forms are
unsupported. Send messages to the parent as illustrated below.

```js
parent.postMessage({type: 'tier0-ready'}, '*')
parent.postMessage({type: 'tier0-stream', path: '/events'}, '*')
parent.postMessage({type: 'tier0-read', path: '/sample'}, '*')
```

Use only declared read paths, without parameters. The shell accepts messages
from the active frame and performs the same-origin requests. A single read
returns JSON. A stream uses standard SSE message events. The page receives
`{type: 'tier0-data', path, data, requestStartedAt}` with the original text, or
`{type: 'tier0-error', path}`. Single-read errors also carry `requestStartedAt`
so a view can distinguish an older outstanding read from a current probe.
Check `event.source === parent`, the message
type, path, schema and sample timestamp. The shell records `requestStartedAt`
as `performance.timeOrigin + performance.now()` in milliseconds immediately
before each request, including each SSE reconnect. Use the same expression
in the child to calculate elapsed time across window contexts. This is the
start of the request, not the timestamp of an individual sample. For SSE,
account for time spent on the open response at the App. Set a local deadline
and hide stale readings even if no more messages arrive. After
reconnection, request the latest sample and ignore older frames. The gateway
limits non-streaming responses to 4 MiB.

An ordinary Launchpad page that only declares `kiosk.json` still needs this
protocol and App-side scope enforcement before it can serve as a kiosk.

### Show equipment alarms alongside live readings

The shell manages pairing, authorization and transport. Each App interprets
its own equipment signals and decides which measurements remain valid during
a fault. A healthy connection can carry an active equipment alarm.

The [Kiosk Display example](../runtime/native-app-examples/kiosk-display/README.md#sample-format)
sends speed, time and the complete active alarm list in one snapshot on both
read paths. Its `alarms` field is local to the example. The gateway passes the
payload through unchanged and requires no new route or grant.

| Observation | Example display |
| --- | --- |
| Fresh snapshot with an empty list | Show live speed, sample time and “当前无报警”. |
| Fresh snapshot with one or more faults | Keep updating speed and time. Highlight each affected axis or device and its code. Mark a missing code explicitly. |
| Some or all faults clear | Replace the entire list on the next fresh snapshot. Ignore duplicate or older snapshots from either path. |
| Stream reconnects (e.g. lease rotation) | Probe `/sample` immediately and keep the live reading and active alarms while the current snapshot remains fresh. |
| Both paths fail, active `/sample` fails, data expires or the snapshot is invalid | Remove the reading, gauge fill and active alarms together. Show unknown equipment state and keep the last valid sample time until fresh data arrives. |
| Grant expires or is revoked | The shell removes the view and handles pairing independently. |

For a real App, check source identity, freshness and measurement quality
before publishing a snapshot. Map device-specific fault flags and codes in
the App. Never turn missing diagnostics into an empty alarm list. When a
fault itself invalidates a measurement (such as an out-of-range speed or
sensor loss) or produces more alarms than fit on screen, clear only the
invalid measurement or summarize overflow rather than hiding valid active
alarms behind an unknown state. Keep the view read-only. Clearing a display
marker sends no acknowledgement, reset or control request to the equipment.

### Keep a display reference across short interruptions

For a relative gauge, keep the operator's zero or comparison value separate
from the live reading and trend window. Capture it from a valid sample in
the view. When data is unavailable, hide derived values and disable capture.
Never replay a stale sample, extend its deadline or silently set a new zero.

The [speed comparison example](../runtime/native-app-examples/kiosk-display/README.md#per-screen-speed-reference)
uses an App-defined `speedRun` in both JSON and SSE. The producer changes it
when comparability breaks, including faults a disconnected screen could
miss. The view accepts only a newer, fresh sample in the same run before the
previous deadline. For a real dial, check the equipment instance, advancing
scan, position continuity and relevant fault flags at the source. Choose a
gap limit suitable for the instrument. Discard the reference whenever the
App cannot establish continuity. The example's five seconds apply to its
simulated one-second cadence.

Normal lease renewal with the same view keeps the iframe. A reload, offline
reset, failed authorization or grant change can destroy it. A new view must
start without a reference. Pairing restores access only. The gateway stores
no display values and the sandbox needs no extra permission or write path.
