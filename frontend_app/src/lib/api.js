// All URLs are relative (no leading slash) so the SPA works when mounted under
// an Apache subpath in front of the frontend server. Vite's base "./" makes the
// document base match the mount point.

export async function getStatus() {
  const r = await fetch("api/status");
  if (!r.ok) throw new Error("status request failed: " + r.status);
  return r.json();
}

export function toggleModule(name, enabled) {
  return post("api/module", { name, enabled });
}

export function toggleFeature(key, enabled) {
  return post("api/feature", { key, enabled });
}

export function setVolume(key, value) {
  return post("api/volume", { key, value: Number(value) });
}

export function triggerAlert() {
  return post("api/alert", {});
}

export async function getCommands() {
  const r = await fetch("api/commands");
  if (!r.ok) throw new Error("commands request failed: " + r.status);
  return r.json();
}

export function runCommand(name) {
  return post("api/commands/run", { name });
}

export function reloadCommands() {
  return post("api/commands/reload", {});
}

export function shutdown() {
  return post("api/shutdown", {});
}

async function post(url, body) {
  const r = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  if (!r.ok) {
    let msg = "request failed: " + r.status;
    try {
      const e = await r.json();
      if (e && e.error) msg = e.error;
    } catch (_) {
      /* ignore parse error */
    }
    throw new Error(msg);
  }
  return r.json();
}
