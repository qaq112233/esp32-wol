#include "lan.h"

#include <WiFi.h>
#include <WiFiUdp.h>
#include <atomic>
#include <mdns.h>
#include <ping/ping_sock.h>
#include <lwip/etharp.h>
#include <lwip/tcpip.h>

namespace {

constexpr size_t batchSize = 6;
constexpr size_t maxDiscoveries = 64;
constexpr uint16_t wolPort = 9;

uint32_t ipv4Number(IPAddress ip) {
  return ntohl(static_cast<uint32_t>(ip));
}

IPAddress ipv4Address(uint32_t value) {
  return IPAddress(htonl(value));
}

bool validMAC(const uint8_t mac[6]) {
  static constexpr uint8_t zero[6] = {};
  return !(mac[0] & 1) && memcmp(mac, zero, 6) != 0;
}

struct ArpQuery {
  ip4_addr_t local;
  ip4_addr_t addresses[batchSize];
  uint8_t macs[batchSize][6];
  size_t count;
  bool request;
  std::atomic<bool> done{true};
} arp;

void runARP(void*) {
  memset(arp.macs, 0, sizeof(arp.macs));
  for (netif* iface = netif_list; iface; iface = iface->next) {
    if (!netif_is_up(iface) || !ip4_addr_cmp(netif_ip4_addr(iface), &arp.local)) {
      continue;
    }
    for (size_t i = 0; i < arp.count; ++i) {
      if (arp.request) {
        etharp_request(iface, &arp.addresses[i]);
        continue;
      }
      eth_addr* ethernet = nullptr;
      const ip4_addr_t* address = nullptr;
      if (etharp_find_addr(iface, &arp.addresses[i], &ethernet, &address) >= 0 && ethernet) {
        memcpy(arp.macs[i], ethernet->addr, 6);
      }
    }
    break;
  }
  arp.done.store(true, std::memory_order_release);
}

// lwIP's ARP table is accessed on its own thread. A late callback keeps ownership
// of the buffer until it finishes, even if the Arduino loop times out waiting.
bool arpBatch(IPAddress local, const uint32_t* targets, size_t count, bool request) {
  if (!arp.done.load(std::memory_order_acquire)) {
    return false;
  }
  arp.local.addr = static_cast<uint32_t>(local);
  arp.count = count;
  arp.request = request;
  for (size_t i = 0; i < count; ++i) {
    arp.addresses[i].addr = htonl(targets[i]);
  }
  arp.done.store(false, std::memory_order_relaxed);
  if (tcpip_try_callback(runARP, nullptr) != ERR_OK) {
    arp.done.store(true, std::memory_order_release);
    return false;
  }
  const uint32_t started = millis();
  while (!arp.done.load(std::memory_order_acquire) && millis() - started < 60) {
    delay(1);
  }
  return arp.done.load(std::memory_order_acquire);
}

struct Probe {
  esp_ping_handle_t handle = nullptr;
  char id[33];
  uint32_t link;
  IPAddress ip;
  uint8_t mac[6];
  std::atomic<bool> replied{false};
  std::atomic<bool> done{false};
} probe;

void pingSuccess(esp_ping_handle_t, void*) {
  probe.replied.store(true, std::memory_order_relaxed);
}

void pingDone(esp_ping_handle_t, void*) {
  probe.done.store(true, std::memory_order_release);
}

void serviceProbe(uint32_t link, bool online) {
  if (!probe.handle || !probe.done.load(std::memory_order_acquire)) {
    return;
  }
  esp_ping_delete_session(probe.handle);
  probe.handle = nullptr;
  if (!online || link != probe.link) {
    return;
  }
  const char* outcome = "no_response";
  if (probe.replied.load(std::memory_order_relaxed)) {
    uint32_t address = ipv4Number(probe.ip);
    const bool matched = arpBatch(WiFi.localIP(), &address, 1, false) &&
                         memcmp(arp.macs[0], probe.mac, 6) == 0;
    outcome = matched ? "online" : "unknown";
  }
  sendResult(probe.id, outcome, link);
}

struct Discovery {
  uint32_t ip;
  uint8_t mac[6];
};

struct Scan {
  bool active;
  char id[33];
  uint32_t link;
  IPAddress local;
  uint32_t mask;
  uint32_t first;
  uint32_t last;
  uint32_t cursor;
  uint32_t startTime;
  uint32_t requestedAt;
  uint32_t batch[batchSize];
  size_t count;
  size_t found;
  int round;
  Discovery results[maxDiscoveries];
} scan;

void addDiscovery(JsonArray devices, const Discovery& item, const char* name = nullptr) {
  char mac[18];
  snprintf(mac, sizeof(mac), "%02X:%02X:%02X:%02X:%02X:%02X",
           item.mac[0], item.mac[1], item.mac[2], item.mac[3], item.mac[4], item.mac[5]);
  JsonObject row = devices.add<JsonObject>();
  row["ip"] = ipv4Address(item.ip).toString();
  row["mac"] = String(mac);
  if (name && strlen(name) <= 63) {
    row["name"] = name;
  }
}

void scanReport(JsonDocument& doc, int progress, const char* outcome = nullptr) {
  doc["op"] = "scan_status";
  doc["id"] = scan.id;
  doc["progress"] = progress;
  if (outcome) {
    doc["outcome"] = outcome;
  }
  sendGateway(doc, scan.link);
}

void finishScan() {
  static bool mdnsReady = mdns_init() == ESP_OK;
  mdns_result_t* hosts = nullptr;
  if (scan.found && mdnsReady &&
      mdns_query_ptr("_workstation", "_tcp", 350, maxDiscoveries, &hosts) == ESP_OK) {
    bool named[maxDiscoveries] = {};
    JsonDocument doc;
    JsonArray chunk = doc["devices"].to<JsonArray>();
    for (mdns_result_t* host = hosts; host; host = host->next) {
      if (!host->hostname) {
        continue;
      }
      for (mdns_ip_addr_t* address = host->addr; address; address = address->next) {
        if (address->addr.type != ESP_IPADDR_TYPE_V4) {
          continue;
        }
        const uint32_t ip = ntohl(address->addr.u_addr.ip4.addr);
        for (size_t i = 0; i < scan.found; ++i) {
          if (!named[i] && scan.results[i].ip == ip) {
            named[i] = true;
            addDiscovery(chunk, scan.results[i], host->hostname);
            if (chunk.size() == batchSize) {
              scanReport(doc, 98);
              chunk.clear();
            }
          }
        }
      }
    }
    if (chunk.size()) {
      scanReport(doc, 98);
    }
  }
  if (hosts) {
    mdns_query_results_free(hosts);
  }
  JsonDocument doc;
  scanReport(doc, 100, "done");
  scan.active = false;
}

void serviceScan(uint32_t link, bool online) {
  if (!scan.active) {
    return;
  }
  if (!online || link != scan.link) {
    scan.active = false;
    return;
  }
  const uint32_t now = millis();
  if (WiFi.localIP() != scan.local || ipv4Number(WiFi.subnetMask()) != scan.mask ||
      now - scan.startTime >= 24000) {
    JsonDocument doc;
    scanReport(doc, 98, "failed");
    scan.active = false;
    return;
  }
  if (scan.count) {
    if (now - scan.requestedAt < 150) {
      return;
    }
    JsonDocument doc;
    JsonArray chunk = doc["devices"].to<JsonArray>();
    if (arpBatch(scan.local, scan.batch, scan.count, false)) {
      for (size_t i = 0; i < scan.count && scan.found < maxDiscoveries; ++i) {
        if (!validMAC(arp.macs[i])) {
          continue;
        }
        bool known = false;
        for (size_t j = 0; j < scan.found; ++j) {
          if (memcmp(arp.macs[i], scan.results[j].mac, 6) == 0) {
            known = true;
            break;
          }
        }
        if (!known) {
          Discovery& item = scan.results[scan.found++];
          item.ip = scan.batch[i];
          memcpy(item.mac, arp.macs[i], 6);
          addDiscovery(chunk, item);
        }
      }
    }
    const unsigned span = scan.last - scan.first + 1;
    const int progress = (scan.round * span + scan.cursor - scan.first) * 95 / (2 * span);
    scanReport(doc, progress);
    scan.count = 0;
    return;
  }
  if (scan.found == maxDiscoveries || (scan.round == 1 && scan.cursor > scan.last)) {
    finishScan();
    return;
  }
  if (scan.cursor > scan.last) {
    ++scan.round;
    scan.cursor = scan.first;
  }
  const uint32_t ownAddress = ipv4Number(scan.local);
  while (scan.count < batchSize && scan.cursor <= scan.last) {
    const uint32_t address = scan.cursor++;
    if (address != ownAddress) {
      scan.batch[scan.count++] = address;
    }
  }
  if (scan.count) {
    arpBatch(scan.local, scan.batch, scan.count, true);
    scan.requestedAt = millis();
  }
}

}  // namespace

