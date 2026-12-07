#pragma once

#include <Arduino.h>
#include <ArduinoJson.h>

bool sendGateway(const JsonDocument& message, uint32_t link);
void sendResult(const char* id, const char* outcome, uint32_t link);

bool parseMAC(const char* value, uint8_t mac[6]);
bool sendMagicPacket(const uint8_t mac[6]);
void startProbe(const char* id, uint32_t link, const char* ip, const char* mac);
void startScan(const char* id, uint32_t link);
void serviceLAN(uint32_t link, bool online);
