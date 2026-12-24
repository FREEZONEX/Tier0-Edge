<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="frontend/apps/web/src/assets/custom-nav/logo-edge-dark.svg">
    <img src="frontend/apps/web/src/assets/custom-nav/logo-edge-light.svg" width="255" alt="Tier0 Edge">
  </picture>
</h1>

<p align="center"><strong>An open-source Unified Namespace (UNS) for industrial data</strong></p>

<p align="center">
  <a href="https://github.com/FREEZONEX/Tier0-Edge/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/FREEZONEX/Tier0-Edge?label=Download&amp;color=669900"></a>
  <a href="LICENSE"><img alt="Apache License 2.0" src="https://img.shields.io/badge/License-Apache_2.0-blue"></a>
  <a href="https://tier0.app/"><img alt="Try Tier0 Cloud" src="https://img.shields.io/badge/Tier0_Cloud-Free_trial-555"></a>
</p>

<p align="center">
  <strong>English</strong> · <a href="README.zh-CN.md">简体中文</a>
</p>

Tier0 Edge connects industrial equipment to a local workspace. Collect readings from PLCs and sensors, organize them by plant and machine, and use the same data in dashboards, alarms, and Node.js apps. Collection and local apps keep running without a cloud connection.

[Install Edge](#install-edge) · [Collect your first reading](#collect-your-first-reading) · [Run an app](#run-an-app) · [Connect an AI client](#connect-an-ai-client) · [Build from source](#build-from-source)

## Architecture

Follow the temperature reading from a pump controller to a local app.

```mermaid
flowchart LR
    PLC["PLC or sensor"] --> Source["Source"]
    Source --> Stream["Published Stream"]
    Stream --> Collection["Collection<br/>Records and Samples"]
    Collection --> Topic["UNS topic"]
    Collection --> Apps["Local apps"]
    Collection --> API["OpenAPI v2 and MCP"]
```

| Component | What it does | Pump example |
| --- | --- | --- |
| Source | Stores the connection settings for a device. | A Modbus TCP connection to the pump controller. |
| Stream | Reads data from a Source, transforms it, and writes it to a Collection. | Convert the temperature register to degrees Celsius. |
| Collection | Defines the schema for Records and optional time-stamped Samples. | The `pump01_temp` Record identifies the sensor. Samples hold readings such as 21.2 °C and 21.4 °C. |
| Namespace | Organizes directories and topics that display Collections or selected fields. | `Plant A / Line 1 / Pump 01` shows the latest temperature. |

Edge bundles PostgreSQL and TimescaleDB for local storage, MQTT for device messaging, and Node.js for apps. See the [UNS data model](backend/internal/domain/mcpserver/documents/uns.en-US.md).

## Install Edge

[Download a native installer](https://github.com/FREEZONEX/Tier0-Edge/releases/latest) for your operating system and CPU. Native installers include the runtime and database. You can also [run Edge with Docker](#docker).

> [!IMPORTANT]
> A fresh installation uses **`tier0`** for both the administrator username and password. Anyone who can reach the login page can use these public credentials. Install on a trusted network and change the password before allowing other devices to connect.

### Native installers

| Platform | Package | Start Edge |
| --- | --- | --- |
| [Windows x64](deploy/windows-native/README.txt) | `Tier0-Edge-Windows-x64-Setup.exe` | Run Setup as your regular user, choose a writable folder, then open Edge from the system tray. |
| [macOS](deploy/macos-native/README.en.txt) | `Tier0-Edge-macOS-arm64.dmg` for Apple silicon or `Tier0-Edge-macOS-amd64.dmg` for Intel | Open the disk image, double-click **Install**, then open Edge from the menu bar. |
| [Linux](deploy/linux-native/README.md) | `Tier0-Edge-linux-amd64.run` for x86-64 or `Tier0-Edge-linux-arm64.run` for ARM64 | Run the matching installer with `sudo`. The systemd service starts automatically. |

Linux builds target Ubuntu 24.04 with systemd. Allow at least 2 GB of free RAM and 2 GB of free disk space for installation, plus space for history, apps, and backups. Size storage for the number of signals, sampling frequency, and retention period.

To limit access to the Linux host, run these commands from the download directory. On ARM64, substitute `arm64` for `amd64`.

```bash
bash ./Tier0-Edge-linux-amd64.run --check
sudo bash ./Tier0-Edge-linux-amd64.run --listen-ip 127.0.0.1 --no-connect
sudo systemctl status tier0-edge.service
```

### Docker

For a fresh install with Docker Compose v2 and Linux containers, run the following from a terminal. The published `3.0.2` image targets Linux AMD64. If you already run 3.0.1, read the [upgrade notes](#upgrades-and-remote-access) first.

```bash
git clone https://github.com/FREEZONEX/Tier0-Edge.git
cd Tier0-Edge
docker compose pull
docker compose up -d --no-build --wait --wait-timeout 200
docker compose ps
```

Compose publishes only the web port and stores data, credentials, and node identity in the `edge-data` volume. `docker compose down` keeps the volume. Adding `-v` deletes it.

<details>
<summary>Build the Docker image from this checkout</summary>

Native installers and Docker images ship separately. To run the code in your checkout, use Bash from the repository root.

```bash
bash deploy/docker/build.sh
export TIER0_EDGE_REPOSITORY=tier0-edge-local
docker compose up -d --no-build --pull never --wait --wait-timeout 200
```

See the [Docker guide](deploy/docker/README.md) for ports, logs, site selection, and upgrades.

</details>

### First sign-in

Use the address shown by the installer or launcher. The default web address on the same computer is <http://127.0.0.1:18080>. Native installations can use a LAN address, and desktop installers can select another available port.

- **Windows and macOS** can sign you in automatically on `127.0.0.1` or `localhost` when the browser runs under the same OS account as Edge. New sessions use `tier0`. Existing sessions keep their current account. Avoid sharing this OS account.
- **Linux, Docker, LAN, and proxy access** require sign-in. Change the initial password in account security settings. Upgrading with existing data preserves your password.
- **Forgot your desktop password?** Open **Settings → Set or reset access password** from the tray or menu bar. The one-time page expires in five minutes. `state/LOGIN.txt` contains installation details and does not track password changes.

<details>
<summary>Password changes and Fleet accounts</summary>

Use 8–32 characters and at most 72 UTF-8 bytes. Changing the password invalidates old sessions. Reopen Edge from the tray or menu bar, or sign in again with the new password.

New accounts synced from Fleet share a public initial password and must change it on first local sign-in. Restrict access until these users have signed in and changed their passwords. Subsequent syncs preserve their passwords.

</details>

## Collect your first reading

The native runtime supports Modbus, OPC UA, S7, KNXnet/IP, and BACnet/IP. For this example, use a Modbus TCP test controller or simulator with a known temperature register.

1. **Connect the controller.** Create a Modbus TCP Source. Enter the host, port, and unit ID. Save the Source, test the connection, and enable it.
2. **Map the temperature.** Create an acquisition Stream for this Source. In the tag table, add a read-only tag with code `pump01_temp`. Set the register address, data type, scale, and unit using the device manual. For example, if the register reports tenths of a degree, a raw value of `214` should give `21.4 °C`.
3. **Store the readings.** Select **Single table · Samples** and **Auto-create**. Name the Collection `Pumps`. Save and publish the Stream. The first reading creates a Record with the tag code as its ID.
4. **Check the result.** Verify that the Stream is running. Open `Pumps` and inspect the Samples for `pump01_temp`. Compare the `value` and timestamp with the controller. Once three Samples arrive, you can also query them with an [AI client](#connect-an-ai-client).

For MQTT devices, manage credentials and inspect online clients in **MQTT Access**. See [MQTT device management](doc/mqtt-mcp.md).

## Run an app

[Native Hello](runtime/native-app-examples/hello/) works without a controller or data grants. If you installed Edge without cloning the repository, [download the source ZIP](https://github.com/FREEZONEX/Tier0-Edge/archive/refs/heads/main.zip) and extract it first. From the repository root, run this command to put the four files at the root of `hello.zip`.

```bash
(cd runtime/native-app-examples/hello && zip -q ../../../hello.zip meta.json package.json server.mjs index.html)
```

On Windows, use PowerShell 7 to package [all three examples](runtime/native-app-examples/). You’ll find `hello.zip` in the new `app-examples` directory.

```powershell
./scripts/deploy/package-native-app-examples.ps1 -OutputDirectory ./app-examples
```

Choose **App → More → Import App**, select `hello.zip`, and review access before importing. Open **Native Hello** in **Launchpad**. The page receives a new timestamp from the app every second. Apps share Edge's web port at `/apps/<appId>/`.

> [!WARNING]
> Install only trusted ZIPs. Build scripts and apps run with the OS permissions of the Edge service account. Apps without role restrictions are available to all active workspace members. Restricted apps require a matching role, including for platform administrators.

<details>
<summary>App permissions, offline installation, and Cloud App upgrades</summary>

- Platform roles control who can manage apps. Assign app roles from `roles.json` to users or groups. Review the app's Collection grants separately. The app enforces its own business actions.
- Source packages may download dependencies. For offline installs, include production dependencies in a prebuilt ZIP compatible with the target OS, CPU, and Node.js runtime.
- To update a Cloud App, import a new ZIP from the same source. Restore the original app first if it is in the recycle bin. Review which Collections Edge will create, reuse, update, or retain. Refresh the page and preview again if the schema or grants change.
- Packages with `tier0-collections/manifest.json` can create app-owned Collections and add compatible fields and indexes. Review conflicts such as narrower field types or shorter retention periods separately.
- Only new Collections receive initial records. Existing records, local edits, deletions, and revoked grants are preserved. Removing a Collection from a package keeps its local data and existing grants.
- On `main`, Edge tries to restore previous definitions and grants if an upgrade fails. New expiration tasks wait for a healthy, committed release. Review the installation log and index status before retrying.

</details>

## Connect an AI client

Set the client's Streamable HTTP endpoint to `http://127.0.0.1:18080/mcp`, adjusting the port to match your instance. To connect Codex on the same computer, run this command.

```bash
codex mcp add tier0-uns --url http://127.0.0.1:18080/mcp
```

Confirm the client and permissions in the browser. Even if the desktop signs you in automatically, you must approve the OAuth request. For this example, select **Read only** and leave local app deployment unchecked. Confirm that data access (`uns.read`) and Source status (`uns.source`) are included.

> In the `Pumps` Collection, show the last three values and timestamps for `pump01_temp` in °C. Check the Source status. Leave the configuration unchanged.

To deploy apps locally or remotely, sign in as an administrator through OAuth and request `uns.read`, `uns.app.manage`, and `uns.app.deploy`. Importing or assigning app roles also requires `uns.app.roles`. Use the configured HTTPS endpoint without downgrading. For HTTP on an isolated trusted network, explicitly set an HTTP `MCP_PUBLIC_URL`. Only grant deployment access to trusted clients. They can run code with the Edge service account's permissions.

Only workspace administrators can authorize MCP deployment. This grants the client access to manage **all local apps on the instance**, including those installed through the UI or under an earlier authorization. If the new ZIP or the installed version declares kiosk views, use the **App** page to review and approve the installation or update. Both `app_preview` and `app_import` reject these packages, even when the update removes `kiosk.json`.

[OAuth setup](backend/internal/domain/mcpserver/documents/connect.en-US.md) · [MCP app deployment](doc/local-app-mcp.md) · [OpenAPI v2](backend/internal/domain/mcpserver/documents/clients.en-US.md)

## Upgrades and remote access

- **Edge 2.0** — Back up the old instance and use separate installation and data directories for the new version. Migrate and verify the UNS tree, flows, and history separately. The [2.0 branch](https://github.com/FREEZONEX/Tier0-Edge/tree/edge2.0) documents the legacy stack.
- **Docker 3.0.1** — Keep the old image, volume, and backup. Mounting the old volume directly in 3.0.2 triggers `UPGRADE_APPROVAL_REQUIRED`. Read the [upgrade notes](deploy/docker/README.md#持久化与升级) first.
- **Fleet** — Edge can join a Fleet as a node. Verify the site and token before connecting. The [default site](deploy/docker/README.md#授权和切换站点) is `aws-prod` (<https://studio.tier0.app>). Remote control and metadata writes are enabled by default. Saving the connection also enables SSH authorization. Requests still require permission checks. See the [Fleet connection guide](backend/internal/fleetlink/README.md).

Edge includes the node client. Fleet center administration, enterprise projects, and container app deployment are outside this edition.

## Build from source

Use Git, Go 1.26.x, Node.js 22.20 or later, and pnpm 10.13.1. Run the commands in Bash from the repository root. Keep the Git checkout so the packager can record the commit. The backend uses local modules from `third_party` alongside public Go dependencies.

```bash
export GOTOOLCHAIN=go1.26.12
(cd frontend && pnpm install --frozen-lockfile --ignore-scripts && pnpm build:web)
(cd backend && go build -mod=readonly -tags ts_omit_useproxy ./...)
```

<details>
<summary>Run the backend separately</summary>

Use independent, private values for `JWT_SECRET` and `ADMIN_INITIAL_PASSWORD`. For a manually configured MQTT service, also supply `MQTT_BACKEND_PASSWORD`, `EMQX_API_KEY`, and `EMQX_API_SECRET`. Native and Docker installations configure these automatically.

Set `TIER0_RUNTIME_MODE=native`, `APP_RUNTIME_ROOT` to an absolute, writable, persistent path, and `APP_NODE_BINARY` to the absolute path of Node.js. Generate an independent `APP_CREDENTIAL_KEY` with `openssl rand -hex 32`. Back it up and keep it unchanged across restarts and upgrades. Keep secrets out of Git.

For source apps, point `APP_NPM_CLI` and `APP_PNPM_CLI` at `npm-cli.js` and `pnpm.cjs`. Set `APP_GATEWAY_ACCESS_MODE=path` to share the web port.

</details>

<details>
<summary>Build native installers for Linux, Windows, and macOS</summary>

Build the web app first. Keep each platform and CPU cache separate and use a new output directory for each build. Installers include Node.js, npm, and pnpm. Use `--pnpm <directory>` to supply an unpacked pnpm 10.13.1 package, including when cross-compiling for Windows.

Inspect the five build plans below. The default site is `aws-prod`. Pass `--site-profile ali-prod` to target the Alibaba Cloud production site.

```bash
WORK=$(mktemp -d)
for platform in linux/amd64 linux/arm64 windows/amd64 darwin/arm64 darwin/amd64; do
  node scripts/deploy/package.mjs --edition edge --deployment native --platform "$platform" --plan
done
```

### Linux AMD64 and ARM64

Use an Ubuntu 24.04 host matching the target architecture. Check `bash scripts/deploy/fetch-linux-native.sh --help` for PostgreSQL and TimescaleDB build dependencies. Set `arch=arm64` on ARM64.

```bash
arch=amd64
bash scripts/deploy/fetch-linux-native.sh "$WORK/linux-cache" "$arch"
bash scripts/deploy/build-linux-native-binaries.sh "$arch" "$WORK/bin"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform "linux/$arch" --cache "$WORK/linux-cache" --binaries "$WORK/bin" --output "$WORK/linux"
bash "$WORK/linux/Tier0-Edge-linux-$arch.run" --check
```

The binary build produces the backend, Stream executor, Source runtime, Fleet agent, and launcher. Omit the binary build step and `--binaries` to let the packager compile them. When precompiling for another site, set `TIER0_NATIVE_SITE_PROFILE` to the same site profile first.

### Windows x64

Install PowerShell 7, 7-Zip, and MinGW-w64 with `windres`. Native Windows builds require Microsoft Defender real-time protection. Linux x64 cross-builds also require Wine x64. Set `TIER0_WINDOWS_WINE` if necessary.

```bash
(cd runtime/mqtt-native && npm ci --omit=dev --bin-links=false)
pwsh -NoProfile -File scripts/deploy/fetch-windows-native.ps1 -CacheRoot "$WORK/win-cache"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform windows/amd64 --cache "$WORK/win-cache" --output "$WORK/windows"
```

Windows builds write to `release/`. Cross-builds write to `candidate/`. On Windows, scan both the payload and the cross-built installer with `scripts/deploy/test-windows-native-defender.ps1 -ScanPath`, then verify installation and startup.

### macOS Apple silicon and Intel

Install the Xcode toolchain and Python 3. Use `arm64` for Apple silicon and `amd64` for Intel.

```bash
arch=arm64
bash scripts/deploy/fetch-macos-native.sh "$WORK/mac-cache"
node scripts/deploy/package.mjs --edition edge --deployment native \
  --platform "darwin/$arch" --cache "$WORK/mac-cache" --output "$WORK/mac"
```

On Linux x64, install 7-Zip, `rcodesign`, Swift and Clang cross-compilers, and a macOS SDK. Configure `TIER0_MACOS_SWIFTC` and `TIER0_MACOS_CLANG` or set `TIER0_MACOS_SDK`, `TIER0_MACOS_SWIFT_ROOT`, `TIER0_MACOS_SWIFT_RESOURCE`, and `TIER0_MACOS_LD64`. Replace the cache download step above with the command for your target.

```bash
# Apple silicon uses the reference DMG checksum pinned in the script.
bash scripts/deploy/prepare-macos-cross-cache.sh "$WORK/mac-cache"

# For Intel, first set TIER0_MACOS_REFERENCE_SHA256 to the trusted reference DMG digest.
# bash scripts/deploy/prepare-macos-cross-cache.sh "$WORK/mac-cache" /path/to/Tier0-Edge-v3.0.0-macOS-amd64.dmg amd64
```

The cross-build reuses PostgreSQL, TimescaleDB, and Finder assets from the reference DMG and compiles Edge from your checkout. Copy the DMG and `SHA256SUMS` to a matching Mac. Run `bash scripts/deploy/verify-macos-cross-dmg.sh DMG` before distribution. The publisher handles signing and notarization.

</details>

## Support and license

- [Report a bug or request a feature](https://github.com/FREEZONEX/Tier0-Edge/issues). Include the Edge version, OS, and steps to reproduce. Remove credentials from logs.
- [Report a security issue](SECURITY.md) · [Contributing guide](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)
- [Native uninstall and data retention](doc/native-uninstall.md) · [Windows networking](doc/windows-native-network.md)

## Contributors

Thanks to the [Tier0 Edge contributors](https://github.com/FREEZONEX/Tier0-Edge/graphs/contributors), including the team credited in the 2.0 release.

**Wenhao Yu**, **Liebo**, **Weipeng Dong**, **Kangxi**, **Lifang Sun**, **Minghe Zhuang**, **Wangji Xin**, **Fayue Zheng & Yue Yang**, **Yanqiu Liu**, **Dongdong An**, **Jianan Zhu**
