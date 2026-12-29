# Native Node.js App examples

Each example is a Node.js App that listens on the loopback address and port supplied by Edge. Use a trusted ZIP with `meta.json`, `package.json` and a direct `runtime.entry` such as `server.mjs`. The health check uses the internal `runtime.healthPath`. The public page must handle `APP_BASE_PATH`.

For a source App, Edge provides npm and pnpm for installing dependencies and running build scripts. To deploy offline, build the App beforehand, set `runtime.artifactMode` to `prebuilt`, and include the entry, required assets and production dependencies. Native modules must match the target OS, CPU, libc and Node.js version.

To build all three ZIPs from the repository root, run this command in PowerShell 7.

```powershell
./scripts/deploy/package-native-app-examples.ps1 -OutputDirectory <new-output-directory>
```

- `hello.zip` is a prebuilt welcome page with no dependencies or data grants. To package it separately, put `meta.json`, `package.json`, `server.mjs` and `index.html` from [hello](hello/) at the ZIP root.
- `metadata.zip`: grant `record:read` on selected Collections. Reads App context and active authorized Collection metadata using OpenAPI v2.
- `records.zip`: grant `record:read`, `record:write`, `record:delete`. Creates, reads, updates and soft-deletes records through OpenAPI v2. Update/delete require the current record revision. Use a test Collection with string `title`/`status` fields, or edit the example form JSON to match its schema.

On the **App** page (`/app`), choose **More → Import App** and select a ZIP. Review the requested data access and choose **Import**. The packager includes the shared `uns-server.mjs` and `uns-index.html` as `server.mjs` and `index.html` in the metadata and records ZIPs. All three examples have no npm dependencies. Their Node.js processes share the platform's public port via `/apps/<appId>/`.

The App-scoped API key stays in the server environment and is never sent to the browser. App code can read only explicitly granted Collections. The example bridge accepts a fixed set of operations. Install only trusted code, as the App runs with the permissions of the Edge service account.

Open **Native Hello** from Launchpad. The circuit boards stack on arrival, and each one-second SSE event triggers a signal animation. Try pausing and replaying the animation or enabling reduced motion in your system settings. Expand the runtime details to check the App ID, public path and Node.js version, then stop and restart the App from the App page.

The welcome page supports Chinese, English, Japanese, Korean, Thai and Russian. It checks the same-origin Edge settings `APP_LANG_PREFERENCE` and `APP_LANG` (including the account language) in that order, then the browser's preferred languages, and falls back to English.

## Try role-based access

To restrict a fresh Hello installation to operators, include a `roles.json` file next to `meta.json` at the ZIP root before importing.

```json
{
  "roles": [
    { "role_key": "line_operator", "name": "Line Operator" }
  ]
}
```

Review the role mapping during import. Role keys are shared across the workspace. An existing role may already have members. In **App access**, assign Line Operator to a local account or user group. Verify that an assigned user can launch Hello, then remove the assignment and reload Launchpad. The tile should disappear and authenticated requests to `/apps/<appId>/api/info` should return HTTP 403. Administrators need a matching role to enter a restricted App, too. An App with no role restrictions is open to all active workspace members.

## Declare read-only kiosk views

An App can describe candidate display views in an optional `kiosk.json` beside
`meta.json` at the package root. The standalone [Kiosk Display](kiosk-display/)
example shows simulated speed and active equipment alarms from the same
snapshot over JSON and SSE. It also shows how to keep a [per-screen
reference](kiosk-display/README.md#per-screen-speed-reference) across a brief interruption.
Package this example separately using its README.

```json
{
  "schemaVersion": 1,
  "views": [
    {
      "key": "line",
      "name": "Line speed",
      "entryPath": "/display",
      "readPaths": ["/sample", "/events"]
    }
  ]
}
```

The App import preview API returns the declaration as `kiosk`. A successful
install stores it in the release manifest. Omit the file to declare no views,
including when replacing a release. Existing installations are unchanged until
a new package is installed. Uploading an identical ZIP can leave the installed
release unchanged.

Use the App page for imports if either the ZIP or the installed release
declares kiosk views. MCP deployment rejects both cases, including attempts
to remove existing views by replacing the App with a ZIP that omits the file.

- Use 1–32 views. Keys are case-sensitive and unique within the package. Each
  key must contain 1–128 ASCII characters matching `^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`.
  The prefix `tier0.system.stream.` is reserved.
- A view may include a display `name` and a `description`. Both are optional.
  If present, each must be a nonblank string without NUL. Edge trims surrounding
  whitespace before applying the limits of 63 Unicode code points for the name
  and 512 for the description.
- Give each view one page and 1–32 distinct read endpoints. The page cannot
  also be a read endpoint for that view.
- Paths describe exact GET requests relative to `APP_BASE_PATH`. Start with
  `/` and use up to 512 ASCII characters from letters, digits, `-`, `.`, `_`,
  `~` and `/`. Only the root can end with `/`. Empty segments, dot segments,
  URL escapes, wildcards, queries and fragments are invalid. Kiosk declarations
  exclude `/__tier0` and its descendants in every mount mode to avoid conflicts
  with the native gateway.
- The root name `kiosk.json` is reserved. Move unrelated files with that name
  into a subdirectory. The installer rejects wrong casing, directories,
  duplicate or unknown JSON fields and files larger than 1 MiB.

**This declaration grants no access.** The App author must ensure the listed
handlers are read-only. A GET path alone cannot prove this or restrict which
records an App returns. The App must restrict the selected view on its server.
See [native kiosk access](../../doc/native-app-kiosk.md) for the separate
device grant, automatic renewal and display protocol. Ordinary App routes
retain their existing login and role checks.

## Try data grants

[`create-app.json`](create-app.json) is a separate OpenAPI v2 example. Its ordered requests create a Collection, register an external App and grant read and write access to that Collection. It does not install a ZIP or give users access to a local App.
