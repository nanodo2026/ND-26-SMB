# ND-26 SMB — your PC shared folder, from anywhere

ND-26 SMB turns a [nanodo](https://nanodo.ai) into a tiny bridge to a Windows
shared folder. Share a folder on your PC, open one web page on your phone,
and browse and download your files over the internet.

**No software to install on the PC. No cable between the nanodo and the PC.
Read-only — the nanodo can never change or delete your files.**

This is a direct-use product: open the page, fill in your details once, and
your files are there. No account with us, no app to learn.

## How it works

1. The nanodo joins your home Wi-Fi (or Ethernet) and connects to the
   signaling service.
2. Your phone opens the web page and connects to the nanodo over WebRTC
   (data channel only — there is no video in this product).
3. You enter your PC's address, the shared folder name, and your Windows
   username and password. The nanodo signs in to your PC over SMB on your
   home network and lists the folder.
4. Tap a file to download it. Files travel PC → nanodo → your phone over
   the WebRTC data channel.

Your Windows password is sent over the encrypted WebRTC channel and kept in
the nanodo's memory for the session only. It is cleared when you disconnect.
The web page can remember your PC details on your phone so you fill them in
only once.

## What you need

- A nanodo running the ND-26 SMB firmware (this repository).
- A Windows PC on the same home network, with a folder shared
  (right-click the folder → *Give access to* → share it).
- A phone or computer with a web browser.

## Quick start

1. Power on the nanodo. Read its **Device ID** from the OLED screen.
2. Open the web page (`web/nd-26-smb.html`, served next to `ayame.js` from
   the signaling host, or your own copy).
3. Enter the Device ID and tap **Connect**. The blue LED flashing means the
   nanodo program is alive; the OLED shows `SMB` and the connection state.
4. Enter your PC address, Windows username, the shared folder name, and
   your Windows password. Tap **Show my files**.
5. Tap folders to open them, tap a file to download it.

If the page says the nanodo is offline, check the blue LED first, then the
OLED: `OFFLINE` means the nanodo lost its network connection. The firmware
reconnects on its own when the network returns.

## Repository layout

| Path | What it is |
|---|---|
| `firmware/` | ND-26 SMB firmware source (Go, ARM). SMB-only: no video, no camera. |
| `web/nd-26-smb.html` | The web page (v9, open-source edition). Needs `./ayame.js` next to it. |
| `docs/RELEASE.md` | Release history and build notes. |
| `firmware/conf.example.yaml` | Example device configuration. |
| `firmware/mqtt.example.json` | Example MQTT telemetry configuration (optional). |

## Building the firmware

Go 1.22+, cross-compiled for the nanodo's ARMv7 SoC:

```sh
cd firmware
GOTOOLCHAIN=local GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0 \
  go build -trimpath -o nd-26-smb .
```

On Windows, `firmware/build-smb-test.ps1` runs the same build in PowerShell.

Install by copying the binary to `/usr/bin/nd-v26bx` on the nanodo (SCP),
then power-cycle the unit. Software reboot is not supported on this
hardware — always power-cycle.

### Configuration

The firmware reads `/usr/local/bin/conf.yaml`. Copy
`firmware/conf.example.yaml` and fill in your own values. The
`signalingKey` field is required; the firmware exits if it is missing.
Keep your real key out of version control.

MQTT telemetry is optional and off unless `/usr/local/bin/mqtt.json`
exists (see `firmware/mqtt.example.json`). The MQTT password is read from
a separate owner-only password file, never from the JSON itself.

## Safety properties

- **Read-only by design.** There is no upload or write path in the firmware
  or the web page.
- **One shared folder.** Access is confined to the folder you share; paths
  that escape the share are rejected.
- **Private addresses only.** The nanodo only dials private / link-local
  PC addresses on port 445.
- **Session-only password.** Your Windows password lives in nanodo memory
  for the session and is cleared on disconnect.

## Related projects

- [MNV — Muse Nanodo Video](https://github.com/nanodo2026/MNV): nanodo as
  eyes for your Muse. A different product for a different job; ND-26 SMB
  needs no AI and no Muse.

## License

Apache-2.0. See `LICENSE`.

---

## 中文简介

ND-26 SMB 让 nanodo 成为通往 Windows 共享文件夹的小桥：在电脑上共享一个
文件夹，在手机上打开一个网页，就能通过互联网浏览和下载里面的文件。

**电脑上不用装任何软件，nanodo 和电脑之间不用接线。只读——nanodo 永远
不能修改或删除你的文件。**

使用方法：给 nanodo 上电，从 OLED 屏幕读出 Device ID；在网页里填入
Device ID 连接 nanodo，再填电脑地址、Windows 用户名、共享文件夹名和
密码，即可看到文件，点按下载。密码只保存在 nanodo 内存中，会话结束即
清除；网页可以在手机上记住你的填写，下次不用再输。

固件源码在 `firmware/`，网页在 `web/nd-26-smb.html`，发布记录见
`docs/RELEASE.md`。构建与配置说明见上文英文部分。
