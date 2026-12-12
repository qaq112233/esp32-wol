# ESP32 远程唤醒

从浏览器选择办公室的电脑，由局域网里的 ESP32 发送 Wake-on-LAN Magic Packet。ESP32 主动连接公网中继，办公室路由器无需开放入站端口。默认板型是 **4 MB ESP32-C3**，同时支持 ESP32-S3 和 ESP32-C6。

```mermaid
flowchart LR
    Web["浏览器"] -->|HTTPS| Proxy["OpenResty / Nginx"]
    Proxy --> Relay["Go 中继"]
    ESP["办公室 ESP32"] -->|主动建立 WSS| Proxy
    ESP -->|UDP 9| PC["办公室电脑"]
    Relay --- Data["持久化 state.json"]
```

## 1. 在公网服务器部署

准备一个指向服务器的域名，以及该域名的 TLS 证书与完整证书链。固件内置 Let's Encrypt 的 ISRG Root X1 和 X2。使用其他 CA 时，见下方自定义证书说明。保持公网服务器时钟同步。

### 使用 Docker Compose 部署

服务端支持单文件配置：环境变量直接写在 `compose.yaml` 中，数据存放在同目录下的 `data/`，不需要创建 `.env` 或 Docker 命名卷。旧版命名卷部署请先按[迁移说明](#从旧版-env-和命名卷迁移)备份数据。

使用 GHCR 上已构建的 amd64 或 arm64 镜像时，在独立部署目录下载 [Compose 文件](deploy/compose.yaml)，或直接保存下面的内容。不要覆盖已填写密码的配置文件。

```sh
umask 077
curl -fsSLo compose.yaml https://raw.githubusercontent.com/qaq112233/esp32-wol/main/deploy/compose.yaml
chmod 600 compose.yaml
openssl rand -hex 16 # 可选：生成设备令牌
```

```yaml
services:
  wol:
    image: ghcr.io/qaq112233/esp32-wol:latest
    restart: unless-stopped
    environment:
      WOL_LISTEN: ':8080'
      WOL_DATA_DIR: /data
      # 公网 HTTPS 地址，结尾不要加斜杠。
      WOL_PUBLIC_ORIGIN: 'https://wol.example.com'
      # 网页密码：至少 8 个字符（最多 256 字节）。
      WOL_PASSWORD: ''
      # 设备令牌：16 至 64 个 URL-safe 字符，建议 openssl rand -hex 16。
      WOL_DEVICE_TOKEN: ''
      # 可选：每个来源 IP 每 5 分钟最多登录尝试次数；0 关闭。
      WOL_LOGIN_IP_LIMIT: '30'
      # 可选：全局每分钟最多登录尝试次数；0 关闭，避免共享额度被耗尽。
      WOL_LOGIN_GLOBAL_LIMIT: '0'
      # 可选：中继实际看到的反代 TCP 对端 IP；否则同一代理共享 IP 额度。
      WOL_TRUSTED_PROXY: ''
    ports:
      # 仅绑定宿主机回环地址；修改宿主机端口时只改前一个 8080。
      - '127.0.0.1:8080:8080'
    volumes:
      # 启动前按 README 创建 ./data，并授予 UID/GID 65532:65532 写权限。
      - ./data:/data
    read_only: true
    cap_drop:
      - ALL
    security_opt:
      - no-new-privileges:true
    logging:
      options:
        max-size: '10m'
        max-file: '3'
```

在 `compose.yaml` 的 `environment` 中填写配置。

| 字段 | 值 |
| --- | --- |
| `WOL_PUBLIC_ORIGIN` | 浏览器使用的完整来源，例如 `https://wol.example.com`，末尾省略斜杠 |
| `WOL_PASSWORD` | 网页共享密码，至少 8 个字符，最多 256 字节，首尾不能有空白；不限制字符种类，建议使用强密码 |
| `WOL_DEVICE_TOKEN` | ESP32 专用令牌，16 至 64 个字符，只允许英文字母、数字及 `-_.~`，必须不同于网页密码；建议使用随机生成的 32 字符或更长令牌 |
| `WOL_LOGIN_IP_LIMIT` | 可选，每来源 IP 每 5 分钟最多登录尝试次数，默认 `30`，设为 `0` 禁用 |
| `WOL_LOGIN_GLOBAL_LIMIT` | 可选，全局每分钟最多登录尝试次数，默认 `0`（禁用），可按需设为正整数 |
| `WOL_TRUSTED_PROXY` | 可选。填写中继实际看到的单个反代 TCP 对端 IP，启用基于 `X-Real-IP` 的每来源限速 |

两项登录限速可分别配置；省略或留空时使用默认值。全局限速默认关闭，避免其他来源耗尽全局额度使正常用户无法登录。若开启单 IP 限速，请正确配置可信反向代理，使服务端获得真实客户端 IP；否则同一代理（或同一 NAT）后的用户会共享额度，可按需放宽或将单 IP 限速设为 `0`。关闭限速并不能防止流量型 DoS，也会增加密码猜测风险。

**旧固件兼容：** 现有 64 位十六进制设备令牌仍可使用，不必重新配网。若使用新的较短或非十六进制令牌，先升级支持新格式的中继及 ESP32 固件，再用相同令牌重新配网。Wi-Fi 密码规则不变。

修改宿主机端口时，在 `ports` 的 `127.0.0.1:8080:8080` 中只修改前一个 `8080`，后一个仍为容器内端口，与 `WOL_LISTEN` 一致。反代上游也要同步修改。

**配置文件包含密码和令牌，不要将填入真实凭据的文件提交到 Git。** 镜像使用非 root 用户 `65532:65532`，普通 rootful Docker 部署须在首次启动前初始化数据目录（已是 root 时可省略 `sudo`）：

```sh
sudo install -d -m 0700 -o 65532 -g 65532 ./data
docker compose pull
docker compose up -d
```

不要直接依赖 Docker 自动创建目录，否则可能因所有者为 root 导致中继无法写入。使用 rootless Docker 或 userns-remap 时，请按实际 UID/GID 映射调整宿主机目录权限。

如需从源码构建，在项目根目录使用仓库自带的 [源码构建配置](compose.yaml)，同样填写配置并初始化数据目录，再运行：

```sh
docker compose up -d --build
```

### 健康检查和 HTTPS 反代

启动后检查中继是否返回 HTTP `204`。如果修改了 Compose 的宿主机端口，将命令中的 `8080` 替换为实际端口。

```sh
curl -fsS -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/healthz
```

把反向代理配置放到 OpenResty 或 Nginx 的 `http {}` 配置范围内。替换域名、证书路径和上游端口，然后执行 `openresty -t` 或 `nginx -t` 检查并重载。保留 `/ws` 的 Upgrade、Connection 和 Host 转发配置。公网访问使用 443，80 用于跳转。Compose 将中继端口绑定到宿主机的 `127.0.0.1`。 [反向代理示例](deploy/nginx.conf)

示例以反代运行在宿主机为前提。如果反代也在 Docker 中，可让它加入中继的 Docker 网络，将两处反代上游改为 `http://wol:8080`，并移除 Compose 的 `ports` 映射。使用真实来源 IP 限速时，将代理的 TCP 对端地址填入 `WOL_TRUSTED_PROXY`，由反代覆盖 `X-Real-IP`。留空时，同一个代理后的访问共享该来源的登录额度。

## 2. 编译、烧录和配置 ESP32

开发机建议使用 Python 3.12 和 PlatformIO 6.2。烧录前确认手中板卡的芯片与 Flash 容量。

| 构建环境 | 板型 | Flash | esptool 芯片参数 |
| --- | --- | --- | --- |
| `esp32-c3`（默认） | ESP32-C3-DevKitM-1 | 4 MB | `esp32c3` |
| `esp32-s3` | ESP32-S3-DevKitC-1-N8 | 8 MB | `esp32s3` |
| `esp32-c6` | ESP32-C6-DevKitM-1 | 4 MB | `esp32c6` |

### 浏览器 USB 烧录

已部署本版服务端时，可直接用桌面 Chrome 或 Edge 打开 HTTPS 首页，点击「固件烧录」（`/flash`）。无需安装 Python，也无需部署 GitHub Pages。

1. 选择板型和版本。已有本项目固件、分区表相同且从 app0 启动时，选择「升级」保留配置。新板选择「首次安装」，**这会清除 Wi-Fi、中继配置和旧版电脑列表**。
2. 点击「下载所选固件」，从 GitHub 保存 `.bin`。回到烧录页，选择刚下载的文件。浏览器会核对 GitHub Release 提供的 SHA-256 和镜像头。
3. 用 USB 数据线连接板卡，关闭串口监视器，点击「连接 ESP32 并烧录」。核对检测到的芯片、Flash 容量和写入地址后确认。烧录过程中保持供电，不要关闭页面。
4. 首次安装后点击「继续 USB 配网」。保留配置升级后可直接返回首页等待网关上线。

浏览器只向 GitHub API 查询公开版本信息，下载链接直接指向 [GitHub Releases](https://github.com/qaq112233/esp32-wol/releases)。固件由浏览器从本地读取，不经过 Go 服务端。遇到 API 限流时，可在「全部版本」手动下载、核对校验清单后选择「本地自定义固件」。自定义镜像需要与对应板型的分区布局一致并带有应用 SHA-256，内置校验只能检查完整性，请自行确认文件来源。

### 从源码编译

C6 使用支持该芯片的 Arduino 3.3 工具链，并从 Espressif 组件仓库获取 WebSocket 客户端 1.5.0。PlatformIO 会按环境下载对应依赖。C6 使用 `min_spiffs` 分区布局，为应用留出更多空间。 [Espressif WebSocket 客户端](https://components.espressif.com/components/espressif/esp_websocket_client/versions/1.5.0)

```sh
python -m pip install platformio==6.2.0
pio device list
pio run -e esp32-c6
pio run -e esp32-c6 -t upload --upload-port /dev/ttyACM0
```

把环境名和端口换成实际设备。Native USB CDC 和板载 USB 转 UART 均可用于配置，串口可能显示为 `/dev/ttyACM0`、`/dev/ttyUSB0` 或 Windows 的 `COM5`。首次无法自动进入下载模式时，按住 BOOT，按下并松开 RESET/EN，再松开 BOOT 后重试烧录。

### 使用预编译固件

从 [GitHub Releases](https://github.com/qaq112233/esp32-wol/releases) 或 GitHub Actions 下载对应板型的镜像，用随附的 `SHA256SUMS-*.txt` 核对文件。以下命令以 C6 为例，其他板型请同时替换芯片参数、文件名和串口。

| 使用场景 | 镜像 | 起始地址 | 对配置的影响 |
| --- | --- | --- | --- |
| 已安装本项目，板型和分区表不变，当前从 app0 启动 | `*-app.bin` | `0x10000` | 仅更新应用，保留 NVS |
| 新板首次烧录或有意重置 | `*-factory-ERASES-NVS.bin` | `0x0` | **清除 NVS，需重新配网** |

**保留配置升级**时，请勿执行全片擦除。若使用其他分区表或已切换 OTA 分区，请先确认应用分区地址和启动槽。

```sh
python -m pip install esptool==4.11.0
python -m esptool --chip esp32c6 --port /dev/ttyACM0 write_flash 0x10000 wol-esp32-c6-app.bin
```

**首次烧录**时才使用下面的整包命令。整包（包括旧的 `*-full.bin`）会覆盖 `0x9000` 至 `0xDFFF` 的 NVS，清除 Wi-Fi、中继配置和旧版电脑列表。迁移前请先备份。

```sh
python -m pip install esptool==4.11.0
python -m esptool --chip esp32c6 --port /dev/ttyACM0 write_flash 0x0 wol-esp32-c6-factory-ERASES-NVS.bin
```

### 浏览器 USB 配网

烧录后，用 USB 数据线连接板卡并关闭串口监视器。用桌面版 Chrome 或 Edge 打开中继的 HTTPS 首页，点击 **网关配网**（`/provision`）。填入 2.4 GHz Wi-Fi 名称、密码和服务端的 `WOL_DEVICE_TOKEN`，确认中继 WSS 地址后点击「选择串口并写入」。

页面由 Go 中继提供，浏览器使用 Web Serial 直接把配置写给本机 USB 串口。Wi-Fi 密码和设备令牌留在浏览器与板卡之间。ESP32 确认写入 NVS 后会重启，可以返回首页查看网关是否上线。已有支持 USB 串口配网的固件也可以使用该页面；旧固件仍只接受 64 位十六进制设备令牌。

### 命令行配网

也可以用 Python 脚本通过同一个串口协议配置，也适用于浏览器无法访问串口的场景。

```sh
python scripts/provision.py /dev/ttyACM0 --url wss://wol.example.com/ws
```

更换路由器或令牌时重新配网。若板卡已连 Wi-Fi 但迟迟不上线，可用 `pio device monitor --port /dev/ttyACM0` 查看串口日志，并检查 2.4 GHz 网络的 DNS、UDP 123 时间同步、证书全链、WSS 转发和令牌。

**自定义 CA。** 在本地创建 `src/ca_override.h`，用 PEM 格式的受信根 CA 替换内置根证书后重新烧录。客户端仍会检查证书链、有效期和域名。该文件已加入 Git 忽略规则。

```cpp
#pragma once
static constexpr char relayCA[] = R"PEM(-----BEGIN CERTIFICATE-----
在这里放入实际根 CA 的 PEM 正文
-----END CERTIFICATE-----
)PEM";
```

## 3. 添加电脑并唤醒

1. 在 BIOS/UEFI 启用 Wake-on-LAN 或 PCIe 唤醒，在操作系统的有线网卡中启用 Magic Packet 唤醒。部分机器在关机时会切断网卡供电，可先从睡眠状态验证。ESP32 所在的 Wi-Fi 需要能与目标有线网段交换广播，访客网络或 AP 隔离可能影响发送。
2. 用共享密码登录。点击「添加电脑」填写名称和**有线网卡**的 MAC，或从「局域网扫描」选择已有结果。扫描分批发送 ARP 查询，在有 mDNS 工作站记录时补充主机名。扫描最多返回 64 台设备，搜索范围是 ESP32 所在子网中的本地 /24 范围或更小子网。关机的电脑可手动添加。
3. 如要显示在线状态，填写电脑 IPv4 并建议在路由器做 DHCP 地址保留。ESP32 通过 ICMP 响应和 ARP MAC 匹配确认「在线」。防火墙可能拦截 ICMP，这时页面显示「未响应」。未填 IP、探测数据过期或网关不在线时显示「未知」。
4. 点击「远程开机」。只有 ESP32 确认 UDP 已发送，网页才显示「唤醒包已发送」。填写 IP 的电脑会在约 3 秒后优先复查，随后在约一分钟内继续尝试，探测到响应后显示「在线」。

所有登录者共享同一份最多 64 台的电脑列表。改名、地址修改和删除在服务器上持久化，其他打开的浏览器会自动刷新。管理操作在板卡离线时仍可使用。唤醒记录保存最近 30 天内的最多 200 条，记录时间、目标名称和结果。页面支持浅色和深色模式。

## 4. 备份、迁移与升级

### 备份与恢复

备份部署目录中的 `compose.yaml` 与 `data/` 即可，后者包含持久化的 `state.json`。建议停止中继后备份，避免写入期间的数据变化。备份中含密码和设备令牌，应限制读取权限。

```sh
umask 077
mkdir -p backup
chmod 700 backup
docker compose stop wol
sudo tar -czf - compose.yaml data > backup/wol.tar.gz
docker compose up -d
```

迁移到新服务器时，在新的部署目录恢复备份，再启动中继。若目标已有数据，请先备份，不要直接覆盖。

```sh
sudo tar -xzf backup/wol.tar.gz
sudo chown "$(id -u):$(id -g)" ./compose.yaml
sudo chown 65532:65532 ./data ./data/state.json
sudo chmod 700 ./data
sudo chmod 600 ./data/state.json ./compose.yaml
docker compose up -d
```

### 从旧版 .env 和命名卷迁移

对于仍使用 `.env` 和 `wol-data` 命名卷的部署，在原部署目录中、替换旧 Compose 配置之前，停止中继并导出数据。不要运行 `docker compose down -v`，也不要删除旧卷。

```sh
umask 077
mkdir -p backup
chmod 700 backup
docker compose stop wol
cp .env backup/wol.env
cp compose.yaml backup/compose.old.yaml
docker compose cp wol:/data/state.json backup/state.json
```

确认备份成功后，将 Compose 文件替换为新版，把旧 `.env` 中的域名、密码、设备令牌和可选可信代理 IP 填入 `environment`，原宿主机端口填入 `ports`。在尚无新数据的目录中恢复旧状态：

```sh
sudo install -d -m 0700 -o 65532 -g 65532 ./data
sudo install -m 0600 -o 65532 -g 65532 backup/state.json ./data/state.json
chmod 600 compose.yaml
docker compose up -d
```

确认设备列表和历史记录正常后，旧 `.env` 文件与命名卷可按需清理；验证前请保留。升级 Compose 文件时也要保留本地填写的配置。

服务端常规升级先备份。使用预构建镜像时，依次运行 `docker compose pull` 和 `docker compose up -d`。从源码构建时，更新仓库后运行 `docker compose up -d --build`。服务器重启后 ESP32 会自动重新连接，浏览器需要再次登录。

固件升级请按[预编译固件说明](#使用预编译固件)确认分区，使用 `*-app.bin` 保留配置。整包会清除配置。

## 5. 持续集成与发布

GitHub Actions 按改动路径运行。固件代码或 PlatformIO 配置变化时，构建 C3、S3 和 C6，推送 `firmware-v*` 标签后发布固件和校验值。服务端或镜像构建文件变化时，测试并编译 Linux amd64 和 arm64 的 Go 二进制。推送到 `main` 或推送 `server-v*` 标签时，工作流把对应的二进制打包成 GHCR 多架构镜像。可在 Actions 页面独立手动运行两条工作流。服务端镜像名为 `ghcr.io/qaq112233/esp32-wol`，`main` 的构建发布 `latest` 和提交 SHA 标签，服务端版本构建发布对应的 `server-v*` 标签。

新增 ESP32 板型时，添加一个 PlatformIO 构建环境，再在 [固件工作流](.github/workflows/firmware.yml) 的矩阵中登记环境名、芯片参数和 Flash 容量。

浏览器烧录使用乐鑫 [esptool-js](https://github.com/espressif/esptool-js)。Go 直接嵌入预压缩的 `server/templates/esptool.js.gz`，依赖许可随脚本一起分发。常规编译无需 Node.js。更新烧录库时，在 `scripts/flasher` 运行 `npm ci` 和 `npm run build`，将更新后的依赖锁文件和压缩包一并提交。新增板型还需同步更新烧录页的板型、芯片 ID 和 app0 分区容量。

**从上游旧版迁移。** 新版网关和中继需要配套升级。旧版电脑列表在原板卡 NVS，可升级前记录旧网页的名称与 MAC。如果原板卡已经刷了新版但 NVS 仍在，运行 `python scripts/provision.py /dev/ttyACM0 --export-legacy` 导出旧列表。随后在新版网页重新添加。新版统一由服务端保存电脑，配置改由 USB 串口完成。请生成新的共享密码和设备令牌。

## 实现与上游审查

上游采用 Arduino ESP32、Go 与 Gorilla WebSocket。其主要问题是 WebSocket 通用转发缺少完整的认证门槛，设备与浏览器可使用同一类凭据，日志与 URL 会暴露部分凭据。电脑列表使用板卡 NVS 和数组下标，重连时网页依赖板卡重新提供列表，同时编辑时可能操作到已移动的下标。扫描和断线重试有阻塞式路径，WOL 广播地址按固定 /24 计算。

本项目保留 ESP32 主动建立 WebSocket、Go 中继、Magic Packet 和 ARP 扫描，将浏览器操作改为同源 HTTP API。浏览器使用独立的 12 小时 HttpOnly、Secure、SameSite 会话。登录限速默认每来源每 5 分钟 30 次、全局限速关闭，两者均可配置或禁用。单 IP 计数表有固定容量，满时继续限制已记录来源，但不因表满直接拒绝新的来源。ESP32 在 WebSocket 握手阶段使用独立的 Bearer 令牌。固件用 Espressif WebSocket 客户端处理心跳与重连。支持同一时间连接一块板卡。

电脑以固定 ID 保存，修改、删除和唤醒需携带当前配置版本。JSON 文件通过同目录临时文件与原子替换保存。每条唤醒指令有独立 ID 和 5 秒有效期。固件会检查有效期并对近期 ID 去重，中继限制同一目标的并发唤醒，超时或断线时显示未确认并结束请求。设备不会在重连后收到离线队列。固件扫描分批执行，Wi-Fi 会自动重连，Arduino 主循环启用了任务看门狗。

本地开发可用 Go 1.26 或更高版本运行 `cd server && go test -race ./...`。仅调试网页时，可以使用 `WOL_PUBLIC_ORIGIN=http://127.0.0.1:8080`，并直接监听同一个回环地址；设置 `WOL_PASSWORD` 和 `WOL_DEVICE_TOKEN` 后运行 `go run -buildvcs=false .`。

上游基线为 MatrixSeven 的 `5171c7d`，项目沿用上游标注的 MIT License，详见 [许可证](LICENSE)。 [esp32-wol-online](https://github.com/MatrixSeven/esp32-wol-online/tree/5171c7d)
