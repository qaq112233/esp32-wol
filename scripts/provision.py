#!/usr/bin/env python3
"""Configure the WOL gateway over its USB serial port."""

import argparse
import getpass
import json
import re
import sys
import time
from urllib.parse import urlsplit

import serial


def config_line(url):
    if not re.fullmatch(r"wss://[a-zA-Z0-9.-]+(?::[0-9]{1,5})?/ws", url):
        raise ValueError("地址格式应为 wss://你的域名/ws")
    endpoint = urlsplit(url)
    if endpoint.port == 0 or endpoint.hostname.startswith(".") or endpoint.hostname.endswith("."):
        raise ValueError("请输入有效的域名和端口")
    ssid = input("Wi-Fi 名称（SSID）: ")
    password = getpass.getpass("Wi-Fi 密码: ")
    token = getpass.getpass("WOL_DEVICE_TOKEN: ")
    if not 1 <= len(ssid.encode()) <= 32 or "\0" in ssid:
        raise ValueError("SSID 需要 1 至 32 字节")
    length = len(password.encode())
    if "\0" in password or (length and not 8 <= length <= 63 and not re.fullmatch(r"[0-9A-Fa-f]{64}", password)):
        raise ValueError("Wi-Fi 密码需要 8 至 63 字节、64 位十六进制预共享密钥，或留空")
    if not re.fullmatch(r"[A-Za-z0-9._~-]{16,64}", token):
        raise ValueError("设备令牌应为 16 至 64 个字符，仅允许英文字母、数字和 -_.~")
    message = json.dumps(
        {"ssid": ssid, "password": password, "url": url, "token": token},
        ensure_ascii=False,
    ).encode()
    if len(url) > 192 or len(message) > 1023:
        raise ValueError("配置过长")
    return message


def exchange(port_name, command):
    with serial.Serial(baudrate=115200, timeout=0.3, write_timeout=2) as port:
        port.port = port_name
        port.dtr = False
        port.rts = False
        port.open()
        time.sleep(0.7)
        port.reset_input_buffer()
        payload = b"\n" + command + b"\n"
        chunk_size = 128
        for offset in range(0, len(payload), chunk_size):
            if offset:
                time.sleep(0.025)
            port.write(payload[offset:offset + chunk_size])
        port.flush()
        deadline = time.monotonic() + 8
        pending = bytearray()
        while time.monotonic() < deadline:
            pending.extend(port.read_until(size=4096))
            if not pending.endswith(b"\n"):
                if len(pending) > 4096:
                    pending.clear()
                continue
            line = pending.decode(errors="replace").strip()
            pending.clear()
            if line == "WOL_CONFIGURED":
                print("配置已保存，ESP32 正在重新启动。")
                return
            if line.startswith("WOL_LEGACY "):
                devices = json.loads(line.removeprefix("WOL_LEGACY "))
                print(json.dumps(devices, ensure_ascii=False, indent=2))
                return
            if line.startswith("WOL_ERROR"):
                raise ValueError(line)
    raise ValueError("未收到 ESP32 回执，请确认串口、固件与连线，并关闭串口监视器")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("port", help="串口，例如 /dev/ttyACM0 或 COM5")
    operation = parser.add_mutually_exclusive_group(required=True)
    operation.add_argument("--url", help="公网 WSS 地址")
    operation.add_argument("--export-legacy", action="store_true", help="导出旧固件保存在 NVS 中的电脑列表")
    args = parser.parse_args()
    try:
        line = b"export-legacy" if args.export_legacy else config_line(args.url)
        exchange(args.port, line)
    except (ValueError, OSError, KeyboardInterrupt) as error:
        print(str(error) or "已取消", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
