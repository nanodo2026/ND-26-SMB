# ND-26 SMB — Release history

## Open-source release (2026-12-16)

ND-26 SMB gets its own public repository: `nanodo2026/ND-26-SMB`.
Previously the release lived in the private `nanodo2026/nanodo-muse`
repository under `nd-26-smb/`.

What this release contains:

- **Firmware source** (`firmware/`): the Dec 13 reconnect-fix tree
  (`nd-26-smb-reconnectfix-20261213`, md5
  `cf1717bc22236633861fe402153f6830`), with one open-source cleanup:
  the signaling key is no longer compiled in. It is read from
  `signalingKey` in `/usr/local/bin/conf.yaml`, the firmware exits if
  the field is missing, and the startup log no longer prints the whole
  configuration. The cleaned tree was build-verified for ARMv7
  (14,498,095 bytes). Boards still running the older binary are
  unaffected; before deploying a build from this source, add
  `signalingKey` to the board's `conf.yaml`.
- **Web page** (`web/nd-26-smb.html`): web v9 with personal test
  defaults removed. Device ID, PC address, Windows username and share
  name are now fields the user fills in; the page remembers them (and
  the Device ID) on the user's phone.
- **Examples**: `firmware/conf.example.yaml`,
  `firmware/mqtt.example.json`.

Known limits, unchanged:

- Software reboot does not work on this hardware (kernel PSCI reset is
  unsupported). Power-cycle the unit to restart it.
- Downloads are held in browser memory as a blob; very large files may
  need a streaming save in a later version.
- One SMB session at a time; a download interrupted by a disconnect
  must be tapped again.

## Reconnect fix (2026-12-13)

Root cause of the SMB unit going offline while MQTT stayed up: after a
peer-left event, signaling reconnected successfully, but the
`disconnectHandled` flag was only reset on ICE connect. With no web app
connecting, the flag stayed set, so the next signaling drop was ignored
and no reconnect ever ran.

Fix: reset `disconnectHandled = false` when a signaling reconnect
succeeds. Build `nd-26-smb-reconnectfix-20261213` (md5
`cf1717bc22236633861fe402153f6830`), verified live: signaling and MQTT
both re-established.

## Reconnect loop + OFFLINE display (2026-12-11)

- Signaling reconnect now loops forever with backoff
  2/5/10/20/30 s (capped at 30 s), waiting for network on each attempt;
  a boot-time signaling failure also starts the loop. Verified live by
  disconnecting Wi-Fi: the program stayed alive and both MQTT and
  signaling reconnected on their own.
- The OLED shows `OFFLINE` when the network is gone.
- The blue LED flashes every 200 ms whenever the program is alive; it
  is a program-alive indicator, not a network indicator. The OLED
  freezes on its last frame when the program stops, so screen text
  alone does not prove the program is alive.

## First release (2026-12-09)

- SMB-only firmware: the video behind the old Mode A is removed; the
  OLED mode label is `SMB`. Data-channel messages go through a small
  handler that only accepts SMB and file-download commands.
- Web v9: folder view like a phone file app — big file tiles, tap a
  file to download, tap a folder to open. Auto-reconnect returns to the
  same folder.
- End-to-end verified on the second unit (`18561c0f0143c`): SMB login,
  folder browsing and real file download over WebRTC.
- Base firmware md5 `46552203801756443a56ce66213e90e0`, 14,495,973
  bytes, ARM 32-bit static ELF.

## Build

```sh
cd firmware
GOTOOLCHAIN=local GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -trimpath -o nd-26-smb .
```

Install: SCP the binary to `/usr/bin/nd-v26bx` on the nanodo, then
power-cycle. Copying a ~15 MB binary over the device SSH helper can
truncate; copy in chunks and verify md5 on the board.
