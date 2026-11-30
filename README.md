# TS6 Relay Bot

一个轻量、无转码、支持 Docker / 1Panel 与独立二进制部署的 **TeamSpeak 6 屏幕共享中继节点（SFU Relay Bot）**。

Bot 以普通 TS6 客户端身份加入服务器，由用户在网页管理台或频道文字指令中选择当前频道的一路公开屏幕/窗口共享。Bot 拉取该路 WebRTC 媒体后，以自己的身份重新发布，让频道内的多位观众直接在**原版 TeamSpeak 6 客户端**中观看——无需修改 TS6 服务端，也可部署在独立高带宽服务器上，避免拖垮主 TS6 服务器带宽。

---

## 目录

- [1. 快速入手](#1-快速入手)
- [2. 安装](#2-安装)
  - [2.1 Docker / 1Panel 安装（推荐）](#21-docker--1panel-安装推荐)
  - [2.2 常规安装（源码编译 / 独立二进制）](#22-常规安装源码编译--独立二进制)
- [3. 详细功能](#3-详细功能)
  - [3.1 WebUI 管理台与权限系统](#31-webui-管理台与权限系统)
  - [3.2 TS6 频道文字指令](#32-ts6-频道文字指令)
  - [3.3 媒体与访问策略](#33-媒体与访问策略)
- [4. 原理实现](#4-原理实现)
  - [4.1 整体架构与流量路径](#41-整体架构与流量路径)
  - [4.2 信令与媒体转发](#42-信令与媒体转发)
  - [4.3 原版 TS6 客户端互操作处理](#43-原版-ts6-客户端互操作处理)
  - [4.4 串行控制与会话清理](#44-串行控制与会话清理)
- [开发与测试](#开发与测试)
- [第三方许可](#第三方许可)

---

## 1. 快速入手

### 服务器配置建议

由于媒体全程走 **RTP 无转码透传**，对算力要求极低，核心瓶颈在网络：

| 项目 | 建议配置 |
| --- | --- |
| CPU / GPU | 1–2 核现代 CPU 即可，**不需要 GPU** |
| 内存 | 进程常驻仅数十 MB；纯 Docker 建议 ≥ 512 MB，配合 1Panel 建议 ≥ 2 GB |
| 带宽与线路 | 独立公网 IPv4；上行带宽按「**观众数 × 主播码率**」估算，优先低丢包、不限 UDP 的线路 |
| 端口放行 | 媒体端口 **`50000/udp`**（必开）、WebUI 端口 **`35700/tcp`**（启用网页时开放或走反向代理） |

### 3 步跑通

1. **启动服务**（以 Docker 为例）：
   ```sh
   cp config/config.example.yaml config/config.yaml
   # 将 config/config.yaml 中 web.enabled 改为 true，web.listen 改为 "0.0.0.0:8080"
   # 首次打算完全通过网页配置时，可将 server.address 设为 ""
   docker compose -f compose.yaml -f compose.web.yaml up -d --build
   ```
2. **获取初始管理员令牌**：
   查看启动日志，首次启动会自动生成初始 Token 并打印在日志中（同时保存在 `/data/identity/initial_token.txt`）：
   ```sh
   docker compose logs relaybot | grep "initial admin token"
   ```
3. **打开 WebUI 完成配置**：
   - 访问 `http://127.0.0.1:35700`（远程访问可通过 SSH 隧道、反向代理或将端口映射改为公网地址）。
   - 用初始 Token 登录后台，在「**设置**」中：
     1. 设置自定义的**管理员密码**（后续无需再记长 Token）与**游客访问模式**；
     2. 填写 TS6 服务器地址与端口、本机对外媒体 IPv4（供主播和观众直连的公网 IP），点「**测试连接**」通过后点「**保存并重连**」。
   - 回到「**转播**」首页，选择频道和当前频道内开启的公开直播源，点击「**开始转播**」，频道内其他观众即可在 TS6 客户端点击 Bot 的共享图标观看。

---

## 2. 安装

### 2.1 Docker / 1Panel 安装（推荐）

本仓库已配置 GitHub Actions 自动构建 `linux/amd64` 与 `linux/arm64` 双架构镜像并发布至 GHCR：

```
ghcr.io/luzw5732/teamspeak6-relay-bot:latest
```

#### 方式 A：直接使用 GHCR 预构建镜像（1Panel / Docker Compose）

1Panel 的编排解析器推荐使用**短语法挂载**与绝对路径。在服务器上先建好 `/opt/ts6-relay-bot/config/config.yaml`（可复制 [config/config.example.yaml](config/config.example.yaml)，将 `web.enabled` 设为 `true`、`web.listen` 设为 `"0.0.0.0:8080"`、`server.address` 设为 `""`，并执行 `chmod 644`），再在 1Panel「容器 → 编排」或服务器 `compose.yaml` 中粘贴以下配置：

```yaml
services:
  relaybot:
    image: ghcr.io/luzw5732/teamspeak6-relay-bot:latest
    restart: unless-stopped
    stop_grace_period: 30s
    environment:
      TS6_SERVER_PASSWORD: "${TS6_SERVER_PASSWORD:-}"
      TS6_RELAY_WEB_TOKEN: "${TS6_RELAY_WEB_TOKEN:-}"
    ports:
      - "${ICE_UDP_PORT:-50000}:${ICE_UDP_PORT:-50000}/udp"
      - "${TS6_RELAY_WEB_PORT:-35700}:8080/tcp"   # 建议配合 1Panel HTTPS 反向代理时改为 127.0.0.1:35700:8080/tcp
    volumes:
      - /opt/ts6-relay-bot/config/config.yaml:/etc/ts6-relay/config.yaml:ro
      - relaybot-data:/data
    tmpfs:
      - /run/ts6-relay:mode=0700,uid=10001,gid=10001

volumes:
  relaybot-data:
```

> 后续升级只需执行 `docker compose pull && docker compose up -d`（或在 1Panel 中重建容器），持久化卷 `relaybot-data` 内的身份与配置会自动保留。

#### 方式 B：命令行 Docker Compose（本地源码构建）

1. 克隆仓库并准备配置文件（容器以非 root 用户 `10001:10001` 运行，需确保配置文件可读）：
   ```sh
   git clone https://github.com/LuZW5732/Teamspeak6-Relay-Bot.git
   cd Teamspeak6-Relay-Bot
   cp config/config.example.yaml config/config.yaml
   chmod 644 config/config.yaml
   ```
2. 编辑 `config/config.yaml`：
   - 如启用 WebUI，将 `web.enabled` 设为 `true`，`web.listen` 设为 `"0.0.0.0:8080"`。
   - 若首次通过网页配置 TS6 连接，将 `server.address` 设为 `""`。
3. 启动容器：
   ```sh
   # 仅启用频道指令（不开启 WebUI）
   docker compose up -d --build

   # 启用 WebUI（默认映射宿主机 127.0.0.1:35700 -> 容器 8080）
   docker compose -f compose.yaml -f compose.web.yaml up -d --build
   ```

> **端口与环境变量说明**：
> - `TS6_RELAY_WEB_PORT`：WebUI 宿主机端口，默认 **`35700`**。
> - `ICE_UDP_PORT`：媒体 UDP 端口，默认 **`50000`**（修改时需同步修改 `config/config.yaml` 中的 `ice.udp_port` 并重建容器）。
> - `TS6_RELAY_WEB_TOKEN`：可选。留空时首次启动自动生成并写入 `/data/identity/initial_token.txt`。
> - `TS6_SERVER_PASSWORD`：可选。TS6 服务器密码，也可直接在 WebUI「设置」页配置。

#### 独立部署 vs 同机部署的网络配置

| 部署方式 | 设置页「服务器地址」填法 | 说明 |
| --- | --- | --- |
| **独立中继服务器**（推荐） | TS6 服务器的公网 IP 或域名（如 `ts.example.com`、端口 `9987`） | 无需安装 TS6 服务端，媒体流量全部走中继服务器 |
| **与 TS6 同机 Docker** | TS6 容器服务名及容器内 UDP 端口（如 `teamspeak`、`9987`） | 需将两边加入同一已有 Docker 网络（可加载 `compose.network.yaml` 并设置 `TS6_SHARED_NETWORK`）；不要填 `127.0.0.1` |

> 重建或升级镜像时请保留 `relaybot-data` 数据卷，里面持久化了 Bot 身份私钥（`/data/identity/bot.key`）、初始恢复令牌（`initial_token.txt`）、面板认证信息（`web_auth.json`）及网页保存的设置（`settings.json`）。

---

### 2.2 常规安装（源码编译 / 独立二进制）

本程序为纯 Go 实现（`CGO_ENABLED=0`），支持 Linux（amd64/arm64）、macOS 与 Windows 直接编译运行。

#### 1. 环境准备与编译

需要 **Go 1.26+**（见 `go.mod`）：

```sh
git clone https://github.com/LuZW5732/Teamspeak6-Relay-Bot.git
cd Teamspeak6-Relay-Bot
go build -trimpath -ldflags '-s -w' -o relaybot .
```

Windows 下输出为 `relaybot.exe`。

#### 2. 准备配置文件

复制示例配置：
```sh
mkdir -p data/identity
cp config/config.example.yaml config/config.yaml
```

编辑 `config/config.yaml`，将容器路径调整为本地可写路径：
```yaml
server:
  address: "ts.example.com:9987"
  nickname: "Relay Bot"
  password_env: TS6_SERVER_PASSWORD
  identity_file: ./data/identity/bot.key
  identity_level: 8
  default_channel: ""

policy:
  max_viewers: 8

ice:
  udp_port: 50000
  advertise_ip: "你的服务器公网IPv4"
  urls: []

web:
  enabled: true
  listen: "0.0.0.0:35700"
  token_env: TS6_RELAY_WEB_TOKEN
```

#### 3. 直接运行

```sh
./relaybot -config ./config/config.yaml
```

首次启动会在控制台日志打印自动生成的初始管理员 Token（同时写入 `./data/identity/initial_token.txt`），浏览器打开 `http://<服务器IP>:35700` 即可使用。

#### 4. Linux `systemd` 常驻服务示例（可选）

创建 `/etc/systemd/system/ts6-relay-bot.service`：
```ini
[Unit]
Description=TS6 Stream Relay Bot
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=/opt/ts6-relay-bot
ExecStart=/opt/ts6-relay-bot/relaybot -config /opt/ts6-relay-bot/config/config.yaml
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

启用并启动：
```sh
systemctl daemon-reload
systemctl enable --now ts6-relay-bot
journalctl -u ts6-relay-bot -f
```

---

## 3. 详细功能

### 3.1 WebUI 管理台与权限系统

内嵌中文管理台，无前端构建依赖，默认端口 `35700`，提供完整的**管理员 / 游客双模式权限控制**：

- **初始 Token 与管理员密码**：
  - 首次启动自动生成随机初始 Token，打印于运行日志并持久化至 `/data/identity/initial_token.txt`（权限 `0600`）。
  - 管理员使用初始 Token 首次登录后，可在「**设置 → 面板安全与访问控制**」中自定义管理员密码（PBKDF2-SHA256 加盐哈希存储于 `web_auth.json`），之后使用密码登录。
  - 若遗忘管理员密码，可在登录页点击「**忘记密码？用 Token 重置**」，输入容器内 `initial_token.txt` 中的初始 Token 重置密码（同时自动吊销旧会话）。
- **游客前台访问模式（管理员可自由切换）**：
  - **无密码模式（默认）**：他人打开页面点击「**游客进入**」即可免密进入前台，查看状态、切换 Bot 所在频道、选择直播源并开始/停止转播。
  - **游客密码模式**：管理员在后台开启并设置游客密码后，他人必须输入正确游客密码才能进入前台。
  - 两种模式下，游客均**无法**访问后台「设置」、连接测试或修改「默认进入频道」。
- **首页「转播」控制面板**：
  - 实时显示 Bot 状态（离线 / 空闲 / 等待授权 / 等待视频 / 已收到视频 / 已发布）、当前频道、当前来源、在线观众数、累计收包数及最近错误信息。
  - 支持频道树下拉切换频道、选择当前频道内的直播源、一键开始 / 换源 / 停止转播。
  - 管理员专属「**进入服务器默认频道**」：支持输入频道名称或十进制频道 ID，保存后持久化且不中断当前转播，每次 Bot 连接/重连 TS6 时自动切入。
- **后台「设置」面板（Bot 离线时也可编辑）**：
  - 修改 TS6 服务器地址、UDP 语音端口、Bot 昵称、服务器密码（支持保留 / 更新 / 清除，API 永不回传明文密码）。
  - 「**测试连接**」：从 Bot 所在网络用临时身份完成 TS6 真实握手，检测服务端是否通告 `STREAM_P2P` 并返回握手耗时。
  - 配置媒体宣告 IPv4（`advertise_ip`）与可选 STUN 列表；点击「**保存并重连**」时先安全结束旧会话，再原子写入 `settings.json` 并立即重连生效。

### 3.2 TS6 频道文字指令

在 Bot 所在的 TeamSpeak **服务器频道文字聊天**中，同频道成员均可发送以下指令（与 WebUI 共用同一串行控制队列）：

| 指令 | 说明 |
| --- | --- |
| `!streams` | 列出当前频道内可转播的公开屏幕/窗口共享（最多显示 8 项及直播 ID） |
| `!relay 1` | 按最近一次 `!streams` 列表的序号开始转播或换源 |
| `!relay <直播 ID 或昵称>` | 按直播 ID 或主播昵称选源（同名多路时请用直播 ID） |
| `!stop` | 断开所有观众、撤销 Bot 发布并离开源直播 |
| `!status` | 查看当前频道、转播阶段、观众数及累计接收的视频 RTP 包数 |
| `!come` | 将 Bot 移动到指令发送者所在频道（移动前自动清理旧转播）；**跨频道时可直接私聊 Bot 发送 `!come`** |
| `!help` | 显示全部指令用法 |

### 3.3 媒体与访问策略

- **单 Bot 单路转播**：同一时间只中继一路媒体，允许多位观众同时观看（默认上限 `max_viewers: 8`，可在配置中调整）。
- **免白名单、频道级隔离**：
  - 频道内所有成员开启的**公开**屏幕/窗口 P2P 共享均可被识别和转播（私密、仅联系人或可见性未知的流会自动跳过）。
  - 自动排除 Bot 自身流及带 `[TS6 Relay] ` 前缀的中继流，防止循环转播。
  - 仅允许当前同频道观众接入，拒绝跨频道观看请求及源主播回看自身流；观众或源主播离开频道时自动清理对应连接。
- **自动恢复与健康检查**：
  - 源主播停播、离开频道或长时间收不到视频包时，Bot 自动停止转播并撤销发布。
  - 容器内置 `relaybot healthcheck` 子命令，仅在 TS6 已连接且服务端支持 `STREAM_P2P` 时刷新 `/run/ts6-relay/health` 心跳文件。

---

## 4. 原理实现

### 4.1 整体架构与流量路径

```mermaid
flowchart LR
  subgraph TS6["TeamSpeak 6 服务端"]
    SIG["信令转发<br/>(join / offer / answer / candidate)"]
  end

  SRC["主播 (原版 TS6 客户端)"]
  BOT["TS6 Relay Bot<br/>(独立高带宽中继节点)"]
  V1["观众 1 (原版 TS6 客户端)"]
  V2["观众 2 (原版 TS6 客户端)"]

  SRC -. "信令" .-> SIG
  SIG -. "信令" .-> BOT
  BOT -. "信令" .-> SIG
  SIG -. "信令" .-> V1
  SIG -. "信令" .-> V2

  SRC == "1 路 WebRTC RTP<br/>(UDP 50000)" ==> BOT
  BOT == "无转码 RTP 扇出<br/>(UDP 50000)" ==> V1
  BOT == "无转码 RTP 扇出<br/>(UDP 50000)" ==> V2
```

- **信令与媒体分离**：Bot 与 TS6 服务端之间仅交互极低流量的控制与 WebRTC 信令；实际音视频媒体流全部在「主播 → Bot 节点 → 观众」之间通过 UDP `50000` 直连转发，**不消耗 TS6 服务端带宽**。

### 4.2 信令与媒体转发

- **TS6 协议与流信令**：基于 MIT 许可的 [HoneyBBQ/teamspeak-go](https://github.com/HoneyBBQ/teamspeak-go)（固定版本 `v1.0.0-beta.26`）的 `stream` 包，覆盖 `requeststreaminfo`、`setupstream`、`joinstreamrequest`、`respondjoinstreamrequest`、`streamsignaling` 与 `stopstream` 线协议。
- **WebRTC 与单端口复用**：基于 [Pion WebRTC v4.2.3](https://github.com/pion/webrtc/tree/v4.2.3)。进程启动时绑定一个 IPv4 UDP socket（默认 `50000/udp`）并挂载 `ICEUDPMux`，上游收流 PeerConnection 与每位观众的下游 PeerConnection 共用这一个 UDP 端口；公网部署通过 `SetNAT1To1IPs` 将 host 候选直接宣告为配置的 `advertise_ip`。
- **无转码 RTP 透传**：
  - 上游收到压缩视频/音频 RTP 包后，剥离仅属于上游会话的 RTP 扩展头与 CSRC，直接写入 `TrackLocalStaticRTP`，由 Pion 为每位观众独立重映射 SSRC、Payload Type 并做 SRTP 加密。
  - 下游观众发来的 RTCP `PLI` / `FIR` 关键帧请求会被汇总并转发给上游，保证新加入观众快速出画面。

### 4.3 原版 TS6 客户端互操作处理

在实际对接原版 TeamSpeak 6 桌面客户端（已实机验证 `6.0.0-beta5.1`）过程中，项目做了以下针对性兼容：

- **上游 Answer SDP 规整与编码对齐**：上游 `MediaEngine` 注册了 H.264 High profile（`640c1f`，`packetization-mode=0/1`）、VP8/VP9/AV1、Opus 以及音频 `sdes:mid` 扩展头；发往 TS6 的 Answer SDP 会按 libwebrtc 规范将 `a=fingerprint` 放入各媒体段、补齐 `a=ice-options:trickle` 与 `a=rtcp:9` 并规范属性顺序，确保原版客户端的 `HandleRemoteAnswer` 正常进入 `SetRemoteDescription OK`。
- **上游重协商与早到候选缓存**：支持上游中途发起的 WebRTC 重协商 / ICE Restart（`OnOffer` 串行应答），并在远端 SDP 未包含候选 `ufrag` 时先缓存该 ICE 候选、待新 Offer 生效后立即补加；应答后留出短暂缓冲再发本地候选，避免远端 `SetRemoteDescription` 尚未完成导致丢候选。
- **下游音频段兼容**：下游发布 Offer 始终携带 `m=audio` 段（即使源流无音频或 2 秒内未收到 Opus 也会以视频先启动），兼容原版 TS6 客户端对 Offer 结构的校验要求。

### 4.4 串行控制与会话清理

- **单一控制循环**：WebUI HTTP 请求与 TS6 频道文字指令通过统一的控制通道（`control.go`）进入主会话协程串行执行，不直接跨协程操作 TS6 SDK。
- **严格清理顺序**：换源、切频道、停止转播或保存新设置时，必须先撤销旧发布、关闭所有下游连接并离开上游源流，再启动新动作；若旧会话清理失败，则触发底层重连。
- **限流容错**：切换频道遇到 TS6 `524` 限流错误时，按服务端返回的等待时长自动短延迟重试一次。

---

## 开发与测试

```sh
# 本地单元与回归测试（媒体转发、SDP 规范化、认证与 Web API、设置持久化）
go test -v ./...
go vet ./...

# 实服端到端测试（仅指向专用测试服务器）
TS6_RELAY_TEST_ADDR=127.0.0.1:9987 go test -run '^TestLiveTS6Relay$' -v
TS6_SETTINGS_TEST_ADDR=127.0.0.1:9987 go test -run '^TestSettingsLive' -v
```

---

## 第三方许可

本项目依赖 [teamspeak-go](https://github.com/HoneyBBQ/teamspeak-go)（MIT）与 [pion/webrtc](https://github.com/pion/webrtc)（MIT）等开源组件，完整第三方许可文本见 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES)。
