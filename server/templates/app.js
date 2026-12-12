"use strict";

const $ = (id) => document.getElementById(id);
const rows = new Map();
const pendingWakes = new Set();
const systemTheme = matchMedia("(prefers-color-scheme: dark)");
const dateTime = new Intl.DateTimeFormat("zh-CN", { dateStyle: "short", timeStyle: "medium" });
const statusLabels = {
  online: "在线",
  no_response: "未响应",
  unknown: "未知",
};
const resultLabels = {
  sent: "唤醒包已发送",
  failed: "发送失败",
  rejected: "指令已拒绝",
  unconfirmed: "结果未确认",
  gateway_offline: "网关离线",
};

let data = null;
let editing = null;
let refreshVersion = 0;
let serviceAvailable = false;
let startingScan = false;
let scanKey = "";
let historyKey = "";
let noticeTimer;
let manualTheme;

try {
  manualTheme = localStorage.getItem("wol-theme");
} catch {
  // Theme is optional when browser storage is disabled.
}

function setTheme() {
  const theme = manualTheme || (systemTheme.matches ? "dark" : "light");
  document.documentElement.dataset.theme = theme;
  $("theme").textContent = theme === "dark" ? "浅色模式" : "深色模式";
}

$("theme").addEventListener("click", () => {
  manualTheme = document.documentElement.dataset.theme === "dark" ? "light" : "dark";
  try {
    localStorage.setItem("wol-theme", manualTheme);
  } catch {
    // The selected theme still applies this time.
  }
  setTheme();
});
systemTheme.addEventListener("change", setTheme);
setTheme();

class APIError extends Error {
  constructor(status, message) {
    super(message);
    this.status = status;
  }
}

async function api(path, { method = "GET", body, revision } = {}) {
  const headers = {};
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  if (revision !== undefined) {
    headers["If-Match"] = '"' + revision + '"';
  }
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), 8500);
  try {
    const response = await fetch("/api/" + path, {
      method, headers, signal: controller.signal,
      body: body === undefined ? undefined : JSON.stringify(body),
    });
    if (response.status === 204 || response.status === 202) {
      return null;
    }
    const payload = await response.json().catch(() => null);
    if (!response.ok || !payload) {
      throw new APIError(response.status, payload?.error || "服务暂时不可用");
    }
    return payload;
  } finally {
    clearTimeout(timeout);
  }
}

function notify(text, isError = false) {
  const notice = $("notice");
  notice.textContent = text;
  notice.dataset.tone = isError ? "bad" : "";
  notice.hidden = false;
  clearTimeout(noticeTimer);
  noticeTimer = setTimeout(() => { notice.hidden = true; }, 6500);
}

function showLogin() {
  ++refreshVersion;
  data = null;
  serviceAvailable = false;
  rows.clear();
  pendingWakes.clear();
  $("devices").replaceChildren();
  $("scan-results").replaceChildren();
  $("history").replaceChildren();
  scanKey = "";
  historyKey = "";
  if ($("scan").open) $("scan").close();
  if ($("editor").open) $("editor").close();
  $("workspace").hidden = true;
  $("logout").hidden = true;
  $("initial-status").hidden = true;
  $("login-panel").hidden = false;
}

function actionError(error, output) {
  if (error.status === 401) {
    showLogin();
    $("login-error").textContent = "请重新登录";
  } else {
    const message = error instanceof APIError ? error.message : "未收到服务器响应，请刷新后查看状态";
    if (output) output.textContent = message;
    else notify(message, true);
  }
}

async function refresh() {
  const version = ++refreshVersion;
  try {
    const next = await api("state");
    if (version !== refreshVersion) return;
    data = next;
    serviceAvailable = true;
    $("login-panel").hidden = true;
    $("initial-status").hidden = true;
    $("workspace").hidden = false;
    $("logout").hidden = false;
    render();
  } catch (error) {
    if (version !== refreshVersion) return;
    if (error.status === 401) {
      showLogin();
    } else {
      serviceAvailable = false;
      if (data) render();
      else $("initial-status").textContent = "连接失败，正在重试…";
    }
  }
}

