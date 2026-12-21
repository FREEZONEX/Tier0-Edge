Tier0 Edge · macOS

Use the ARM64 package on Apple Silicon and the x64 (amd64) package on Intel.

Install or upgrade

Open the disk image and double-click Install. Tier0 Edge opens when setup finishes.
If Edge is running, setup stops its services before replacing the app. Upgrades
keep your data, accounts, settings, apps, and Fleet device identity.
All dependencies are bundled. Edge requires no Docker, VM, Homebrew, or license
activation.

The default data folder is ~/Library/Application Support/Tier0 Edge/. Edge
continues using any data folder you previously selected. The app bundle and
the data folder are separate.

Open Tier0 Edge

Choose Open platform from the Tier0 menu bar to sign in locally without a password.
First-time setup offers cloud authorization after local services are ready.
For browser or LAN login, find the address in state/LOGIN.txt in the data folder.
Fresh installations use tier0 for both the administrator username and password.
Anyone who can reach the login page can sign in with these public defaults until
you change the password. Use only on a trusted network. Choose Settings > Set or
reset access password from the local menu to set a new password without the old one.
Existing network settings are kept during an upgrade.

Edge includes Node.js, npm and pnpm. Install trusted Node.js source ZIPs or
compatible prebuilt ZIPs from the App page. Open authorized apps in Launchpad.
Apps run under your user account. Upgrades preserve installed app data.

Backups and recovery

An upgrade requires free space for a copy of your persistent data plus 512 MiB.
The upgrade stores a cold backup in backups/ before migrating the database.
If it is interrupted, inspect logs/launcher.log, state/startup-progress.json,
and state/upgrade-pending.json. A complete backup has a backup.json file.
Use Restore upgrade backup from the menu when available. Restore to a separate
folder and open it with the app version that matches the backup. Keep the failed
data folder for diagnosis. Use a compatible backup for a downgrade.

Uninstall

Choose Quit from the Tier0 menu and wait for its menu-bar icon to disappear.
Move Tier0 Edge.app from Applications to the Trash. Your databases, accounts,
apps, configuration, backups, and Fleet identity stay in your data folder.
Reinstall with a compatible version to use the same data.
To find a custom data folder, run defaults read cn.tier0.edge.native dataDirectory.
Manage the cloud node separately in Fleet.

This build targets macOS 13 and later. It uses ad-hoc signing and is not
notarized. If macOS blocks it, verify the download's source and SHA-256 before
using Privacy & Security in System Settings to allow it.