bool parseMAC(const char* value, uint8_t mac[6]) {
  if (strlen(value) != 17) {
    return false;
  }
  for (int i = 0; i < 6; ++i) {
    const char a = value[i * 3], b = value[i * 3 + 1];
    if (!isxdigit(static_cast<unsigned char>(a)) || !isxdigit(static_cast<unsigned char>(b)) ||
        (i < 5 && value[i * 3 + 2] != ':')) {
      return false;
    }
    const char digits[] = {a, b, '\0'};
    mac[i] = strtoul(digits, nullptr, 16);
  }
  return validMAC(mac);
}

bool sendMagicPacket(const uint8_t mac[6]) {
  const uint32_t local = ipv4Number(WiFi.localIP());
  const uint32_t mask = ipv4Number(WiFi.subnetMask());
  if (WiFi.status() != WL_CONNECTED || !local || !mask || ~mask < 3) {
    return false;
  }
  uint8_t packet[102];
  memset(packet, 0xff, 6);
  for (size_t i = 1; i <= 16; ++i) {
    memcpy(packet + i * 6, mac, 6);
  }
  WiFiUDP udp;
  return udp.beginPacket(ipv4Address(local | ~mask), wolPort) &&
         udp.write(packet, sizeof(packet)) == sizeof(packet) && udp.endPacket() == 1;
}

