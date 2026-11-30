# TS6 Relay Bot 架构契约

- 单进程一个 TS6 客户端，主协程串行处理指令、换源、频道迁移和断线重连。任何旧会话必须退出后才能启动下一路。
- 一个上游 Pion PeerConnection 接收源 RTP，每位观众一个下游 PeerConnection，共用该进程的 UDP ICE mux。RTP 音视频载荷原样转发，SSRC 和 PT 由 Pion 按下游会话重映射。上游视频关键帧通过 RTCP PLI 请求。
- 只拉取同频道、显式公开的 P2P 屏幕或窗口共享。原发布者仍会收到正常观看请求。拒绝自身和同原型发布前缀的流。当前频道内身份可核对的成员可观看，Bot 与源主播除外。频道改变或 UID 不匹配即清理连接。
- 可执行文件 relaybot，默认启动参数 -config /etc/ts6-relay/config.yaml。子命令 healthcheck 默认检查 /run/ts6-relay/health 的新鲜度。主进程只在 TS6 已连接且支持 STREAM_P2P 时刷新该文件。日志 stdout。镜像以 UID/GID 10001 运行，/data 可写，/run/ts6-relay 使用 tmpfs。
- YAML 字段包括 `server.address`、`server.nickname`、`server.password_env`、`server.identity_file`、`server.identity_level`、`server.default_channel`、`policy.max_viewers`、`ice.udp_port`、`ice.advertise_ip`、`ice.urls`。旧 UID 白名单字段仅保留 YAML 解析兼容性。`ice.udp_port` 默认 50000，映射容器同端口。`identity_file` 默认 `/data/identity/bot.key`。
- 始终提供频道内全部六个指令。跨频道 !come 额外支持直接私聊 Bot，因为频道消息只投递给当时位于该频道的客户端。使用原版 TS6 的服务器频道文字聊天。

## WebUI 控制契约

- 网页是管理入口，媒体观看在 TS6 内完成。Go 进程嵌入静态网页和同源 HTTP API，前端无构建依赖。WebUI 默认关闭。当前频道内身份可核对的成员可用文字指令，同服务器成员还可私聊 `!come`。
- `openWebAuth(identityFile, envToken)` 在身份目录保存 `initial_token.txt`（0600）。可选的 `TS6_RELAY_WEB_TOKEN` 覆盖并同步到该文件，缺省时读取已有文件或生成 32 位十六进制令牌。首次登录使用此令牌，设置管理员密码后使用密码登录，令牌用于密码重置。管理员和游客密码以 PBKDF2-SHA256 哈希保存到 `web_auth.json`（0600）。
- 公开同源接口为 `GET /api/auth/status`、`POST /api/auth/admin/login`（`credential`）、`POST /api/auth/admin/reset`（`token`、`new_password`）和 `POST /api/auth/guest/login`（`password`）。登录返回内存会话的 `token`、`role`，管理员登录另返回 `must_set_password`。页面只在内存中保留会话令牌。重置管理员密码会清除管理员会话。
- 管理员可通过 `POST /api/auth/admin/password`（`password`）设置密码，通过 `PUT /api/auth/guest-policy`（`guest_mode`、可选 `password`）保存游客访问策略。默认 `open` 允许直接访问前台，`password` 要求有效的游客或管理员会话。游客策略或密码变更会清除游客会话。连接设置、连接测试和默认频道写入要求管理员权限。
- HTTP 层通过 `type controlAction struct { Kind string; ChannelID teamspeak.ChannelID; StreamID stream.ID }` 和 `(*controlPlane).request(ctx context.Context, action controlAction) (controlState, error)` 访问 Bot。API 允许 `state`、`relay`、`stop`、`move`。Bot 连接循环接受请求，与频道指令共用启动、停止和移动方法。Web 请求不能直接操作 SDK。断线期间状态查询返回 offline，转播和移动操作返回 503。旧会话清理失败时重新连接。
- `GET /api/state`，`POST /api/relay` 接收 `{"stream_id":"...","channel_id":"..."}`，`POST /api/stop` 接收 `{}`，`POST /api/move` 接收 `{"channel_id":"..."}`。频道 ID 使用十进制字符串。响应为完整状态，`default_channel` 只返回给管理员。错误为 `{"error":"用户可读消息"}`。换源时确认来源仍位于页面所选频道，旧发布清理后才开始收流。
- 状态 JSON 为 `online`（布尔）、`channel_id`（字符串，离线为空）、`default_channel`（字符串，离线也返回）、`channels`（包含 `id, parent_id, name` 的数组）、`streams`（包含 `id, name, publisher` 的数组）、`phase`（offline、idle、awaiting_approval、awaiting_video、receiving、published）、`source_id`、`source_name`、`viewers`、`packets`、`last_error`。网页可以定时读取此快照。所有 ID 字段均为字符串。
- `POST /api/default-channel` 接收并返回 `{"default_channel":"..."}`，裁去首尾空白后保存并递增设置版本。离线可保存，现有连接及转播继续运行。每次连接先按完全匹配的名称查找频道，再按十进制 ID 查找。空值保留服务器安排的频道，查找或移动失败时记录警告并继续运行。
- YAML 增补 `web.enabled`（默认 false）、`web.listen`（默认 127.0.0.1:8080）、`web.token_env`（默认 TS6_RELAY_WEB_TOKEN）。桥接部署时在容器内使用 0.0.0.0:8080，独立 Compose 覆盖文件默认映射到宿主机 127.0.0.1:35700。公开接入由管理员配置 HTTPS 与访问范围。

## 接入与媒体设置

- 已认证的 `GET /api/settings` 返回 `settingsView`，`PUT /api/settings` 校验、原子保存并通知主循环安全重连，`POST /api/settings/test` 用临时身份从 Bot 所在网络测试草稿与 TS6 的实际握手及 STREAM_P2P 通告。测试与更新在 Bot 离线时仍可执行。测试不会检测公网 ICE 或改变现有转播。
- 保存和测试请求均为字符串值的 JSON 对象。字段为 `address`（主机名或 IPv4）、`port`（TS6 UDP）、`nickname`、`password_mode`（keep/set/clear）、`password`（仅 set 时传新值）、`advertise_ip`、`stun_urls`（每行一条）及可选的 `default_channel`。PUT 缺省时保留当前默认频道，空值显式清除。保存必须带当前 `revision` 防止并发覆盖，测试可沿用表单 revision。响应 GET/PUT 为同样的公开字段，加 `revision`、`ice_udp_port`（数字，部署配置只读）、`has_password`（布尔），省略所有密码字段。测试响应为 `{"elapsed_ms":123}`，错误保持现有格式。
- 默认继承挂载只读 YAML 与环境密码。保存的覆盖写入持久化身份目录旁的 `settings.json`（0600），重启继承。清除或替换密码是显式覆盖，读取 API 永远不回传密码。设置变更会取消旧 TS6 会话，先完成原转播与 ICE 资源清理，然后用新配置立即连接。Docker 单 UDP 端口映射独立由 Compose/1Panel 管理。
