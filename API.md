# VLX ChatBridge API & Command Reference

> **Part of the VLX Stream Flow ecosystem — Control & Engagement tier.**

VLX ChatBridge translates platform events (Twitch, YouTube chat/events, Discord slash commands) into real-time actions. It allows you to dynamically build commands by placing `.json` files in `static/chat/`. This document explains how to construct these commands and interact with the ecosystem APIs.

---

## 1. File-based Command System

To add a command, drop a `.json` or media file inside one of the permission folders under `static/chat/`:
- `static/chat/owner/<name>.json` (or `owner_<name>.json`) — Broadcaster-only command (executable via chat, Discord `/run`, or the Web GUI).
- `static/chat/vips/<name>.json` — VIP / Moderator command.
- `static/chat/subscribers/<name>.json` — Subscriber-only command.
- `static/chat/everyone/<name>.json` — Available to everyone.

> **Discord & Web GUI Execution:** All commands can be inspected, hot-reloaded, and executed directly from the **Commands & Actions** tab in the ChatBridge Web GUI (`VLX_ChatBridge_frontend`), and `owner` commands are executable via the `/run <command>` slash command in Discord.

### Command Structure (`multi_action`)
A standard API command uses `multi_action` structure to issue one or more actions sequentially or in parallel.

```json
{
  "description": "Switch to Camera 1 via VisionBridge and Start FrameFlow transmission",
  "auto_delete": true,
  "actions": [
    { ... action 1 ... },
    { ... action 2 ... }
  ]
}
```

- `description`: (Optional) Appears in the `!commands` and `/commands` lists.
- `auto_delete`: (Optional) If `true`, ChatBridge will automatically delete the user's triggering chat message using the Twitch API (stealth execution).
- `actions`: An array of action objects. The key field in an action is `"transport"`, which can be `"ipc"` (VisionBridge) or `"webhook"` (FrameFlow/External APIs).

---

## 2. Controlling VisionBridge (IPC Transport)

ChatBridge controls the video compositor (VisionBridge) over a fast, zero-latency Unix socket. Actions using `"transport": "ipc"` are sent directly to VisionBridge.

