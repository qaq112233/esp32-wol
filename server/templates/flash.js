import { ESPLoader, Transport } from "/esptool.js";

const byId = id => document.getElementById(id);
const board = byId("board");
const mode = byId("mode");
const version = byId("version");
const file = byId("image");
const download = byId("download");
const start = byId("start");
const progress = byId("progress");
const repository = "qaq112233/esp32-wol";
const releases = new Map();
const boards = {
  "esp32-c3": { id: 5, size: 4, capacity: 0x140000 },
  "esp32-s3": { id: 9, size: 8, capacity: 0x330000 },
  "esp32-c6": { id: 13, size: 4, capacity: 0x1e0000 },
};
const serialAvailable = window.isSecureContext && !!navigator.serial;
let asset;
let verified;
let revision = 0;

try {
  document.documentElement.dataset.theme = localStorage.getItem("wol-theme") ||
    (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");
} catch {}

function message(id, text, tone = "") {
  byId(id).textContent = text;
  byId(id).dataset.tone = tone;
}

function resetFile() {
  revision++;
  verified = null;
  start.disabled = true;
  progress.hidden = true;
  byId("next").hidden = true;
  message("file-note", "");
  message("flash-status", serialAvailable ? "" : "烧录需要桌面 Chrome 或 Edge，并通过 HTTPS 访问。", "error");
}

function selectFirmware() {
  resetFile();
  file.value = "";
  const factory = mode.value === "factory";
  message("mode-note", factory
    ? "从 0x0 写入整包，将清除 Wi-Fi、中继配置和旧版电脑列表。"
    : "从 0x10000 写入应用。仅适用于已安装本项目、分区表相同且从 app0 启动的板卡。",
  factory ? "error" : "");
  const suffix = factory ? "factory-ERASES-NVS" : "app";
  const name = "wol-" + board.value + "-" + suffix + ".bin";
  asset = releases.get(version.value)?.find(item => item.name === name && /^sha256:[a-f0-9]{64}$/.test(item.digest));
  download.hidden = !asset;
  download.removeAttribute("href");
  file.disabled = !asset && version.value !== "local";
  if (asset) {
    download.href = "https://github.com/" + repository + "/releases/download/" + version.value + "/" + name;
    message("release-note", name + " · " + (asset.size / 1048576).toFixed(2) + " MB");
  } else if (version.value === "local") {
    message("release-note", "只使用可信来源、与本项目分区布局一致的镜像。自定义固件无法核对 GitHub 发布者提供的校验值。");
  } else if (version.value) {
    message("release-note", "这个版本没有对应的固件或 SHA-256 校验值。", "error");
  }
}

async function loadReleases() {
  const controller = new AbortController();
  const timeout = setTimeout(() => controller.abort(), 10000);
  try {
    const response = await fetch("https://api.github.com/repos/" + repository + "/releases?per_page=100", {
      credentials: "omit", signal: controller.signal,
    });
    if (!response.ok) throw new Error();
    for (const release of await response.json()) {
      if (release.draft || release.prerelease || !/^firmware-v[\d.]+$/.test(release.tag_name)) continue;
      releases.set(release.tag_name, release.assets);
      version.add(new Option(release.tag_name.slice(9), release.tag_name), version.options.length - 1);
    }
    if (!releases.size) throw new Error();
    if (!version.value) {
      version.selectedIndex = 1;
      selectFirmware();
    }
    version.remove(0);
  } catch {
    version.options[0].textContent = "无法获取版本，请手动下载";
    if (!version.value) message("release-note", "请打开「全部版本」下载并自行核对 SHA-256，再选择「本地自定义固件」。", "error");
  } finally {
    clearTimeout(timeout);
  }
}

function checkPartitions(table, target) {
  const view = new DataView(table.buffer, table.byteOffset, table.byteLength);
  let nvs = false;
  let app = false;
  for (let offset = 0; offset + 32 <= table.length && view.getUint16(offset, true) === 0x50aa; offset += 32) {
    const type = table[offset + 2];
    const subtype = table[offset + 3];
    const base = view.getUint32(offset + 4, true);
    const length = view.getUint32(offset + 8, true);
    if (type === 1 && subtype === 2) nvs = base === 0x9000 && length === 0x5000;
    if (type === 0 && subtype === 0x10) app = base === 0x10000 && length === target.capacity;
  }
  if (!nvs || !app) throw new Error("分区表与所选板型不一致，请核对固件和分区布局。");
}

async function sha256(bytes) {
  const digest = await crypto.subtle.digest("SHA-256", bytes);
  return Array.from(new Uint8Array(digest), value => value.toString(16).padStart(2, "0")).join("");
}

async function verifyFile(image, target, factory, expected) {
  const offset = factory ? 0x10000 : 0;
  if (image.size < offset + 64 || image.size > offset + target.capacity) {
    throw new Error("文件大小异常，请核对板型和烧录方式。");
  }
  const data = new Uint8Array(await image.arrayBuffer());
  if (expected && (image.size !== expected.size || "sha256:" + await sha256(data) !== expected.digest)) {
    throw new Error("文件与所选版本的 SHA-256 或大小不符，请重新下载对应文件。");
  }
  const view = new DataView(data.buffer);
  if (data[0] !== 0xe9 || view.getUint16(12, true) !== target.id ||
      data[offset] !== 0xe9 || view.getUint16(offset + 12, true) !== target.id ||
      view.getUint32(offset + 32, true) !== 0xabcd5432) {
    throw new Error("镜像头不匹配，请核对芯片型号及应用包、整包的选择。");
  }
  if (factory) checkPartitions(data.subarray(0x8000, 0x9000), target);
  if (!expected) {
    const digest = Array.from(data.subarray(-32), value => value.toString(16).padStart(2, "0")).join("");
    if (data[offset + 23] !== 1 || await sha256(data.subarray(offset, -32)) !== digest) {
      throw new Error("应用镜像缺少有效的内置 SHA-256，请核对文件完整性。");
    }
  }
  return data;
}

file.addEventListener("change", async () => {
  resetFile();
  const image = file.files[0];
  if (!image) return;
  const current = revision;
  message("file-note", "正在校验固件…");
  try {
    const data = await verifyFile(image, boards[board.value], mode.value === "factory", asset);
    if (current !== revision) return;
    verified = data;
    start.disabled = !serialAvailable;
    message("file-note", asset ? "已核对 GitHub SHA-256 和镜像头。" : "应用内置校验通过，未验证文件来源。");
  } catch (error) {
    if (current === revision) message("file-note", error.message, "error");
  }
});

byId("installer").addEventListener("submit", async event => {
  event.preventDefault();
  const options = byId("options");
  if (!verified || start.disabled || options.disabled) return;
  const factory = mode.value === "factory";
  const target = boards[board.value];
  const address = factory ? 0 : 0x10000;
  options.disabled = true;
  byId("next").hidden = true;
  progress.hidden = true;
  let transport;
  let loader;
  let written = false;
  try {
    message("flash-status", "请选择 ESP32 串口…");
    const port = await navigator.serial.requestPort();
    transport = new Transport(port);
    loader = new ESPLoader({ transport, baudrate: 460800 });
    message("flash-status", "正在识别芯片和 Flash 容量…");
    await loader.main();
    const chip = loader.chip.CHIP_NAME;
    if (loader.chip.IMAGE_CHIP_ID !== target.id) throw new Error("检测到 " + chip + "，与所选板型不符。");
    const capacity = await loader.detectFlashSize();
    if (!capacity || loader.flashSizeBytes(capacity) < target.size * 1048576) {
      throw new Error("无法确认 Flash 容量或容量不足。");
    }
    if (!factory) checkPartitions(await loader.readFlash(0x8000, 0x1000), target);
    const warning = factory ? "从 0x0 写入整包，将清除 Wi-Fi 和中继配置。" : "从 0x10000 更新 app0，请确认当前从 app0 启动。";
    if (!confirm(chip + " · " + capacity + "\n" + file.files[0].name + "\n" + warning + "\n确认烧录？")) {
      message("flash-status", "已取消，未写入固件。");
      return;
    }
    progress.value = 0;
    progress.hidden = false;
    message("flash-status", "正在准备写入，请勿断电或关闭页面。");
    await loader.writeFlash({
      fileArray: [{ data: verified, address }],
      flashSize: "keep", flashMode: "keep", flashFreq: "keep", eraseAll: false, compress: true,
      reportProgress(_, sent, total) {
        progress.value = Math.floor(100 * sent / total);
        message("flash-status", chip + " · 写入 " + progress.value + "%，请勿断电。");
      },
    });
    written = true;
    progress.value = 100;
  } catch (error) {
    progress.hidden = true;
    message("flash-status", error.name === "NotFoundError" ? "未选择串口。" :
      "烧录未完成。" + error.message + " 请检查串口占用和 USB 连接。", "error");
  } finally {
    let reset = false;
    if (loader?.chip) {
      try {
        await loader.after("hard_reset");
        reset = true;
      } catch {}
    }
    if (transport) await transport.disconnect().catch(() => {});
    if (written) {
      message("flash-status", "固件已写入。" + (reset ? "已请求重启。" : "请按 RESET 重启。") +
        (factory ? "请继续配网。" : "已保留配网分区。"), "success");
      byId("next").hidden = false;
    }
    options.disabled = false;
  }
});

for (const select of [board, mode, version]) select.addEventListener("change", selectFirmware);
byId("options").disabled = false;
selectFirmware();
void loadReleases();
