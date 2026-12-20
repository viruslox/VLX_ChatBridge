# VLX ChatBridge

> **Part of the [VLX Stream Flow](#the-vlx-stream-flow-ecosystem) ecosystem — the Control & Engagement tier.**
> A unified, self-hosted Go backend that fuses Twitch/YouTube events, a bi-directional Discord audio gateway, and overlay management — and acts as the ecosystem's command router.

VLX ChatBridge integrates streaming-platform events (Twitch, YouTube) with a Discord audio gateway and an overlay system. It is a merge of **VLX_ChatFlow** (OBS alert overlays) and **VLX_AudioBridge** (Discord-to-SRT audio gateway).

> **NOTE:** The idea, logic, architecture, review, and validation were created by VirusLox, with code generation assisted by AI.

For the full system design, see **[ARCHITECTURE.md](ARCHITECTURE.md)**.

---

## The VLX Stream Flow ecosystem

VLX ChatBridge is one of four cooperating services in the **VLX Stream Flow** ecosystem — an end-to-end, self-hosted stack for IRL and studio broadcasting that runs from the field camera and GPS tracker all the way to the streaming platform.

| Project | Tier | Responsibility | |
| :--- | :--- | :--- | :--- |
| **[VLX FrameFlow](https://github.com/viruslox/VLX_FrameFlow)** | Edge & Transport | Bonded uplink (MLVPN + MPTCP), RK3588 SBC multi-camera SRT encode, local `gpsd` + OsmAnd telemetry sender, VPS relay | |
| **[VLX PathFlow](https://github.com/viruslox/VLX_PathFlow)** | Geospatial & Telemetry | OsmAnd/Traccar HTTP ingest, fleet & external trackers, teams, server-side exclusion zones, private ops map, modular HUD & map overlays | |
| **[VLX VisionBridge](https://github.com/viruslox/VLX_VisionBridge)** | Composition | Headless Chromium-DOM scene compositor + GStreamer capture → MediaMTX restream | |
| **[VLX ChatBridge](https://github.com/viruslox/VLX_ChatBridge)** | Control & Engagement | Twitch/YouTube events, Discord audio gateway, chat/alert overlays, and the ecosystem command router | **← this repository** |

```mermaid
%%{init: {'theme':'base','themeVariables':{'fontFamily':'ui-monospace, monospace'}}}%%
flowchart LR
    classDef ff  fill:#1f6f5c,stroke:#0b3b30,color:#fff;
    classDef pf  fill:#c2410c,stroke:#7c2d12,color:#fff;
    classDef vb  fill:#3b5bdb,stroke:#1e3a8a,color:#fff;
    classDef cb  fill:#7048e8,stroke:#3b2a86,color:#fff;
    classDef mtx fill:#b08900,stroke:#6b5300,color:#fff;
    classDef ext fill:#495057,stroke:#212529,color:#fff;

    subgraph EDGE["FIELD UNITS & TRACKERS"]
        FFC["FrameFlow Client (Fleet)<br/>cameraman · FFmpeg · gpsd"]:::ff
        EXT["External Trackers (Send-Only)<br/>Android / iOS · OsmAnd / Traccar"]:::ext
    end
    subgraph VPS["REFERENCE VPS · relay + geo + control + composite"]
        FFS["FrameFlow Server<br/>relay · firewall · peers.yaml"]:::ff
        RMTX(("MediaMTX ingest<br/>zero-drop fallback")):::mtx
        PF["PathFlow<br/>OsmAnd ingest · privacy zones<br/>teams · HUD & map overlays"]:::pf
        CB["ChatBridge<br/>events · audio · chat overlays · router"]:::cb
        VB["VisionBridge<br/>Chromium DOM · GStreamer"]:::vb
        VMTX(("MediaMTX egress<br/>RTMPS / TLS")):::mtx
    end
    subgraph PLAT["PLATFORMS"]
        TW["Twitch / YouTube"]:::ext
        DC["Discord"]:::ext
    end

    FFC  -- "SRT · bonded (MLVPN)" --> RMTX
    FFC  -- "OsmAnd HTTP (MLVPN :8010)" --> PF
    EXT  -- "OsmAnd HTTP (HTTPS + token)" --> PF
    FFC  -. "MLVPN tunnel 10.1.10.x" .- FFS
    FFS  -. "peers.yaml (fleet sync)" .- PF
    CB   -- "HTTP relay /api/v1/relay/*" --> FFS
    CB   -- "HTTP Control API :8780" --> PF
    PF   -- "HUD & Map overlays → Z-layer" --> VB
    RMTX -- "WebRTC/WHEP → Z-layer" --> VB
    CB   -- "IPC /opt/sockets/vlx_control.sock" --> VB
    VB   -- "RTMP 127.0.0.1:1999/streamout" --> VMTX
    VMTX -- "RTMPS" --> TW
    CB   -- "EventSub · Helix · API" --> TW
    CB   <-- "voice + chat" --> DC
```

**ChatBridge's role in the ecosystem:** ChatBridge is the control and engagement plane. It ingests platform events and chat commands and routes them outward: **IPC (Unix socket)** to VisionBridge for zero-latency scene control, **HTTP relay calls** to FrameFlow for IRL backpack control, and **authenticated webhooks** to PathFlow (`:8780`) for emergency stealth or geospatial overlay toggles. *(GPS telemetry ingestion and live HUD/map overlays are handled by **[VLX PathFlow](https://github.com/viruslox/VLX_PathFlow)**.)* The canonical inter-service contracts are specified in **[ARCHITECTURE.md → VLX Stream Flow contracts](ARCHITECTURE.md#vlx-stream-flow-contracts)**.

---

## Unified architecture

ChatBridge runs as a single binary with **six** independently configurable, hot-swappable modules over a shared core:

1. **ChatFlow** — Twitch EventSub webhooks + YouTube polling; visual alerts, chat media commands, emote-wall physics; cross-platform Discord go-live announcer.
2. **AudioBridge** — joins Discord voice channels, captures incoming audio, mixes it with internal ChatFlow audio, and pipes the resulting PCM.
3. **Server** — HTTP/WebSocket server for OBS/VisionBridge Browser Sources; hosts HTML overlays and Twitch EventSub webhooks.
4. **Streaming** — SRT egress of mixed audio via FFmpeg.
5. **AudioSource** — ingests external audio feeds (e.g. internet radio) via FFmpeg into the internal mixer.
6. **Connector** — local IPC (Unix domain socket) that streams JSON control events to **VLX VisionBridge**.

All six modules can be toggled on the fly via the `modules` block, so the server can act as an alert system, an audio bridge, an SRT streamer, an IPC connector, or any combination.

---

## Features

### ChatFlow
- **Twitch:** EventSub webhooks (follows, subs, raids) + IRC bot with role-based `!commands`.
- **First-Chatter Float:** floats a user's name across the screen the first time they chat in a live session, colored to match their Twitch name.
- **YouTube:** live polling for Super Chats, Stickers, Memberships.
- **Overlays:** Alerts, Chat Media, Emote Wall, and Scenes.
- **Smart rate limiting & persistence:** token buckets for API quotas; SQLite for state/tokens.
- **Dynamic command generation:** drop files into permission folders (`everyone`, `subscribers`, `vips`, `owner`); files in `owner/` (or with the `owner_` prefix) enforce broadcaster-only access.
- **Ecosystem command routing:** chat commands route via **IPC** to VisionBridge (scene control), via **HTTP relay** to FrameFlow (backpack control), and via **HTTP webhooks** to PathFlow (stealth kill-switch & overlay toggles), and can also be triggered with one click from the Web GUI's **Commands & Actions** tab.

### Advanced audio engine
Direct internal audio decoding, dynamic equal-power volume balancing, envelope-based noise gating, a zero-latency feed-forward compressor, and soft-clip peak limiting.

### AudioBridge
Discord ingress/egress (Opus capture, `libdave`/`godave` E2EE support), soft-clipping PCM mixer, SRT streaming via FFmpeg, and direct injection of `.mp3`/`.wav` chat-command media into Discord and the SRT stream.

---

## Project structure

```text
VLX_ChatBridge/
├── cmd/
│   ├── chatbridge/main.go        # Entry point. Initializes core and starts modules.
│   └── frontend/main.go          # Standalone Svelte GUI reverse proxy.
├── internal/
│   ├── core/                     # Shared components (config, logger, db, audio, module manager, events)
│   └── modules/
│       ├── chatflow/             # Twitch, YouTube, WebSockets, overlays, command routing
│       ├── audiobridge/          # Discord bot + voice
│       ├── server/               # HTTP webserver, static overlays, reverse-proxy mapping
│       ├── streaming/            # SRT output mixing via FFmpeg
│       ├── audiosource/          # External audio ingest
│       └── connector/            # Local IPC to VisionBridge
├── static/                       # Frontend overlays (HTML/JS/CSS) + chat/ command assets
└── config/                       # Configuration templates
```

---

## System requirements
- **OS:** Linux (tested on Debian).
- **Build & runtime dependencies:** Go 1.24+, SQLite, FFmpeg, `git`, `curl`, `unzip`, `libopus-dev`, `libopusfile-dev`, `pkg-config`, `cmake`, `clang`, `build-essential`, plus `nodejs` / `npm` (optional, to build the embedded Svelte 5 Web GUI).
- *PortAudio and Chromium dependencies previously required by AudioBridge have been removed in favor of direct internal audio decoding.*

```bash
apt-get update
apt-get install -y git golang-go clang pkg-config libopus-dev libopusfile-dev cmake build-essential curl unzip ffmpeg npm nodejs
```

## Installation & build

ChatBridge follows a **"Build as User, Install as Root"** workflow.

### 1. Clone and build (as a normal user)
```bash
mkdir -p ~/Projects && cd ~/Projects
git clone https://github.com/viruslox/VLX_ChatBridge.git
cd VLX_ChatBridge
./build.sh
```

`build.sh` automatically checks `pkg-config`, `dave.h`, and `libdave.so` (Discord voice E2EE) against the pinned `LIBDAVE_VERSION` (`v1.1.0`, kept in sync with `go.mod`). If missing, incomplete, or mismatched, it clones or updates `disgoorg/godave` inside `~/Projects/godave` (falling back to `~/.cache/vlx_chatbridge/godave` if `~/Projects` is not writable) and installs `libdave` into `$HOME/.local` without root privileges. Subsequent builds skip this step automatically and work offline.

Optional flags and environment overrides:
- `./build.sh --update-libdave` — force a `git pull` and reinstall of `libdave`.
- `./build.sh --no-libdave-auto` — disable automatic `godave`/`libdave` setup.
- `GODAVE_DIR=/path/to/godave ./build.sh` — override the `godave` checkout path.
- `LIBDAVE_VERSION=v1.x.y ./build.sh --update-libdave` — test a custom `libdave` release.

### 2. Deploy (as `root`)
Switch to `root` (e.g. `su -`) and invoke `deploy` directly by its full path (it resolves binaries, `libdave.so`, `config/`, and `static/` relative to its own location — no `cd` needed):
```bash
# As root:
# Read-only environment & inconsistency check (Doctor)
/home/<user>/Projects/VLX_ChatBridge/deploy --check

# Interactive install or update (stops services, deploys atomically, restarts & verifies)
/home/<user>/Projects/VLX_ChatBridge/deploy
```
`./deploy` auto-detects **INSTALL** vs **UPDATE**, checks `ffmpeg`/`libdave`/permissions/YAML/EventSub secrets/legacy CGI webhooks, stops active services before replacing binaries, creates `/opt/VLX_ChatBridge/{bin,lib,etc,var,static}`, atomically deploys the binaries to `/opt/VLX_ChatBridge/bin/` and bundles `libdave.so` into `/opt/VLX_ChatBridge/lib/` (resolved at runtime via `RUNPATH $ORIGIN/../lib`), initializes SQLite and merged `.settings` (`0600`), syncs hardened systemd units, and restarts/verifies `chatbridge.service` and `chatbridge-frontend.service`.

---

## Configuration — `/opt/VLX_ChatBridge/etc/chatbridge.settings`

ChatBridge loads a single YAML settings file, `chatbridge.settings` (from `chatbridge.settings.template` at install). Environment variables (e.g. `${ENV_VAR}`) are supported and preserved on write.

```yaml
# VLX ChatBridge User Profile
chatbridge_USER: "chatbridge"
chatbridge_DIR: "/opt/VLX_ChatBridge"
database:
  path: "/opt/VLX_ChatBridge/var/chatbridge.db"

modules:
  chatflow_enabled: no
  audiobridge_enabled: no
  server_enabled: no
  streaming_enabled: no
  audio_source_enabled: no
  connector_enabled: no

server:
  base_url: "https://your.ngrok.io"   # Public root URL. Twitch calls <base_url>/webhooks/twitch
  path_prefix: "/asortofkey"          # Internal security token for overlays behind a reverse proxy
  websocket_path: "/websocket"
  allowed_origins:
    - "https://net.example.com"
    - "http://127.0.0.1:8000"
  # Serves alerts/chat/emotes/scenes overlays and Twitch EventSub webhooks
  port: "8000"

twitch:
  client_id: "YOUR_TWITCH_APP_CLIENT_ID"
  client_secret: "YOUR_TWITCH_APP_CLIENT_SECRET"
  webhook_secret: "YOUR_CUSTOM_WEBHOOK_SECRET"
  channel_name: "viruslox"
  chat:
    bot_username: "<twitch bot account>"
    bot_id: "YOUR_BOT_NUMERIC_ID"
    channel_to_join: "<channel name>"
    command_cooldown: 15

youtube:            # Leave empty to disable
  api_key: ""
  channel_id: ""
  polling_interval: 5

overlay:
  enable: yes
  emotes: { html: yes }
  alerts: { html: yes, discord: yes, streaming: no,  volume: 75 }
  chat:   { html: yes, discord: yes, streaming: yes, volume: 75 }
  scenes: { html: yes, discord: yes, streaming: yes, volume: 75 }

discord:
  token: ""
  prefix: "vlx."
  admins: []
  guild_id: "<discord server id>"
  streaming: yes
  excluded_users: []

streaming:
  enable: yes
  destination_url: "srt://127.0.0.1:8890?streamid=publish:ChatBridge/<channel>:<user>:<pass>&mode=caller&pkt_size=1316"
  bitrate: "128k"
  volume: 75

audio_source:
  enable: yes
  discord: yes
  streaming: no
  url: "srt://some.online.radio"

# VLX Connector — local IPC to VisionBridge (this side is the WRITER)
connector:
  ipc_control_out: yes
  control_socket: "/opt/sockets/vlx_control.sock"

announce:
  enable: no
  webhook_url: "https://discord.com/api/webhooks/<id>/<token>"
  username: "VLX Live"
  combine_window: 45
  message_template: "🔴 Live now on {platforms}: {title}\n{url}"
  end_enable: no
  end_message_template: "⚫ {platform} stream has ended."
  embed_enable: no
  twitch:  { enable: yes }
  youtube: { enable: yes }

control_api:
  enable: yes
  bind_address: "127.0.0.1"
  port: "8760"
  user: "chatbridge"
  pass: "changeme"
```

### Reverse proxy (overlays / webhooks)

The server supports a `path_prefix` token a reverse proxy can strip. Direct local access (e.g. OBS Browser Source on localhost) bypasses the prefix automatically when standard proxy headers (`X-Forwarded-For`, `X-Real-IP`, `X-Forwarded-Host`) are absent.

```apache
RewriteCond %{HTTP:Upgrade} websocket [NC]
RewriteCond %{HTTP:Connection} upgrade [NC]
RewriteRule "^/<path_prefix>/websocket$" "ws://localhost:8000/websocket" [P,L]
ProxyPass        /<path_prefix>/ http://localhost:8000/
ProxyPassReverse /<path_prefix>/ http://localhost:8000/
```

### Twitch webhook configuration

Twitch EventSub needs a public HTTPS endpoint. Set `base_url` to your root domain (no path prefixes) — Twitch appends `/webhooks/twitch`. Forward `https://yourdomain.com/webhooks/twitch` to `server.port`. `twitch.webhook_secret` must match your Twitch Developer Console secret (used to validate the HMAC of every event).

---

## Web GUI (Frontend)

ChatBridge ships an optional `VLX_ChatBridge_frontend` binary: a `net/http` reverse proxy embedding a Svelte 5 SPA for the Control API. Configure it via `frontend.settings` (`bind_address`, `bind_port` default `8090`, `CB_GUI_USER`/`CB_GUI_PASS`, and `backend_*` matching the `control_api` block).

```bash
/opt/VLX_ChatBridge/bin/VLX_ChatBridge_frontend -config /opt/VLX_ChatBridge/etc/frontend.settings
```

```apache
# ===== ChatBridge GUI  (frontend :<port>) =====
RedirectMatch ^/chatbridge$    /chatbridge/
ProxyPass        /chatbridge/                 http://127.0.0.1:<port>/
ProxyPassReverse /chatbridge/                 http://127.0.0.1:<port>/
```

---

## Dynamic file-based routing (ecosystem control)

ChatBridge parses text files dropped into `static/chat/` to generate commands on the fly. Special blocks route to the sibling services.

**1. VisionBridge control (IPC / Unix socket)** — create `static/chat/owner_cam1.json`. Requires `connector.ipc_control_out: yes` and a valid `control_socket`.
```json
{
  "description": "Switch to Camera 1",
  "auto_delete": true,
  "actions": [
    {
      "transport": "ipc",
      "action": "apply_template",
      "payload": {
        "text": "camera1_layout.yaml"
      }
    }
  ]
}
```
Supported targets/actions map to the [Connector contract](ARCHITECTURE.md#1-connector-ipc-contract--chatbridge--visionbridge): `target: stream`, `target: overlay@layerN`, `target: volume@layerN`, and `action: reload` with `target: chromium`.

**2. FrameFlow control (HTTP relay)** — create `static/chat/owner/cam_start.json`. Target the FrameFlow **Server relay** on port **9090** (not `8080`, which is the FrameFlow UI), using a real relay verb:
```json
{
  "description": "Start field unit camera",
  "auto_delete": true,
  "actions": [
    {
      "transport": "webhook",
      "method": "POST",
      "url": "http://127.0.0.1:9090/api/v1/relay/cameraman/start",
      "payload": {
        "device": "V1A1"
      }
    }
  ]
}
```
> Valid relay verbs: `cameraman/{start,stop,status}`, `mediamtx/{start,stop,status}`, `gps/{start,stop,status}`, `frameflow/{client,ap,bonding}/…`. See the [Command/webhook contract](ARCHITECTURE.md#2-command--webhook-contract--chatbridge--frameflow).

**3. PathFlow control (HTTP Control API)** — create `static/chat/owner/stealth_on.json`. Target the PathFlow **Control API** on `127.0.0.1:8780` (HTTP Basic Auth) to trigger emergency stealth or toggle HUD/map overlays:
```json
{
  "description": "Enable PathFlow global stealth blackout",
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
> See the [Geospatial overlay & control contract](ARCHITECTURE.md#5-geospatial-overlay--control-contract--pathflow--visionbridge--chatbridge) and **[API.md](API.md)** for full examples.

### Stealth mode (auto_delete)
Commands support `"auto_delete": true` to silently execute commands: ChatBridge uses DB-refreshed Helix tokens to delete the invoking chat message.

---

## Usage

### Built-in chat commands
- `!followage` — how long a user has followed (requires `moderator:read:followers`).
- `!lottery` — watch-checked lottery. Broadcaster/mod: `!lottery start [10m]`, `!lottery draw`, `!lottery end`. Users: `!lottery join`. The watch-check spans Twitch and YouTube via a shared presence tracker.

### Discord commands
- `/join` — bot joins your voice channel and starts the SRT stream.
- `/leave` — bot stops streaming and disconnects.
- `/reload` — reload chat commands and announcements.
- `/shutdown` — trigger graceful service shutdown.
- `/commands` / `/comandi` — list owner-only commands.
- `/run <command>` — execute a reserved multi-action command from Discord.

### Cross-platform announcements
Configure `announce` to notify Discord when streams go live or end. If Twitch and YouTube go live within `combine_window` seconds, they merge into a single webhook; rich embeds are optional (`embed_enable`).

### Running as a service (systemd)
Running `./deploy` as `root` (compiled by `./build.sh`) checks environment inconsistencies, stops active services during upgrades, deploys `/opt/VLX_ChatBridge` — including binaries (`bin/`), the bundled `libdave.so` shared library (`lib/`), `static/` overlays, and `static/chat/{everyone,subscribers,vips,owner,announcements}` folders — using atomic file replacement, syncs hardened `/etc/systemd/system/chatbridge*.service` units, and restarts/verifies them:
```bash
# As root:
systemctl status chatbridge.service
systemctl restart chatbridge.service
```

---

## Twitch OAuth2 credentials & tokens

ChatBridge uses the Twitch Helix API and IRC with **automatic token renewal** backed by SQLite — you generate tokens **once**.

### Step 1 — Create the Twitch application
1. Go to the [Twitch Developer Console](https://dev.twitch.tv/console) → **Register Your Application**.
2. Name it (e.g. `VLX_ChatBridge_App`), set OAuth Redirect URL `http://localhost`, Category `Chat Bot`, then **Create → Manage** to get the **Client ID** and generate a **Client Secret**.
3. Put both into `chatbridge.settings` under `twitch`.

### Step 2 — Generate access & refresh tokens
Use [Twitch Token Generator](https://twitchtokengenerator.com/) → **Custom Scope Token**. Generate **two** tokens — one logged in as the **Bot** account, one as the **Broadcaster**.

**Bot account scopes:** `chat:read`, `chat:edit`, `channel:moderate`, `whispers:read`, `whispers:edit`.

**Broadcaster account scopes:** `moderator:manage:chat_messages` (**required** for AutoDelete), `moderator:read:followers` (**required** for `!followage`), `channel:read:redemptions`, `channel:manage:broadcast`, `channel:read:subscriptions`, `moderation:read`, `chat:read`, `chat:edit`.

### Step 3 — Insert tokens (automatic renewal)
Use a past `expires_at` (`1970-01-01 00:00:00`) so ChatBridge immediately validates and refreshes tokens on first use (never use a far-future year like `2030`, which bypasses automatic refresh after the ~4h Twitch token lifetime):
```sql
INSERT OR REPLACE INTO twitch_credentials (user_id, access_token, refresh_token, expires_at)
VALUES ('BROADCASTER_NUMERIC_ID', 'BROADCASTER_ACCESS_TOKEN', 'BROADCASTER_REFRESH_TOKEN', '1970-01-01 00:00:00');
INSERT OR REPLACE INTO twitch_credentials (user_id, access_token, refresh_token, expires_at)
VALUES ('BOT_NUMERIC_ID', 'BOT_ACCESS_TOKEN', 'BOT_REFRESH_TOKEN', '1970-01-01 00:00:00');
```
Ensure `bot_id: "BOT_NUMERIC_ID"` is set in `chatbridge.settings`. From then on ChatBridge renews tokens silently.

---

## License

**GNU General Public License v3.0** — see [LICENSE](LICENSE).

---

<sub>VLX ChatBridge is part of the **VLX Stream Flow** ecosystem · [FrameFlow](https://github.com/viruslox/VLX_FrameFlow) · [PathFlow](https://github.com/viruslox/VLX_PathFlow) · [VisionBridge](https://github.com/viruslox/VLX_VisionBridge) · [ChatBridge](https://github.com/viruslox/VLX_ChatBridge)</sub>