$("login-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = event.submitter || $("login-form").querySelector("button");
  button.disabled = true;
  $("login-error").textContent = "";
  try {
    await api("login", { method: "POST", body: { password: $("password").value } });
    $("password").value = "";
    $("login-panel").hidden = true;
    $("initial-status").textContent = "正在连接服务…";
    $("initial-status").hidden = false;
    await refresh();
  } catch (error) {
    $("login-error").textContent = error instanceof APIError ? error.message : "联系服务器失败";
  } finally {
    button.disabled = false;
  }
});

$("logout").addEventListener("click", async () => {
  try {
    await api("logout", { method: "POST" });
    showLogin();
    $("login-error").textContent = "";
    $("notice").hidden = true;
  } catch (error) {
    actionError(error);
  }
});

function setBadge(node, text, tone = "") {
  node.textContent = text;
  node.dataset.tone = tone;
}

function button(label, type = "") {
  const node = document.createElement("button");
  node.type = "button";
  node.className = ("button " + type).trim();
  node.textContent = label;
  return node;
}

function createRow(device) {
  const node = $("device-row").content.firstElementChild.cloneNode(true);
  const row = {
    device, node,
    title: node.querySelector("h3"),
    addresses: node.querySelector(".addresses"),
    status: node.querySelector(".computer-status"),
    wake: node.querySelector(".wake"),
    edit: node.querySelector(".edit"),
  };
  row.edit.addEventListener("click", () => openEditor(row.device));
  row.wake.addEventListener("click", () => wake(row.device));
  $("devices").append(node);
  return row;
}

function render() {
  const connected = serviceAvailable && data.gateway_online;
  const gateway = $("gateway-status");
  const detail = $("gateway-detail");
  if (!serviceAvailable) {
    setBadge(gateway, "连接中断", "bad");
    detail.textContent = "网页暂时无法联系服务端";
  } else {
    setBadge(gateway, connected ? "在线" : "离线", connected ? "good" : "bad");
    detail.textContent = connected ? "可以发送唤醒指令" : "等待 ESP32 重新连接";
  }

  $("computer-count").textContent = data.devices.length + " 台电脑";
  $("empty").hidden = data.devices.length > 0;
  const currentIds = new Set(data.devices.map((device) => device.id));
  for (const [id, row] of rows) {
    if (!currentIds.has(id)) {
      row.node.remove();
      rows.delete(id);
    }
  }
  for (const device of data.devices) {
    const row = rows.get(device.id) || createRow(device);
    rows.set(device.id, row);
    row.device = device;
    row.title.textContent = device.name;
    row.addresses.textContent = [device.mac, device.ip].filter(Boolean).join(" · ");
    const status = connected ? device.status : "unknown";
    setBadge(row.status, statusLabels[status], status === "online" ? "good" : "");
    row.status.title = connected && device.checked_at ? dateTime.format(new Date(device.checked_at)) : "";
    const waking = device.waking || pendingWakes.has(device.id);
    row.edit.setAttribute("aria-label", "编辑 " + device.name);
    row.wake.setAttribute("aria-label", "远程开机 " + device.name);
    row.wake.textContent = waking ? "发送中…" : "远程开机";
    row.wake.disabled = !connected || waking;
  }

  renderScan();
  renderHistory();
}

async function wake(device) {
  if (pendingWakes.has(device.id)) return;
  pendingWakes.add(device.id);
  if (data) render();
  try {
    await api("devices/" + device.id + "/wake", { method: "POST", revision: device.revision });
    notify(device.name + " · 唤醒包已发送");
  } catch (error) {
    actionError(error);
  } finally {
    pendingWakes.delete(device.id);
    if (data) {
      render();
      await refresh();
    }
  }
}

function openEditor(device = null, discovered = null) {
  editing = device;
  const initial = device || discovered;
  $("editor-heading").textContent = device ? "编辑电脑" : "添加电脑";
  $("name").value = initial?.name || "";
  $("mac").value = initial?.mac || "";
  $("ip").value = initial?.ip || "";
  $("editor-error").textContent = "";
  $("remove-device").hidden = !device;
  $("editor").showModal();
  $("name").focus();
}

$("add-device").addEventListener("click", () => openEditor());
for (const closer of document.querySelectorAll("[data-close]")) {
  closer.addEventListener("click", () => closer.closest("dialog").close());
}

const saveButton = $("editor-form").querySelector('[type="submit"]');
function editorBusy(busy) {
  saveButton.disabled = busy;
  $("remove-device").disabled = busy;
  $("editor").querySelector("[data-close]").disabled = busy;
}

