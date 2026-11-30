<script>
  import { onMount, onDestroy } from "svelte";
  import {
    getStatus,
    toggleModule,
    toggleFeature,
    setVolume,
    triggerAlert,
    getCommands,
    runCommand,
    reloadCommands,
    shutdown,
  } from "./lib/api.js";

  let activeTab = $state("control");
  let status = $state({ modules: [], features: [], volumes: {}, restart_pending: false });
  let commands = $state([]);
  let commandSearch = $state("");
  let error = $state("");
  let notice = $state("");
  let busy = $state(false);
  let poll;

  const overlayMatrixRows = [
    {
      label: "Alerts",
      enableKey: null,
      htmlKey: "overlay.alerts.html",
      discordKey: "overlay.alerts.discord",
      streamingKey: "overlay.alerts.streaming",
      volumeKey: "overlay.alerts.volume",
    },
    {
      label: "Chat Commands",
      enableKey: null,
      htmlKey: "overlay.chat.html",
      discordKey: "overlay.chat.discord",
      streamingKey: "overlay.chat.streaming",
      volumeKey: "overlay.chat.volume",
    },
    {
      label: "Scenes",
      enableKey: "overlay.scenes.enable",
      htmlKey: "overlay.scenes.html",
      discordKey: "overlay.scenes.discord",
      streamingKey: "overlay.scenes.streaming",
      volumeKey: "overlay.scenes.volume",
    },
    {
      label: "Emotes Wall",
      enableKey: null,
      htmlKey: "overlay.emotes.html",
      discordKey: null,
      streamingKey: null,
      volumeKey: null,
    },
    {
      label: "GPS Telemetry",
      enableKey: null,
      htmlKey: "overlay.gps.html",
      discordKey: null,
      streamingKey: null,
      volumeKey: null,
    },
  ];

  const audioAndStreamingKeys = [
    "discord.streaming",
    "audio_source.enable",
    "audio_source.discord",
    "audio_source.streaming",
    "streaming.enable",
  ];

  const announceAndConnectorKeys = [
    "announce.enable",
    "announce.twitch.enable",
    "announce.youtube.enable",
    "announce.end_enable",
    "announce.embed_enable",
    "connector.ipc_control_out",
  ];

  function featureByKey(key) {
    if (!key) return null;
    return (status.features || []).find((f) => f.key === key) || null;
  }

  function volumeByKey(key, fallback = 75) {
    if (!key || !status.volumes) return fallback;
    const v = status.volumes[key];
    return typeof v === "number" ? v : fallback;
  }

  async function refresh() {
    try {
      status = await getStatus();
      error = "";
    } catch (e) {
      error = e.message || String(e);
    }
  }

  async function loadCommandsList() {
    try {
      const res = await getCommands();
      commands = res.commands || [];
    } catch (e) {
      error = e.message || String(e);
    }
  }

  onMount(() => {
    refresh();
    loadCommandsList();
    poll = setInterval(refresh, 3000);
  });
  onDestroy(() => clearInterval(poll));

  async function onModule(m) {
    busy = true;
    try {
      await toggleModule(m.name, !m.enabled_in_settings);
      await refresh();
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  async function onFeatureKey(key) {
    const f = featureByKey(key);
    if (!f) return;
    busy = true;
    try {
      await toggleFeature(f.key, !f.state);
      await refresh();
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  async function onVolumeChange(key, ev) {
    const val = Number(ev.currentTarget.value);
    if (status.volumes) {
      status.volumes[key] = val;
    }
    try {
      await setVolume(key, val);
    } catch (e) {
      error = e.message || String(e);
    }
  }

  async function onTestAlert() {
    busy = true;
    notice = "";
    try {
      await triggerAlert();
      notice = "Test alert triggered.";
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  async function onReloadCommands() {
    busy = true;
    notice = "";
    try {
      const res = await reloadCommands();
      await loadCommandsList();
      notice = `Reloaded ${res.count ?? commands.length} commands from static/chat.`;
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  async function onRunCommand(cmd) {
    busy = true;
    notice = "";
    try {
      await runCommand(cmd.name);
      notice = `Executed !${cmd.name}`;
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  async function onShutdown() {
    if (!confirm("Restart the ChatBridge service now to apply pending changes?")) return;
    busy = true;
    try {
      await shutdown();
      error = "";
    } catch (e) {
      error = e.message || String(e);
    }
    busy = false;
  }

  let filteredCommands = $derived(
    commands.filter((c) => {
      if (!commandSearch.trim()) return true;
      const q = commandSearch.toLowerCase();
      return (
        c.name.toLowerCase().includes(q) ||
        (c.description || "").toLowerCase().includes(q) ||
        (c.permission || "").toLowerCase().includes(q)
      );
    })
  );
</script>

<main>
  <header class="top-header">
    <h1>VLX ChatBridge</h1>
    <div class="tabs">
      <button
        class="tab-btn"
        class:active={activeTab === "control"}
        onclick={() => (activeTab = "control")}
      >
        Control &amp; Routing
      </button>
      <button
        class="tab-btn"
        class:active={activeTab === "commands"}
        onclick={() => {
          activeTab = "commands";
          loadCommandsList();
        }}
      >
        Commands &amp; Actions ({commands.length})
      </button>
    </div>
  </header>

  {#if error}
    <div class="banner err">{error}</div>
  {/if}

  {#if notice}
    <div class="banner ok">
      <span>{notice}</span>
      <button class="small-btn" onclick={() => (notice = "")}>Dismiss</button>
    </div>
  {/if}

  {#if status.restart_pending}
    <div class="banner warn">
      <span>Pending changes — running state differs from the settings file.</span>
      <button onclick={onShutdown} disabled={busy}>Apply &amp; restart</button>
    </div>
  {/if}

  {#if activeTab === "control"}
    <section class="card">
      <div class="card-header">
        <h2>Core Modules</h2>
        <button class="action-btn" onclick={onTestAlert} disabled={busy}>
          Trigger Test Alert
        </button>
      </div>
      <div class="rows">
        {#each status.modules as m (m.name)}
          <div class="row">
            <span class="dot" class:on={m.running} title={m.running ? "running" : "stopped"}></span>
            <span class="name">{m.name}</span>
            <span class="meta">
              settings: {m.enabled_in_settings ? "enabled" : "disabled"}
              {#if m.running !== m.enabled_in_settings}<em>(restart to apply)</em>{/if}
            </span>
            <button
              class="toggle"
              class:active={m.enabled_in_settings}
              disabled={busy || !m.toggleable}
              onclick={() => onModule(m)}
            >
              {m.enabled_in_settings ? "ON" : "OFF"}
            </button>
          </div>
        {/each}
      </div>
    </section>

    <section class="card">
      <div class="card-header">
        <h2>Overlays &amp; Routing Matrix</h2>
        {#if featureByKey("overlay.enable")}
          {@const master = featureByKey("overlay.enable")}
          <div class="master-switch">
            <span class="meta">Master Overlay</span>
            <button
              class="toggle"
              class:active={master.state}
              disabled={busy}
              onclick={() => onFeatureKey("overlay.enable")}
            >
              {master.state ? "ON" : "OFF"}
            </button>
          </div>
        {/if}
      </div>

      <div class="matrix-wrap">
        <table class="matrix-table">
          <thead>
            <tr>
              <th>Channel</th>
              <th>Enable</th>
              <th>HTML</th>
              <th>Discord</th>
              <th>Streaming</th>
              <th>Volume</th>
            </tr>
          </thead>
          <tbody>
            {#each overlayMatrixRows as row (row.label)}
              <tr>
                <td class="name">{row.label}</td>
                <td>
                  {#if row.enableKey && featureByKey(row.enableKey)}
                    {@const f = featureByKey(row.enableKey)}
                    <button
                      class="toggle"
                      class:active={f.state}
                      disabled={busy}
                      onclick={() => onFeatureKey(row.enableKey)}
                    >
                      {f.state ? "ON" : "OFF"}
                    </button>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
                <td>
                  {#if row.htmlKey && featureByKey(row.htmlKey)}
                    {@const f = featureByKey(row.htmlKey)}
                    <button
                      class="toggle"
                      class:active={f.state}
                      disabled={busy}
                      onclick={() => onFeatureKey(row.htmlKey)}
                    >
                      {f.state ? "ON" : "OFF"}
                    </button>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
                <td>
                  {#if row.discordKey && featureByKey(row.discordKey)}
                    {@const f = featureByKey(row.discordKey)}
                    <button
                      class="toggle"
                      class:active={f.state}
                      disabled={busy}
                      onclick={() => onFeatureKey(row.discordKey)}
                    >
                      {f.state ? "ON" : "OFF"}
                    </button>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
                <td>
                  {#if row.streamingKey && featureByKey(row.streamingKey)}
                    {@const f = featureByKey(row.streamingKey)}
                    <button
                      class="toggle"
                      class:active={f.state}
                      disabled={busy}
                      onclick={() => onFeatureKey(row.streamingKey)}
                    >
                      {f.state ? "ON" : "OFF"}
                    </button>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
                <td>
                  {#if row.volumeKey}
                    <div class="vol-control">
                      <input
                        type="range"
                        min="0"
                        max="100"
                        value={volumeByKey(row.volumeKey, 100)}
                        onchange={(ev) => onVolumeChange(row.volumeKey, ev)}
                      />
                      <span class="vol-val">{volumeByKey(row.volumeKey, 100)}%</span>
                    </div>
                  {:else}
                    <span class="muted">—</span>
                  {/if}
                </td>
              </tr>
            {/each}
          </tbody>
        </table>
      </div>
    </section>

    <div class="grid-two">
      <section class="card">
        <h2>Audio &amp; SRT Streaming</h2>
        <div class="rows">
          {#each audioAndStreamingKeys as k (k)}
            {#if featureByKey(k)}
              {@const f = featureByKey(k)}
              <div class="row compact-row">
                <span class="name">{f.label}</span>
                <button
                  class="toggle"
                  class:active={f.state}
                  disabled={busy}
                  onclick={() => onFeatureKey(k)}
                >
                  {f.state ? "ON" : "OFF"}
                </button>
              </div>
            {/if}
          {/each}
          <div class="row compact-row">
            <span class="name">Streaming SRT Volume</span>
            <div class="vol-control">
              <input
                type="range"
                min="0"
                max="100"
                value={volumeByKey("streaming.volume", 75)}
                onchange={(ev) => onVolumeChange("streaming.volume", ev)}
              />
              <span class="vol-val">{volumeByKey("streaming.volume", 75)}%</span>
            </div>
          </div>
        </div>
      </section>

      <section class="card">
        <h2>Announcements &amp; Connector IPC</h2>
        <div class="rows">
          {#each announceAndConnectorKeys as k (k)}
            {#if featureByKey(k)}
              {@const f = featureByKey(k)}
              <div class="row compact-row">
                <span class="name">{f.label}</span>
                <button
                  class="toggle"
                  class:active={f.state}
                  disabled={busy}
                  onclick={() => onFeatureKey(k)}
                >
                  {f.state ? "ON" : "OFF"}
                </button>
              </div>
            {/if}
          {/each}
        </div>
      </section>
    </div>

    <section class="card danger">
      <h2>Service</h2>
      <button class="danger-btn" onclick={onShutdown} disabled={busy}>
        Shutdown (systemd relaunches)
      </button>
    </section>
  {:else}
    <section class="card">
      <div class="card-header">
        <h2>Chat Commands &amp; Multi-Action Macros</h2>
        <div class="btn-group">
          <button class="action-btn" onclick={onTestAlert} disabled={busy}>
            Test Alert
          </button>
          <button class="action-btn" onclick={onReloadCommands} disabled={busy}>
            Reload Commands
          </button>
        </div>
      </div>

      <div class="search-bar">
        <input
          type="text"
          placeholder="Filter commands by !name, permission (owner, vip, subscriber, everyone), or description..."
          bind:value={commandSearch}
        />
      </div>

      {#if filteredCommands.length === 0}
        <p class="muted">No commands found in static/chat.</p>
      {:else}
        <div class="rows">
          {#each filteredCommands as cmd (cmd.name)}
            <div class="row cmd-row">
              <span class="cmd-name">!{cmd.name}</span>
              <span class="badge perm-{cmd.permission}">{cmd.permission}</span>
              <span class="badge type-badge">{cmd.media_type}</span>
              <span class="cmd-desc">{cmd.description || cmd.filename}</span>
              <button
                class="action-btn run-btn"
                disabled={busy}
                onclick={() => onRunCommand(cmd)}
              >
                Run
              </button>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}
</main>

<style>
  main {
    max-width: 980px;
    margin: 0 auto;
    padding: 1.5rem 1rem;
  }
  .top-header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    margin-bottom: 1.25rem;
  }
  h1 {
    margin: 0;
    font-size: 1.75rem;
  }
  h2 {
    font-size: 1.1rem;
    margin: 0;
  }
  .tabs {
    display: flex;
    gap: 0.5rem;
  }
  .tab-btn {
    padding: 0.45rem 0.9rem;
    border-radius: 8px;
    border: 1px solid rgba(128, 128, 128, 0.35);
    background: transparent;
    cursor: pointer;
  }
  .tab-btn.active {
    border-color: #4dabf7;
    color: #4dabf7;
    font-weight: 600;
  }
  .banner {
    padding: 0.6rem 0.9rem;
    border-radius: 8px;
    margin-bottom: 1rem;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
  }
  .banner.err {
    background: rgba(255, 107, 107, 0.15);
    color: #ff8787;
  }
  .banner.warn {
    background: rgba(255, 193, 7, 0.15);
    color: #ffca2c;
  }
  .banner.ok {
    background: rgba(55, 178, 77, 0.15);
    color: #69db7c;
  }
  .card {
    border: 1px solid rgba(128, 128, 128, 0.25);
    border-radius: 10px;
    padding: 1rem 1.25rem;
    margin-bottom: 1rem;
  }
  .card.danger {
    border-color: rgba(255, 107, 107, 0.4);
  }
  .card-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    margin-bottom: 0.85rem;
  }
  .master-switch,
  .btn-group {
    display: flex;
    align-items: center;
    gap: 0.6rem;
  }
  .grid-two {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(360px, 1fr));
    gap: 1rem;
  }
  .rows {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .row {
    display: grid;
    grid-template-columns: auto 1fr auto auto;
    align-items: center;
    gap: 0.75rem;
    padding: 0.35rem 0;
    border-bottom: 1px solid rgba(128, 128, 128, 0.12);
  }
  .compact-row {
    grid-template-columns: 1fr auto;
  }
  .cmd-row {
    grid-template-columns: minmax(110px, auto) auto auto 1fr auto;
  }
  .cmd-name {
    font-family: monospace;
    font-weight: 600;
  }
  .cmd-desc {
    font-size: 0.85rem;
    opacity: 0.8;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .badge {
    font-size: 0.72rem;
    padding: 0.15rem 0.45rem;
    border-radius: 4px;
    text-transform: uppercase;
    border: 1px solid rgba(128, 128, 128, 0.35);
  }
  .perm-owner {
    border-color: #ff8787;
    color: #ff8787;
  }
  .perm-vip {
    border-color: #da77f2;
    color: #da77f2;
  }
  .perm-subscriber {
    border-color: #4dabf7;
    color: #4dabf7;
  }
  .perm-everyone {
    border-color: #69db7c;
    color: #69db7c;
  }
  .matrix-wrap {
    overflow-x: auto;
  }
  .matrix-table {
    width: 100%;
    border-collapse: collapse;
    text-align: left;
  }
  .matrix-table th,
  .matrix-table td {
    padding: 0.5rem 0.4rem;
    border-bottom: 1px solid rgba(128, 128, 128, 0.14);
  }
  .matrix-table th {
    font-size: 0.8rem;
    opacity: 0.7;
    text-transform: uppercase;
  }
  .vol-control {
    display: flex;
    align-items: center;
    gap: 0.45rem;
  }
  .vol-control input[type="range"] {
    width: 100px;
  }
  .vol-val {
    font-size: 0.8rem;
    min-width: 36px;
    text-align: right;
  }
  .search-bar {
    margin-bottom: 0.85rem;
  }
  .search-bar input {
    width: 100%;
    box-sizing: border-box;
    padding: 0.5rem 0.75rem;
    border-radius: 6px;
    border: 1px solid rgba(128, 128, 128, 0.35);
    background: transparent;
    color: inherit;
  }
  .dot {
    width: 10px;
    height: 10px;
    border-radius: 50%;
    background: #888;
  }
  .dot.on {
    background: #37b24d;
  }
  .name {
    font-weight: 500;
  }
  .meta,
  .muted {
    font-size: 0.8rem;
    opacity: 0.65;
  }
  .toggle {
    min-width: 54px;
  }
  .toggle.active {
    border-color: #37b24d;
    color: #37b24d;
  }
  .action-btn {
    border-color: rgba(77, 171, 247, 0.5);
    color: #4dabf7;
  }
  .danger-btn {
    border-color: rgba(255, 107, 107, 0.5);
    color: #ff8787;
  }
</style>
