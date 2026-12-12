"use strict";

const fields = document.getElementById("provision-fields");
const provisionStatus = document.getElementById("provision-status");
const ssidField = document.getElementById("ssid");
const passwordField = document.getElementById("wifi-password");
const relayField = document.getElementById("relay-url");
const tokenField = document.getElementById("device-token");
const encoder = new TextEncoder();
const relayPattern = /^wss:\/\/([A-Za-z0-9.-]+)(?::([0-9]{1,5}))?\/ws$/;
const hexKeyPattern = /^[0-9a-fA-F]{64}$/;
const invalidTokenChar = /[^A-Za-z0-9._~-]/;

function report(message, tone = "") {
  provisionStatus.textContent = message;
  provisionStatus.dataset.tone = tone;
}

function clearSecrets() {
  passwordField.value = "";
  tokenField.value = "";
}

const defaultRelay = "wss://" + window.location.host + "/ws";
if (window.location.protocol === "https:" && relayPattern.test(defaultRelay)) {
  relayField.value = defaultRelay;
}

let theme;
try {
  theme = localStorage.getItem("wol-theme");
} catch {
  // Use the device theme if browser preferences cannot be read.
}
document.documentElement.dataset.theme = theme ||
  (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light");

function configPayload() {
  const ssid = ssidField.value;
  const password = passwordField.value;
  const url = relayField.value.trim();
  const token = tokenField.value;
  const ssidBytes = encoder.encode(ssid).length;
  const passwordBytes = encoder.encode(password).length;
  const endpoint = relayPattern.exec(url);

  if (ssidBytes < 1 || ssidBytes > 32 || ssid.includes("\0")) {
    throw new Error("Wi-Fi 名称应为 1 至 32 字节。");
  }
  if (password.includes("\0") || (passwordBytes !== 0 &&
      (passwordBytes < 8 || passwordBytes > 63) && !hexKeyPattern.test(password))) {
    throw new Error("Wi-Fi 密码应为 8 至 63 字节或 64 位十六进制密钥。开放网络可以留空。");
  }
  if (!endpoint || url.length > 192 || endpoint[1].startsWith(".") || endpoint[1].endsWith(".") ||
      (endpoint[2] && (Number(endpoint[2]) < 1 || Number(endpoint[2]) > 65535))) {
    throw new Error("中继地址格式为 wss://你的域名/ws。");
  }
  if (token.length < 16 || token.length > 64 || invalidTokenChar.test(token)) {
    throw new Error("设备令牌应为 16 至 64 个字符，仅允许英文字母、数字和 -_.~。");
  }

  const message = encoder.encode("\n" + JSON.stringify({ ssid, password, url, token }) + "\n");
  if (message.length > 1025) {
    throw new Error("配置过长。");
  }
  return message;
}

class ProvisionError extends Error {}

async function readReply(reader) {
  const decoder = new TextDecoder();
  let line = "";
  let oversized = false;

  while (true) {
    const { value, done } = await reader.read();
    if (done) {
      throw new ProvisionError("串口已断开，未收到配置回执。");
    }
    for (const ch of decoder.decode(value, { stream: true })) {
      if (ch === "\n") {
        const reply = oversized ? "" : line.trim();
        if (reply === "WOL_CONFIGURED") return;
        if (reply.startsWith("WOL_ERROR ")) {
          const message = reply === "WOL_ERROR could not save configuration"
            ? "ESP32 无法保存配置。"
            : "ESP32 拒绝了配置，请核对填写内容。";
          throw new ProvisionError(message);
        }
        line = "";
        oversized = false;
      } else if (line.length < 256 && !oversized) {
        line += ch;
      } else {
        oversized = true;
      }
    }
  }
}

async function writePayload(writer, payload) {
  const chunkSize = 128;
  for (let offset = 0; offset < payload.length; offset += chunkSize) {
    if (offset) await new Promise((resolve) => setTimeout(resolve, 25));
    await writer.write(payload.subarray(offset, offset + chunkSize));
  }
}

async function writeConfiguration(port, payload) {
  await port.open({ baudRate: 115200 });
  try {
    // Deassert the USB-UART reset/boot signals before sending the command.
    await port.setSignals({ dataTerminalReady: false, requestToSend: false }).catch(() => {});
    await new Promise((resolve) => setTimeout(resolve, 700));
    const { readable, writable } = port;
    if (!readable || !writable) {
      throw new ProvisionError("串口已断开，请重新连接板卡。");
    }
    const reader = readable.getReader();
    let writer;
    let timeout;
    try {
      writer = writable.getWriter();
      await Promise.race([
        writePayload(writer, payload).then(() => readReply(reader)),
        new Promise((_, reject) => {
          timeout = setTimeout(() => reject(new ProvisionError(
            "未收到 ESP32 回执。请确认串口、USB 数据线和已烧录的 WOL 固件。"
          )), 8000);
        }),
      ]);
    } finally {
      clearTimeout(timeout);
      writer?.releaseLock();
      await reader.cancel().catch(() => {});
      reader.releaseLock();
    }
  } finally {
    await port.close().catch(() => {});
  }
}

document.getElementById("provision-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (fields.disabled) return;
  let payload;
  try {
    payload = configPayload();
  } catch (error) {
    report(error.message, "error");
    return;
  }
  fields.disabled = true;
  report("请选择 ESP32 对应的串口…");
  try {
    const port = await navigator.serial.requestPort();
    report("正在通过 USB 写入配置…");
    await writeConfiguration(port, payload);
    clearSecrets();
    report("配置已保存，ESP32 正在重启。可返回首页查看网关状态。", "success");
  } catch (error) {
    if (error.name === "NotFoundError") {
      report("尚未选择串口，可重新选择。");
    } else if (error instanceof ProvisionError) {
      report(error.message, "error");
    } else {
      report("串口连接或写入失败。请重新插拔板卡并关闭其他串口程序。", "error");
    }
  } finally {
    payload.fill(0);
    fields.disabled = false;
  }
});

window.addEventListener("pagehide", clearSecrets);
if (!window.isSecureContext || !("serial" in navigator)) {
  report("请在 HTTPS 页面使用桌面版 Chrome 或 Edge。也可以使用 provision.py 配网。", "error");
} else {
  fields.disabled = false;
}