$("editor-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (saveButton.disabled) return;
  const target = editing;
  editorBusy(true);
  $("editor-error").textContent = "";
  try {
    await api(target ? "devices/" + target.id : "devices", {
      method: target ? "PUT" : "POST",
      revision: target?.revision,
      body: { name: $("name").value, mac: $("mac").value, ip: $("ip").value },
    });
    $("editor").close();
    notify(target ? "电脑配置已更新" : "已添加电脑");
  } catch (error) {
    actionError(error, $("editor-error"));
  } finally {
    editorBusy(false);
    if (data) await refresh();
  }
});

$("remove-device").addEventListener("click", async () => {
  const target = editing;
  if (!target || !confirm("删除「" + target.name + "」？")) return;
  editorBusy(true);
  $("editor-error").textContent = "";
  try {
    await api("devices/" + target.id, { method: "DELETE", revision: target.revision });
    $("editor").close();
    notify("已删除电脑");
  } catch (error) {
    actionError(error, $("editor-error"));
  } finally {
    editorBusy(false);
    if (data) await refresh();
  }
});

$("editor").addEventListener("cancel", (event) => {
  if (saveButton.disabled) event.preventDefault();
});
$("open-scan").addEventListener("click", () => {
  $("scan").showModal();
  if (data) renderScan();
});
$("start-scan").addEventListener("click", async () => {
  startingScan = true;
  renderScan();
  try {
    await api("scan", { method: "POST" });
  } catch (error) {
    actionError(error);
  } finally {
    startingScan = false;
    if (data) {
      renderScan();
      await refresh();
    }
  }
});

function renderScan() {
  const scan = data.scan;
  const running = scan.status === "scanning";
  const connected = serviceAvailable && data.gateway_online;
  $("start-scan").disabled = !connected || running || startingScan;
  $("scan-progress").hidden = !running || !connected;
  $("scan-progress").value = scan.progress;
  const found = "发现 " + scan.devices.length + " 个设备";
  const descriptions = {
    idle: "扫描 ESP32 所在的局域网",
    scanning: "扫描中 · " + scan.progress + "% · " + found,
    done: "扫描完成 · " + found,
    interrupted: "扫描中断 · " + found,
  };
  $("scan-status").textContent = !connected ? "等待 ESP32 网关连接" : descriptions[scan.status];

  const saved = new Set(data.devices.map((device) => device.mac));
  const key = JSON.stringify([scan.devices, Array.from(saved)]);
  if (key === scanKey) return;
  scanKey = key;
  const items = scan.devices.map((device) => {
    const item = document.createElement("li");
    const details = document.createElement("div");
    const heading = document.createElement("strong");
    heading.textContent = device.name || device.ip;
    const addresses = document.createElement("p");
    addresses.className = "hint";
    addresses.textContent = device.name ? device.ip + " · " + device.mac : device.mac;
    const exists = saved.has(device.mac);
    const add = button(exists ? "已添加" : "添加");
    add.disabled = exists;
    add.addEventListener("click", () => {
      $("scan").close();
      openEditor(null, { ...device, name: device.name || device.ip });
    });
    details.append(heading, addresses);
    item.append(details, add);
    return item;
  });
  $("scan-results").replaceChildren(...items);
}

function renderHistory() {
  const key = JSON.stringify(data.history);
  if (key === historyKey) return;
  historyKey = key;
  const records = data.history.map((entry) => {
    const item = document.createElement("li");
    const text = document.createElement("span");
    text.textContent = entry.name + " · " + resultLabels[entry.result];
    const time = document.createElement("time");
    time.dateTime = entry.at;
    time.textContent = dateTime.format(new Date(entry.at));
    item.append(text, time);
    return item;
  });
  if (records.length === 0) {
    const empty = document.createElement("li");
    empty.textContent = "暂无记录";
    empty.className = "hint";
    records.push(empty);
  }
  $("history").replaceChildren(...records);
}

async function poll() {
  if (document.visibilityState === "visible" && $("login-panel").hidden) {
    await refresh();
  }
  setTimeout(poll, $("scan").open ? 1500 : 3500);
}

document.addEventListener("visibilitychange", () => {
  if (document.visibilityState === "visible" && $("login-panel").hidden) void refresh();
});
void poll();