### Switching Cameras / Scenes
To change the active layout (e.g., switching from Camera 1 to Camera 2), use the `apply_template` action. This instructs VisionBridge to hot-reload the specified Z-order layout file (which must exist in VisionBridge's configuration folder).

```json
{
  "transport": "ipc",
  "action": "apply_template",
  "payload": {
    "text": "camera1_layout.yaml"
  }
}
```

### Enabling / Disabling the Stream Output
To completely kill or start the broadcast out of VisionBridge (terminates/starts GStreamer).

```json
{
  "transport": "ipc",
  "action": "set_input_state",
  "target": "stream",
  "payload": {
    "enabled": true
  }
}
```

### Toggling Overlays
You can enable or disable a specific Z-layer overlay (where `layer2` corresponds to `z2` in VisionBridge's configuration). Optionally set a new path/URL — for example, a **VLX PathFlow** Telemetry HUD (`/overlay/hud`) or Live Map (`/overlay/map`) overlay on port `8010`:

```json
{
  "transport": "ipc",
  "action": "set_input_state",
  "target": "overlay@layer2",
  "payload": {
    "enabled": true,
    "text": "http://127.0.0.1:8010/<path_prefix>/overlay/hud?device=backpack-01&speed=1&alt=1&pos=1"
  }
}
```

### Changing Volume
Adjust the volume of a specific layer in real time (0-100).

```json
{
  "transport": "ipc",
  "action": "set_input_state",
  "target": "volume@layer3",
  "payload": {
    "text": "75"
  }
}
```

### Switching MediaMTX Egress Live / Offline (`set_egress_state`)
Toggle a named restream target configured under `egress.targets` in `visionbridge.settings` (e.g. `twitch` or `youtube`) live via VisionBridge's MediaMTX v3 REST client — zero service restarts, zero Apache CGI, zero `sudo`:

```json
{
  "auto_delete": true,
  "description": "Go LIVE on Twitch via VisionBridge egress control",
  "actions": [
    {
      "transport": "ipc",
      "action": "set_egress_state",
      "target": "twitch",
      "payload": {
        "enabled": true
      }
    }
  ]
}
```

*(For an emergency clean restart of VisionBridge or ChatBridge without `sudo`/CGI, send an authenticated `POST` webhook to `http://127.0.0.1:8770/api/shutdown` or `http://127.0.0.1:8760/api/shutdown`; systemd's `Restart=always` brings the daemon back automatically in 3 s.)*

---

## 3. Controlling FrameFlow (Webhook Transport)

To control the remote field unit (SBC backpacks) running VLX FrameFlow, you use HTTP Webhooks. FrameFlow runs a relay server on the VPS (default `127.0.0.1:9090`) that forwards requests safely through the MLVPN tunnel to the SBC.

Use `"transport": "webhook"`.

### Starting the Field Camera
```json
{
  "transport": "webhook",
  "method": "POST",
  "url": "http://127.0.0.1:9090/api/v1/relay/cameraman/start",
  "payload": {
    "device": "V1A1"
  }
}
```

### General Webhook Action Format
```json
{
  "transport": "webhook",
  "method": "POST",
  "url": "http://127.0.0.1:9090/api/v1/relay/<module>/<action>",
  "headers": {
    "Optional-Header": "Value"
  },
  "payload": {
    "key": "value"
  }
}
```

*(For a full list of FrameFlow endpoints, refer to the FrameFlow API documentation).*

---

## 4. Controlling PathFlow (Webhook Transport)

ChatBridge can also control **VLX PathFlow** via authenticated HTTP webhooks to its local Control API (`127.0.0.1:8780`, HTTP Basic Auth). This lets you bind chat/Discord/GUI commands to emergency stealth or modular overlay toggles — and even combine them with VisionBridge IPC calls inside a single `multi_action` file.

### Emergency Global Stealth Blackout
```json
{
  "description": "Enable global GPS stealth blackout across all PathFlow overlays",
  "auto_delete": true,
  "actions": [
    {
      "transport": "webhook",
      "method": "POST",
      "url": "http://127.0.0.1:8780/api/stealth/global",
      "headers": {
        "Authorization": "Basic <base64(user:pass)>"
      },
      "payload": {
        "enabled": true
      }
    }
  ]
}
```

### Toggling PathFlow HUD / Map Overlay Modules
```json
{
  "transport": "webhook",
  "method": "POST",
  "url": "http://127.0.0.1:8780/api/modules",
  "headers": {
    "Authorization": "Basic <base64(user:pass)>"
  },
  "payload": {
    "hud_overlay_enabled": true,
    "map_overlay_enabled": false
  }
}
```

*(For the full PathFlow Control API reference, see `VLX_PathFlow/API.md`.)*

---

## 5. Media Commands (Audio / Video)

If you just want an alert (sound or video) to play on stream and in Discord when someone types a command, you don't need `multi_action`. Just place the media file (`.mp3`, `.wav`, `.mp4`, `.webm`) in `static/chat/`. 

To configure permissions, place the file in `static/chat/owner/` (or prefix it: `owner_fart.mp3`). When the owner types `!fart` (or runs `/run fart` in Discord or clicks **Run** in the Web GUI), the media will play. No `.json` file is required for simple media alerts.

---

## 6. Control API REST Surface (`127.0.0.1:8760`)

The always-on Control API (used by `VLX_ChatBridge_frontend`) exposes the following authenticated endpoints:

| Method & Path | Purpose |
| :--- | :--- |
| `GET /health` | Unauthenticated health check (`{"status":"ok"}`). |
| `GET /api/status` | Returns top-level module states, all 23 feature flags, and current audio volumes (`overlay.alerts.volume`, `overlay.chat.volume`, `overlay.scenes.volume`, `streaming.volume`). |
| `POST /api/module` | Enable/disable a top-level module live and persist to `chatbridge.settings` (`{"name":"ChatFlow","enabled":true}`). |
| `POST /api/feature` | Toggle a submodule/feature flag live in memory and persist to `chatbridge.settings` (`{"key":"overlay.alerts.discord","enabled":true}`). |
| `POST /api/volume` | Adjust an overlay or SRT mixer volume (`0..100`) live in memory and persist to `chatbridge.settings` (`{"key":"streaming.volume","value":80}`). |
| `POST /api/alert` | Trigger a test alert (audio + HTML overlay). |
| `GET /api/commands` | List all scanned commands from `static/chat/{everyone,subscribers,vips,owner}`. |
| `POST /api/commands/run` | Execute a command by name (`{"name":"!cam1"}`), dispatching IPC, webhooks, or audio/video alerts. |
| `POST /api/commands/reload` | Hot-reload `static/chat/` into active Twitch and YouTube clients without restarting `ChatFlow`. |
| `POST /api/shutdown` | Trigger graceful service shutdown (relaunched by systemd). |

---

<sub>VLX ChatBridge is part of the **VLX Stream Flow** ecosystem · [FrameFlow](https://github.com/viruslox/VLX_FrameFlow) · [PathFlow](https://github.com/viruslox/VLX_PathFlow) · [VisionBridge](https://github.com/viruslox/VLX_VisionBridge) · [ChatBridge](https://github.com/viruslox/VLX_ChatBridge)</sub>
