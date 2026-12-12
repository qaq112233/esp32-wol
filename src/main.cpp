#include <Arduino.h>
#include <ArduinoJson.h>
#include <Preferences.h>
#include <WiFi.h>
#include <atomic>
#include <esp_log.h>
#include <esp_websocket_client.h>
#include <sys/time.h>
#include <ctype.h>

#include "lan.h"
#include "relay_ca.h"

namespace {

struct Settings {
  char ssid[33];
  char password[65];
  char url[193];
  char token[65];
} settings;

constexpr char configNamespace[] = "wol-gateway";
constexpr char configKey[] = "cfg-v1";
constexpr uint32_t wifiRetry = 20000;
constexpr uint32_t noClockRetry = 60000;
constexpr int64_t minimumEpoch = 1704067200; // 2024-01-01 UTC

struct Frame {
  uint32_t link;
  uint16_t length;
  char bytes[512];
};

constexpr unsigned queueDepth = 8;
StaticQueue_t frameQueueStorage;
alignas(Frame) uint8_t frameQueueBuffer[queueDepth * sizeof(Frame)];
QueueHandle_t frameQueue;
Frame incoming;

esp_websocket_client_handle_t client = nullptr;
std::atomic<uint32_t> linkGeneration{0};
std::atomic<bool> socketStopped{false};
uint32_t readyLink = 0;
bool configured = false;
bool clockStarted = false;
bool wifiOnline = false;
uint32_t lastWiFiRetry = 0;
uint32_t lastClockAttempt = 0;
uint32_t lastSocketStart = 0;
bool socketTried = false;
char authorization[96];

int64_t unixMilliseconds() {
  timeval now;
  gettimeofday(&now, nullptr);
  return static_cast<int64_t>(now.tv_sec) * 1000 + now.tv_usec / 1000;
}

bool asciiHex(const char* value, size_t size) {
  return strlen(value) == size && strspn(value, "0123456789abcdefABCDEF") == size;
}

bool validDeviceToken(const char* token) {
  const size_t length = strlen(token);
  return length >= 16 && length <= 64 &&
         strspn(token, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_.~") == length;
}

bool validEndpoint(const char* url) {
  const size_t length = strlen(url);
  if (length <= 9 || strncmp(url, "wss://", 6) != 0 || strcmp(url + length - 3, "/ws") != 0) {
    return false;
  }
  const char* host = url + 6;
  const char* slash = url + length - 3;
  const char* port = strchr(host, ':');
  const char* hostEnd = port ? port : slash;
  if (hostEnd == host || hostEnd >= url + length || hostEnd > slash ||
      host[0] == '.' || hostEnd[-1] == '.') {
    return false;
  }
  for (const char* p = host; p < hostEnd; ++p) {
    if (!isalnum(static_cast<unsigned char>(*p)) && *p != '.' && *p != '-') {
      return false;
    }
  }
  if (port) {
    char* end = nullptr;
    if (!isdigit(static_cast<unsigned char>(port[1]))) {
      return false;
    }
    const long number = strtol(port + 1, &end, 10);
    if (end != slash || number < 1 || number > 65535) {
      return false;
    }
  }
  return true;
}

bool validSettings(const Settings& value) {
  const size_t length = strlen(value.password);
  return value.ssid[0] && (length == 0 || (length >= 8 && length <= 63) ||
                           asciiHex(value.password, 64)) &&
         validEndpoint(value.url) && validDeviceToken(value.token);
}

bool loadSettings() {
  Preferences nvs;
  if (!nvs.begin(configNamespace, true)) {
    return false;
  }
  if (nvs.getBytesLength(configKey) != sizeof(Settings) ||
      nvs.getBytes(configKey, &settings, sizeof(Settings)) != sizeof(Settings)) {
    return false;
  }
  return settings.ssid[sizeof(settings.ssid) - 1] == '\0' &&
         settings.password[sizeof(settings.password) - 1] == '\0' &&
         settings.url[sizeof(settings.url) - 1] == '\0' &&
         settings.token[sizeof(settings.token) - 1] == '\0' &&
         validSettings(settings);
}

template <size_t N>
bool copyField(char (&destination)[N], JsonVariantConst value) {
  const JsonString field = value.as<JsonString>();
  if (field.isNull() || field.size() >= N || strlen(field.c_str()) != field.size()) {
    return false;
  }
  memcpy(destination, field.c_str(), field.size() + 1);
  return true;
}

void exportLegacy(Stream& port) {
  JsonDocument doc;
  JsonArray devices = doc.to<JsonArray>();
  Preferences nvs;
  if (nvs.begin("wol", true)) {
    const unsigned count = min<uint32_t>(nvs.getUInt("count", 0), 10);
    for (unsigned i = 0; i < count; ++i) {
      JsonObject row = devices.add<JsonObject>();
      row["name"] = nvs.getString((String("n") + i).c_str(), "");
      row["mac"] = nvs.getString((String("m") + i).c_str(), "");
    }
  }
  port.print("WOL_LEGACY ");
  serializeJson(doc, port);
  port.println();
}

void provision(Stream& port, const char* line) {
  if (strcmp(line, "export-legacy") == 0) {
    exportLegacy(port);
    return;
  }
  JsonDocument doc;
  Settings next{};
  if (deserializeJson(doc, line, DeserializationOption::NestingLimit(3)) ||
      !copyField(next.ssid, doc["ssid"]) || !copyField(next.password, doc["password"]) ||
      !copyField(next.url, doc["url"]) || !copyField(next.token, doc["token"]) || !validSettings(next)) {
    port.println("WOL_ERROR invalid configuration");
    return;
  }
  Preferences nvs;
  if (!nvs.begin(configNamespace, false) || nvs.putBytes(configKey, &next, sizeof(next)) != sizeof(next)) {
    port.println("WOL_ERROR could not save configuration");
    return;
  }
  nvs.end();
  port.println("WOL_CONFIGURED");
  port.flush();
  delay(200);
  ESP.restart();
}

struct SerialInput {
  char line[1024];
  size_t length = 0;
  bool oversized = false;

  void service(Stream& port) {
    for (unsigned i = 0; i < 128 && port.available() > 0; ++i) {
      const char byte = port.read();
      if (byte == '\n') {
        if (oversized) {
          port.println("WOL_ERROR configuration is too long");
        } else if (length) {
          line[length] = '\0';
          provision(port, line);
        }
        memset(line, 0, length);
        length = 0;
        oversized = false;
      } else if (byte != '\r' && !oversized) {
        if (length < sizeof(line) - 1) {
          line[length++] = byte;
        } else {
          oversized = true;
        }
      }
    }
  }
};

SerialInput usbInput;
SerialInput uartInput;

void logLine(const char* message) {
  if (Serial) {
    Serial.println(message);
  }
  Serial0.println(message);
}

void socketEvent(void*, esp_event_base_t, int32_t event, void* value) {
#if defined(CONFIG_IDF_TARGET_ESP32C6)
  constexpr auto stoppedEvent = WEBSOCKET_EVENT_FINISH;
#else
  constexpr auto stoppedEvent = WEBSOCKET_EVENT_CLOSED;
#endif
  if (event == WEBSOCKET_EVENT_CONNECTED || event == WEBSOCKET_EVENT_DISCONNECTED ||
      event == WEBSOCKET_EVENT_CLOSED || event == stoppedEvent) {
    linkGeneration.fetch_add(1, std::memory_order_acq_rel);
    incoming.length = 0;
    if (event == stoppedEvent) {
      socketStopped.store(true, std::memory_order_release);
    }
    return;
  }
  if (event != WEBSOCKET_EVENT_DATA) {
    return;
  }
  const auto& frame = *static_cast<esp_websocket_event_data_t*>(value);
  if (frame.op_code != 0x1 || frame.payload_len <= 0 || frame.payload_len >= sizeof(incoming.bytes) ||
      frame.payload_offset < 0 || frame.data_len <= 0 ||
      frame.payload_offset + frame.data_len > frame.payload_len) {
    return;
  }
  if (frame.payload_offset == 0) {
    incoming.length = 0;
    incoming.link = linkGeneration.load(std::memory_order_acquire);
  }
  if (frame.payload_offset != incoming.length) {
    return;
  }
  memcpy(incoming.bytes + incoming.length, frame.data_ptr, frame.data_len);
  incoming.length += frame.data_len;
  if (incoming.length == frame.payload_len) {
    xQueueSend(frameQueue, &incoming, 0);
    incoming.length = 0;
  }
}

void startSocket() {
  socketTried = true;
  lastSocketStart = millis();
  esp_websocket_client_config_t config{};
  config.uri = settings.url;
  config.cert_pem = relayCA;
  config.headers = authorization;
  config.buffer_size = 1024;
  config.task_stack = 6144;
  config.ping_interval_sec = 10;
  config.pingpong_timeout_sec = 20;
#if defined(CONFIG_IDF_TARGET_ESP32C6)
  config.enable_close_reconnect = true;
#endif
  client = esp_websocket_client_init(&config);
  if (!client) {
    return;
  }
  if (esp_websocket_register_events(client, WEBSOCKET_EVENT_ANY, socketEvent, nullptr) != ESP_OK ||
      esp_websocket_client_start(client) != ESP_OK) {
    esp_websocket_client_destroy(client);
    client = nullptr;
  }
}

struct WakeReceipt {
  char id[33];
  uint32_t recordedAt;
  bool sent;
};

void runWake(const char* id, const char* value, uint32_t link) {
  static WakeReceipt receipts[64];
  uint8_t mac[6];
  if (!parseMAC(value, mac)) {
    sendResult(id, "rejected", link);
    return;
  }
  const uint32_t now = millis();
  WakeReceipt* available = nullptr;
  for (auto& receipt : receipts) {
    if (receipt.id[0] && now - receipt.recordedAt <= 15000) {
      if (strcmp(receipt.id, id) == 0) {
        sendResult(id, receipt.sent ? "sent" : "failed", link);
        return;
      }
    } else if (!available) {
      available = &receipt;
    }
  }
  if (!available) {
    sendResult(id, "rejected", link);
    return;
  }
  strcpy(available->id, id);
  available->recordedAt = now;
  available->sent = sendMagicPacket(mac);
  sendResult(id, available->sent ? "sent" : "failed", link);
}

void receiveFrame(const Frame& frame) {
  if (!client || !wifiOnline || !esp_websocket_client_is_connected(client) ||
      frame.link != linkGeneration.load(std::memory_order_acquire)) {
    return;
  }
  JsonDocument doc;
  if (deserializeJson(doc, frame.bytes, frame.length, DeserializationOption::NestingLimit(4))) {
    return;
  }
  const char* op = doc["op"] | "";
  if (strcmp(op, "ready") == 0) {
    readyLink = frame.link;
    logLine("WOL gateway connected");
    return;
  }
  if (readyLink != frame.link) {
    return;
  }
  const char* id = doc["id"] | "";
  if (!asciiHex(id, 32)) {
    return;
  }
  const int64_t expires = doc["expires_at"] | static_cast<int64_t>(0);
  const int64_t now = unixMilliseconds();
  if (now < minimumEpoch * 1000 || expires <= now || expires - now > 6500) {
    if (strcmp(op, "scan") == 0) {
      JsonDocument status;
      status["op"] = "scan_status";
      status["id"] = id;
      status["outcome"] = "failed";
      status["progress"] = 0;
      sendGateway(status, frame.link);
    } else {
      sendResult(id, "rejected", frame.link);
    }
    return;
  }
  if (strcmp(op, "wake") == 0) {
    runWake(id, doc["mac"] | "", frame.link);
  } else if (strcmp(op, "probe") == 0) {
    startProbe(id, frame.link, doc["ip"] | "", doc["mac"] | "");
  } else if (strcmp(op, "scan") == 0) {
    startScan(id, frame.link);
  }
}

}  // namespace

bool sendGateway(const JsonDocument& message, uint32_t link) {
  if (!client || !wifiOnline || readyLink != link ||
      link != linkGeneration.load(std::memory_order_acquire) ||
      !esp_websocket_client_is_connected(client)) {
    return false;
  }
  char payload[1024];
  const size_t length = measureJson(message);
  if (length >= sizeof(payload)) {
    return false;
  }
  serializeJson(message, payload, sizeof(payload));
  return esp_websocket_client_send_text(client, payload, length, pdMS_TO_TICKS(200)) == static_cast<int>(length);
}

void sendResult(const char* id, const char* outcome, uint32_t link) {
  JsonDocument doc;
  doc["op"] = "result";
  doc["id"] = id;
  doc["outcome"] = outcome;
  sendGateway(doc, link);
}

void setup() {
  constexpr size_t serialBufferSize = sizeof(usbInput.line) + 128;
  Serial.setRxBufferSize(serialBufferSize);
  Serial0.setRxBufferSize(serialBufferSize);
  Serial.begin(115200);
  Serial0.begin(115200);
  frameQueue = xQueueCreateStatic(queueDepth, sizeof(Frame), frameQueueBuffer, &frameQueueStorage);
  esp_log_level_set("TRANSPORT_WS", ESP_LOG_ERROR);
  configured = loadSettings();
  if (configured) {
    snprintf(authorization, sizeof(authorization), "Authorization: Bearer %s\r\n", settings.token);
    WiFi.persistent(false);
    WiFi.mode(WIFI_STA);
    WiFi.setAutoReconnect(true);
    WiFi.begin(settings.ssid, settings.password);
    lastWiFiRetry = millis();
  }
  enableLoopWDT();
  logLine(configured ? "WOL starting" : "WOL waiting for USB configuration");
}

void loop() {
  usbInput.service(Serial);
  uartInput.service(Serial0);
  if (!configured) {
    delay(15);
    return;
  }
  const uint32_t now = millis();
  if (socketStopped.exchange(false, std::memory_order_acq_rel) && client) {
    esp_websocket_client_destroy(client);
    client = nullptr;
    readyLink = 0;
    lastSocketStart = now;
  }
  const bool connected = WiFi.status() == WL_CONNECTED;
  if (wifiOnline != connected) {
    wifiOnline = connected;
    logLine(connected ? "WOL Wi-Fi connected" : "WOL Wi-Fi disconnected");
    lastWiFiRetry = now;
  }
  if (!connected && now - lastWiFiRetry >= wifiRetry) {
    lastWiFiRetry = now;
    WiFi.reconnect();
  }
  if (connected) {
    if (!clockStarted || (time(nullptr) < minimumEpoch && now - lastClockAttempt >= noClockRetry)) {
      configTime(0, 0, "ntp.aliyun.com", "time.cloudflare.com", "pool.ntp.org");
      clockStarted = true;
      lastClockAttempt = now;
    }
    if (!client && time(nullptr) >= minimumEpoch && (!socketTried || now - lastSocketStart >= 10000)) {
      startSocket();
    }
  }
  Frame frame;
  for (unsigned i = 0; i < 2 && xQueueReceive(frameQueue, &frame, 0) == pdTRUE; ++i) {
    receiveFrame(frame);
  }
  const uint32_t link = linkGeneration.load(std::memory_order_acquire);
  serviceLAN(link, wifiOnline && client && readyLink == link && esp_websocket_client_is_connected(client));
  delay(5);
}