void startProbe(const char* id, uint32_t link, const char* ip, const char* mac) {
  IPAddress address;
  const uint32_t local = ipv4Number(WiFi.localIP());
  const uint32_t mask = ipv4Number(WiFi.subnetMask());
  if (!address.fromString(ip) || !local || probe.handle || !parseMAC(mac, probe.mac)) {
    sendResult(id, "unknown", link);
    return;
  }
  const uint32_t target = ipv4Number(address);
  const uint32_t network = local & mask;
  if (!mask || target == local || (target & mask) != network ||
      target == network || target == (local | ~mask)) {
    sendResult(id, "unknown", link);
    return;
  }

  strcpy(probe.id, id);
  probe.link = link;
  probe.ip = address;
  probe.replied.store(false, std::memory_order_relaxed);
  probe.done.store(false, std::memory_order_relaxed);
  esp_ping_config_t config = ESP_PING_DEFAULT_CONFIG();
  config.count = 1;
  config.interval_ms = 650;
  config.timeout_ms = 650;
  ip_addr_set_ip4_u32(&config.target_addr, static_cast<uint32_t>(address));
  esp_ping_callbacks_t callbacks{};
  callbacks.on_ping_success = pingSuccess;
  callbacks.on_ping_end = pingDone;
  if (esp_ping_new_session(&config, &callbacks, &probe.handle) != ESP_OK ||
      esp_ping_start(probe.handle) != ESP_OK) {
    if (probe.handle) {
      esp_ping_delete_session(probe.handle);
      probe.handle = nullptr;
    }
    sendResult(id, "unknown", link);
  }
}

void startScan(const char* id, uint32_t link) {
  scan = {};
  strcpy(scan.id, id);
  scan.link = link;
  scan.local = WiFi.localIP();
  scan.mask = ipv4Number(WiFi.subnetMask());
  const uint32_t local = ipv4Number(scan.local);
  const uint32_t scanMask = max<uint32_t>(scan.mask, 0xffffff00u);
  if (!scan.mask || ~scan.mask < 3 || !local) {
    JsonDocument doc;
    scanReport(doc, 0, "failed");
    return;
  }
  scan.first = max(local & scanMask, (local & scan.mask) + 1);
  scan.last = min(local | ~scanMask, (local | ~scan.mask) - 1);
  scan.cursor = scan.first;
  scan.startTime = millis();
  scan.active = true;
}

void serviceLAN(uint32_t link, bool online) {
  serviceProbe(link, online);
  serviceScan(link, online);
}
