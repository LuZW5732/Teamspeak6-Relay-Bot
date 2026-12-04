"use strict";

const byID = (id) => document.getElementById(id);
const login = byID("login");
const tokenInput = byID("token");
const loginForm = byID("login-form");
const resetForm = byID("reset-form");
const guestForm = byID("guest-form");
const guestPassword = byID("guest-password");
const guestMode = byID("guest-mode");
const guestPolicyPassword = byID("guest-policy-password");
const adminPasswordForm = byID("admin-password-form");
const guestPolicyForm = byID("guest-policy-form");
const logout = byID("logout");
const dashboard = byID("dashboard");
const viewNav = document.querySelector(".view-nav");
const notice = byID("notice");
const channel = byID("channel");
const defaultChannelForm = byID("default-channel-form");
const defaultChannelInput = byID("default-channel-input");
const saveDefaultChannel = byID("save-default-channel");
const defaultChannelNotice = byID("default-channel-notice");
const stream = byID("stream");
const move = byID("move-button");
const relay = byID("relay-button");
const stop = byID("stop-button");
const qualityPresets = byID("quality-presets");
const qualityButtons = qualityPresets.querySelectorAll("button");
const bitrateSlider = byID("bitrate-slider");
const applyBitrate = byID("apply-bitrate");
const qualityNotice = byID("quality-notice");
const settingsForm = byID("settings-form");
const settingsNotice = byID("settings-notice");
const passwordMode = byID("password-mode");
const settingsPassword = byID("settings-password");
const settingsFields = {
  address: byID("settings-address"),
  port: byID("settings-port"),
  nickname: byID("settings-nickname"),
  advertise_ip: byID("settings-advertise-ip"),
  stun_urls: byID("settings-stun-urls"),
};

const phases = {
  offline: ["离线", "等待机器人连接 TS6。"],
  idle: ["空闲", "可从当前频道选择直播来源。"],
  awaiting_approval: ["等待授权", "请让源主播在 TS6 中同意观看请求。"],
  awaiting_video: ["等待视频", "主播已同意观看，正在等候源直播的首个视频包。"],
  receiving: ["已收到视频", "机器人正在接收源视频，正在准备发布。"],
  published: ["已发布", "可在 TS6 中观看机器人的转播。"],
};

let mode = "";
let token = "";
let snapshot = null;
let selectedChannel = "";
let selectedStream = "";
let sourceChannel = "";
let running = false;
let pollTimer;
let pollRequest;
let pollFailed = false;
let defaultChannelDirty = false;
let defaultChannelRequest;
let bitrateDraft = null;
let bitratePointer = null;
let settingsRevision = null;
let settingsRequest;
let accessRequest;
let authStatus = null;
let statusRequest;
let resetting = false;
let mustSetPassword = false;

function setText(element, value) {
  if (element.textContent !== value) {
    element.textContent = value;
  }
}

function showNotice(message, error = false) {
  setText(notice, message);
  notice.classList.toggle("error", error);
  notice.hidden = !message;
}

function showDefaultChannelNotice(message, error = false) {
  setText(defaultChannelNotice, message);
  defaultChannelNotice.classList.toggle("error", error);
  defaultChannelNotice.hidden = !message;
}

function showQualityNotice(message, error = false) {
  setText(qualityNotice, message);
  qualityNotice.classList.toggle("error", error);
  qualityNotice.hidden = !message;
}

function formatBitrate(kbps, includeKbps = false) {
  if (kbps < 1000) return `${kbps} kbps`;
  const mbps = `${(kbps / 1000).toFixed(1)} Mbps`;
  return includeKbps ? `${mbps} (${kbps} kbps)` : mbps;
}

function renderQuality(unavailable) {
  const { source_width, source_height, video_codec, current_bitrate_kbps, max_bitrate_kbps,
    target_bitrate_kbps, quality_preset } = snapshot;
  const resolution = source_width > 0 && source_height > 0 ? `${source_width}×${source_height}` : "";
  const codec = video_codec || "";
  setText(byID("source-quality"), resolution && codec ? `${resolution} (${codec})` : resolution || codec || "—");
  setText(byID("current-bitrate"), current_bitrate_kbps > 0 ? formatBitrate(current_bitrate_kbps) : "—");
  for (const button of qualityButtons) {
    const minHeight = Number(button.dataset.minHeight);
    const exceedsSource = source_height > 0 && source_height < minHeight;
    button.disabled = unavailable || exceedsSource;
    button.title = exceedsSource ? `源直播低于 ${minHeight}p` : "";
    button.setAttribute("aria-pressed", String(button.dataset.preset === (quality_preset || "original")));
  }

  const minimum = Number(bitrateSlider.min);
  const step = Number(bitrateSlider.step);
  const cap = max_bitrate_kbps > 0 ? max_bitrate_kbps : 8000;
  const sliderCap = Math.max(minimum, minimum + Math.floor((cap - minimum) / step) * step);
  const target = target_bitrate_kbps > 0 ? target_bitrate_kbps : null;
  if (bitratePointer === null) {
    const maximum = String(sliderCap);
    if (bitrateSlider.max !== maximum) bitrateSlider.max = maximum;
    const value = bitrateDraft ?? target ?? (minimum + sliderCap) / 2;
    bitrateSlider.value = String(Math.min(value, sliderCap));
  }
  const selected = bitrateDraft !== null ? bitrateSlider.valueAsNumber : target;
  const label = selected === null ? "不限（原画）" : formatBitrate(selected, true);
  bitrateSlider.setAttribute("aria-valuetext", label);
  setText(byID("bitrate-value"), label);
  setText(byID("bitrate-limit"), `上限：${formatBitrate(cap, true)}`);
  bitrateSlider.disabled = unavailable || cap < minimum;
  applyBitrate.disabled = bitrateSlider.disabled || selected !== bitrateSlider.valueAsNumber || selected > cap;
}

function updateSelect(select, placeholder, entries, selection) {
  const options = [["", placeholder], ...entries];
  const unchanged = options.length === select.options.length && options.every(
    ([id, name], index) => select.options[index].value === id && select.options[index].textContent === name,
  );
  if (!unchanged) {
    select.replaceChildren(...options.map(([id, name]) => {
      const option = document.createElement("option");
      option.value = id;
      option.textContent = name;
      return option;
    }));
  }
  select.value = options.some(([id]) => id === selection) ? selection : "";
}

function listChannels(channels) {
  const byParent = new Map();
  const visited = new Set();
  const entries = [];
  for (const item of channels) {
    if (!byParent.has(item.parent_id)) {
      byParent.set(item.parent_id, []);
    }
    byParent.get(item.parent_id).push(item);
  }
  function append(item, depth) {
    if (visited.has(item.id)) return;
    visited.add(item.id);
    const prefix = depth > 0 ? "　".repeat(depth - 1) + "↳ " : "";
    entries.push([item.id, prefix + (item.name || item.id)]);
    for (const child of byParent.get(item.id) ?? []) {
      append(child, depth + 1);
    }
  }
  const ids = new Set(channels.map((item) => item.id));
  for (const item of channels) {
    if (!ids.has(item.parent_id)) append(item, 0);
  }
  for (const item of channels) append(item, 0);
  return entries;
}

function render() {
  const connected = mode !== "";
  const admin = mode === "admin";
  login.hidden = connected;
  dashboard.hidden = !connected;
  logout.hidden = !connected;
  logout.disabled = running;
  setText(logout, admin ? "退出" : "管理员登录");
  renderLogin();
  byID("poll-notice").hidden = !connected || !pollFailed;
  byID("password-reminder").hidden = !admin || !mustSetPassword;
  viewNav.hidden = !admin;
  defaultChannelForm.hidden = !admin;
  if (!admin) displaySettings(false);
  if (!connected) return;

  const { online, channel_id: channelID, channels, streams, phase } = snapshot;
  const channelList = channels ?? [];
  const streamList = streams ?? [];
  const [label, description] = phases[phase] ?? ["状态未知", ""];
  setText(byID("phase"), label);
  setText(byID("phase-description"), description);
  const currentChannel = channelList.find((item) => item.id === channelID);
  setText(byID("current-channel"), currentChannel?.name || channelID || "—");
  setText(byID("current-source"), snapshot.source_name || snapshot.source_id || "—");
  setText(byID("viewers"), online ? String(snapshot.viewers ?? 0) : "—");
  setText(byID("packets"), online ? String(snapshot.packets ?? 0) : "—");
  const botError = byID("bot-error");
  setText(botError, snapshot.last_error ?? "");
  botError.hidden = !snapshot.last_error;

  if (online && sourceChannel !== channelID) {
    selectedStream = "";
    sourceChannel = channelID;
  }
  const streamEntries = streamList.map((item) => [
    item.id,
    item.publisher ? `${item.name || item.id} · ${item.publisher}` : item.name || item.id,
  ]);
  updateSelect(channel, "请选择频道", listChannels(channelList), selectedChannel);
  updateSelect(stream, streamEntries.length ? "请选择来源" : "当前频道暂无直播", streamEntries, selectedStream);

  if (admin && !defaultChannelDirty && document.activeElement !== defaultChannelInput) {
    defaultChannelInput.value = snapshot.default_channel ?? "";
  }
  defaultChannelInput.disabled = running || Boolean(defaultChannelRequest);
  saveDefaultChannel.disabled = defaultChannelInput.disabled;
  const unavailable = !online || running || pollFailed || Boolean(defaultChannelRequest);
  renderQuality(unavailable);
  const active = online && phase !== "offline" && phase !== "idle";
  channel.disabled = unavailable || channelList.length === 0;
  stream.disabled = unavailable || streamList.length === 0;
  move.disabled = channel.disabled || !channel.value || channel.value === channelID;
  relay.disabled = stream.disabled || !stream.value || (active && stream.value === snapshot.source_id);
  stop.disabled = unavailable || !active;
  setText(relay, active ? "更换转播来源" : "开始转播");
}

async function request(path, body, signal, method = body === undefined ? "GET" : "POST") {
  const headers = {};
  if (token) headers.Authorization = `Bearer ${token}`;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const response = await fetch(`/api/${path}`, {
    method,
    headers,
    body: body === undefined ? undefined : JSON.stringify(body),
    cache: "no-store",
    signal,
  });
  if (!response.ok) {
    const problem = await response.json().catch(() => null);
    const error = new Error(problem?.error || `请求失败（HTTP ${response.status}）`);
    error.status = response.status;
    throw error;
  }
  return response.status === 204 ? null : response.json();
}

function renderLogin() {
  const ready = authStatus !== null;
  const passwordSet = authStatus?.admin_password_set === true;
  const guestLocked = authStatus?.guest_mode === "password";
  loginForm.hidden = !ready || resetting;
  resetForm.hidden = !ready || !resetting;
  guestForm.hidden = !ready || resetting;
  byID("show-reset-button").hidden = !passwordSet;
  byID("retry-auth").hidden = ready || Boolean(statusRequest);
  setText(byID("credential-label"), passwordSet ? "管理员密码" : "初始管理员令牌（见启动日志）");
  tokenInput.autocomplete = passwordSet ? "current-password" : "off";
  byID("guest-password-field").hidden = !guestLocked;
  guestPassword.required = guestLocked;
  for (const control of login.querySelectorAll("input, button")) {
    control.disabled = running || Boolean(statusRequest);
  }
  guestPassword.disabled = guestPassword.disabled || !guestLocked;
}

async function loadAuthStatus(onReady) {
  if (statusRequest) return;
  statusRequest = request("auth/status");
  render();
  try {
    authStatus = await statusRequest;
    if (!authStatus.admin_password_set) resetting = false;
  } catch (error) {
    showNotice(error.status ? error.message : "无法读取面板访问策略，请重试。", true);
  } finally {
    statusRequest = null;
    render();
    if (authStatus) onReady?.();
    else if (!running) byID("retry-auth").focus();
  }
}

function resetSession() {
  clearTimeout(pollTimer);
  pollRequest?.abort();
  defaultChannelRequest?.abort();
  defaultChannelRequest = null;
  defaultChannelDirty = false;
  defaultChannelForm.reset();
  showDefaultChannelNotice("");
  bitrateDraft = null;
  bitratePointer = null;
  showQualityNotice("");
  settingsRequest?.abort();
  settingsRequest = null;
  accessRequest?.abort();
  accessRequest = null;
  byID("access-fields").disabled = false;
  adminPasswordForm.reset();
  guestPolicyForm.reset();
  showAccessNotice("");
  settingsRevision = null;
  settingsForm.reset();
  settingsForm.hidden = true;
  setText(byID("password-status"), "");
  byID("settings-ice-port").value = "";
  byID("retry-settings").hidden = true;
  setSettingsBusy(false);
  showSettingsNotice("");
  mode = "";
  token = "";
  authStatus = null;
  mustSetPassword = false;
  resetting = false;
  snapshot = null;
  selectedChannel = "";
  selectedStream = "";
  sourceChannel = "";
  pollFailed = false;
  tokenInput.value = "";
  resetForm.reset();
  guestForm.reset();
  render();
}

function handleUnauthorized(error) {
  if (!mode || error.status !== 401) return false;
  resetSession();
  showNotice(error.message, true);
  loadAuthStatus(() => tokenInput.focus());
  return true;
}

function requireAdminState(state) {
  if (!Object.hasOwn(state, "default_channel")) {
    const error = new Error("管理员会话已失效，请重新登录。");
    error.status = 401;
    throw error;
  }
}

function showSettingsNotice(message, error = false) {
  setText(settingsNotice, message);
  settingsNotice.classList.toggle("error", error);
  settingsNotice.hidden = !message;
}

function showAccessNotice(message, error = false) {
  const accessNotice = byID("access-notice");
  setText(accessNotice, message);
  accessNotice.classList.toggle("error", error);
  accessNotice.hidden = !message;
}

function syncGuestPolicyField() {
  const passwordMode = guestMode.value === "password";
  const passwordSet = authStatus?.guest_password_set === true;
  byID("guest-policy-password-field").hidden = !passwordMode;
  guestPolicyPassword.disabled = !passwordMode;
  guestPolicyPassword.required = passwordMode && !passwordSet;
  if (!passwordMode) guestPolicyPassword.value = "";
  setText(byID("guest-policy-help"), passwordSet
    ? "留空沿用现有密码，新密码至少 4 个字符。"
    : "设置至少 4 个字符的游客密码。");
}

async function saveAccessSettings(form, path, body, method, onSaved, message) {
  const controller = new AbortController();
  accessRequest = controller;
  const fields = byID("access-fields");
  fields.disabled = true;
  showAccessNotice("正在保存面板访问设置…");
  try {
    const result = await request(path, body, controller.signal, method);
    if (controller.signal.aborted) return;
    onSaved(result);
    showAccessNotice(message);
  } catch (error) {
    if (controller.signal.aborted || handleUnauthorized(error)) return;
    showAccessNotice(error.status ? error.message : "无法保存面板访问设置，请重试。", true);
  } finally {
    if (accessRequest === controller) {
      accessRequest = null;
      for (const input of form.querySelectorAll('input[type="password"]')) input.value = "";
      fields.disabled = false;
    }
  }
}

function displaySettings(visible) {
  byID("settings-view").hidden = !visible;
  byID("relay-view").hidden = visible;
  byID("show-settings").setAttribute("aria-pressed", String(visible));
  byID("show-relay").setAttribute("aria-pressed", String(!visible));
}

function syncPasswordField() {
  const updating = passwordMode.value === "set";
  byID("password-field").hidden = !updating;
  settingsPassword.required = updating;
  settingsPassword.disabled = !updating;
  if (!updating) settingsPassword.value = "";
}

function setSettingsBusy(busy) {
  for (const id of ["settings-fields", "media-fields", "save-settings", "retry-settings"]) {
    byID(id).disabled = busy;
  }
}

function populateSettings(settings) {
  for (const [key, input] of Object.entries(settingsFields)) {
    input.value = settings[key];
  }
  settingsRevision = settings.revision;
  byID("settings-ice-port").value = String(settings.ice_udp_port);
  setText(byID("password-status"), settings.has_password ? "当前已配置密码。" : "当前未配置密码。");
  passwordMode.value = "keep";
  syncPasswordField();
  settingsForm.hidden = false;
}

function settingsDraft() {
  const draft = Object.fromEntries(Object.entries(settingsFields).map(([key, input]) => [key, input.value]));
  draft.revision = settingsRevision;
  draft.password_mode = passwordMode.value;
  if (passwordMode.value === "set") draft.password = settingsPassword.value;
  return draft;
}

async function updateSettings(operation) {
  if (mode !== "admin" || settingsRequest) return;
  const loading = operation === "load";
  const testing = operation === "test";
  if (!loading && !settingsForm.reportValidity()) return;
  const replacingPassword = passwordMode.value === "set";
  const controller = new AbortController();
  settingsRequest = controller;
  setSettingsBusy(true);
  byID("retry-settings").hidden = true;
  showSettingsNotice(loading ? "正在读取设置…" : testing ? "正在测试 TeamSpeak 连接…" : "正在保存设置…");
  try {
    const result = await request(
      testing ? "settings/test" : "settings",
      loading ? undefined : settingsDraft(),
      controller.signal,
      loading ? "GET" : testing ? "POST" : "PUT",
    );
    if (controller.signal.aborted) return;
    if (testing) {
      settingsPassword.value = "";
      const reminder = replacingPassword ? " 保存前请再次输入新密码。" : "";
      showSettingsNotice(`TeamSpeak 连接测试成功（${result.elapsed_ms} 毫秒）。${reminder}`);
    } else {
      populateSettings(result);
      showSettingsNotice(loading ? "" : "设置已保存，Bot 正在重新连接。");
    }
  } catch (error) {
    if (controller.signal.aborted || handleUnauthorized(error)) return;
    const fallback = loading ? "无法读取设置，请重试。" : testing ? "无法完成连接测试，请重试。" : "无法保存设置，请重试。";
    showSettingsNotice(error.status ? error.message : fallback, true);
    if (loading || (!testing && error.status === 409)) {
      const retry = byID("retry-settings");
      setText(retry, settingsRevision === null ? "重试读取" : "放弃草稿并重新读取");
      retry.hidden = false;
    }
  } finally {
    if (settingsRequest === controller) {
      settingsRequest = null;
      setSettingsBusy(false);
    }
  }
}

function schedulePoll() {
  clearTimeout(pollTimer);
  if (mode && !running && !defaultChannelRequest) pollTimer = setTimeout(refresh, 2500);
}

async function refresh() {
  if (!mode || running || defaultChannelRequest) return;
  const controller = new AbortController();
  pollRequest = controller;
  try {
    const state = await request("state", undefined, controller.signal);
    if (controller.signal.aborted) return;
    if (mode === "admin") requireAdminState(state);
    snapshot = state;
    pollFailed = false;
    render();
  } catch (error) {
    if (controller.signal.aborted || handleUnauthorized(error)) return;
    pollFailed = true;
    render();
  } finally {
    if (pollRequest === controller) pollRequest = null;
    if (!controller.signal.aborted) schedulePoll();
  }
}

async function enter(nextMode) {
  if (running || mode || !authStatus || statusRequest) return;
  const admin = nextMode === "admin";
  const passwordSet = authStatus.admin_password_set;
  running = true;
  render();
  showNotice("正在连接管理面板…");
  try {
    if (admin) {
      const credential = passwordSet ? tokenInput.value : tokenInput.value.trim();
      const session = await request("auth/admin/login", { credential });
      token = session.token;
      mustSetPassword = session.must_set_password;
    } else if (authStatus.guest_mode === "password") {
      const session = await request("auth/guest/login", { password: guestPassword.value });
      token = session.token;
    }
    snapshot = await request("state");
    if (admin) requireAdminState(snapshot);
    mode = nextMode;
    selectedChannel = snapshot.channel_id ?? "";
    guestMode.value = authStatus.guest_mode;
    syncGuestPolicyField();
    showNotice("");
  } catch (error) {
    resetSession();
    showNotice(error.status ? error.message : "连接失败，请重试。", true);
    await loadAuthStatus();
  } finally {
    loginForm.reset();
    guestForm.reset();
    running = false;
    render();
    if (mode) logout.focus();
    else if (!authStatus) byID("retry-auth").focus();
    else if (admin) tokenInput.focus();
    else if (authStatus?.guest_mode === "password") guestPassword.focus();
    else byID("guest-button").focus();
    schedulePoll();
  }
}

loginForm.addEventListener("submit", (event) => {
  event.preventDefault();
  enter("admin");
});
guestForm.addEventListener("submit", (event) => {
  event.preventDefault();
  enter("guest");
});

function displayReset(visible) {
  resetting = visible;
  loginForm.reset();
  guestForm.reset();
  resetForm.reset();
  showNotice("");
  render();
  (visible ? byID("reset-token") : tokenInput).focus();
}

byID("show-reset-button").addEventListener("click", () => displayReset(true));
byID("return-login").addEventListener("click", () => displayReset(false));
byID("retry-auth").addEventListener("click", () => {
  showNotice("");
  loadAuthStatus(() => tokenInput.focus());
});
resetForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (running || !resetting || !authStatus) return;
  const password = byID("reset-password").value;
  if (password !== byID("reset-password-confirm").value) {
    showNotice("两次输入的管理员密码不一致。", true);
    byID("reset-password-confirm").focus();
    return;
  }
  running = true;
  render();
  showNotice("正在重置管理员密码…");
  try {
    await request("auth/admin/reset", { token: byID("reset-token").value.trim(), new_password: password });
    resetting = false;
    authStatus = null;
    showNotice("管理员密码已重置，请使用新密码登录。");
    await loadAuthStatus();
  } catch (error) {
    showNotice(error.status ? error.message : "无法重置管理员密码，请重试。", true);
  } finally {
    resetForm.reset();
    running = false;
    render();
    byID(resetting ? "reset-token" : authStatus ? "token" : "retry-auth").focus();
  }
});

async function operate(action, body) {
  if (running || !mode || pollFailed || defaultChannelRequest) return;
  const trigger = document.activeElement;
  const qualityAction = action === "quality";
  const announce = qualityAction ? showQualityNotice : showNotice;
  running = true;
  clearTimeout(pollTimer);
  pollRequest?.abort();
  announce(qualityAction ? "正在提交码率设置…" : "正在提交操作…");
  render();
  try {
    const state = await request(action, body);
    if (!mode) return;
    if (mode === "admin") requireAdminState(state);
    snapshot = state;
    if (qualityAction) bitrateDraft = null;
    announce(qualityAction ? "码率设置已更新。" : "");
  } catch (error) {
    if (!mode || handleUnauthorized(error)) return;
    announce(error.status ? error.message : "无法提交操作，请重试。", true);
  } finally {
    running = false;
    render();
    if (!mode) tokenInput.focus();
    else if (!trigger.disabled) trigger.focus();
    else if (qualityAction && !bitrateSlider.disabled) bitrateSlider.focus();
    else if (action === "move" && !channel.disabled) channel.focus();
    else if (!stream.disabled) stream.focus();
    else logout.focus();
    schedulePoll();
  }
}

defaultChannelInput.addEventListener("input", () => {
  defaultChannelDirty = true;
  showDefaultChannelNotice("");
});

defaultChannelForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (mode !== "admin" || running || defaultChannelRequest) return;
  const controller = new AbortController();
  defaultChannelRequest = controller;
  const draft = defaultChannelInput.value;
  defaultChannelDirty = true;
  clearTimeout(pollTimer);
  pollRequest?.abort();
  showDefaultChannelNotice("正在保存默认频道…");
  render();
  try {
    const result = await request("default-channel", { default_channel: draft }, controller.signal);
    if (controller.signal.aborted) return;
    snapshot.default_channel = result.default_channel;
    defaultChannelInput.value = result.default_channel;
    defaultChannelDirty = false;
    showDefaultChannelNotice("默认频道已保存。");
  } catch (error) {
    if (controller.signal.aborted || handleUnauthorized(error)) return;
    showDefaultChannelNotice(error.status ? error.message : "无法保存默认频道，请重试。", true);
  } finally {
    if (defaultChannelRequest === controller) {
      defaultChannelRequest = null;
      render();
      schedulePoll();
    }
  }
});

logout.addEventListener("click", () => {
  resetSession();
  showNotice("");
  loadAuthStatus(() => tokenInput.focus());
});

byID("show-relay").addEventListener("click", () => displaySettings(false));
byID("show-settings").addEventListener("click", () => {
  if (mode !== "admin") return;
  displaySettings(true);
  if (settingsRevision === null) updateSettings("load");
});
byID("retry-settings").addEventListener("click", () => updateSettings("load"));
passwordMode.addEventListener("change", syncPasswordField);
guestMode.addEventListener("change", syncGuestPolicyField);
adminPasswordForm.addEventListener("submit", (event) => {
  event.preventDefault();
  if (mode !== "admin" || accessRequest) return;
  const password = byID("admin-password").value;
  const confirmation = byID("admin-password-confirm");
  if (password !== confirmation.value) {
    showAccessNotice("两次输入的管理员密码不一致。", true);
    confirmation.focus();
    return;
  }
  saveAccessSettings(adminPasswordForm, "auth/admin/password", { password }, "POST", () => {
    authStatus.admin_password_set = true;
    mustSetPassword = false;
    render();
  }, "管理员密码已保存。");
});
guestPolicyForm.addEventListener("submit", (event) => {
  event.preventDefault();
  if (mode !== "admin" || accessRequest) return;
  const body = { guest_mode: guestMode.value };
  if (body.guest_mode === "password" && guestPolicyPassword.value !== "") {
    body.password = guestPolicyPassword.value;
  }
  saveAccessSettings(guestPolicyForm, "auth/guest-policy", body, "PUT", (policy) => {
    Object.assign(authStatus, policy);
    guestMode.value = authStatus.guest_mode;
    syncGuestPolicyField();
  }, "游客访问方式已保存。");
});
byID("test-settings").addEventListener("click", () => updateSettings("test"));
settingsForm.addEventListener("submit", (event) => {
  event.preventDefault();
  updateSettings("save");
});

channel.addEventListener("change", () => {
  selectedChannel = channel.value;
  render();
});

stream.addEventListener("change", () => {
  selectedStream = stream.value;
  render();
});

byID("move-form").addEventListener("submit", (event) => {
  event.preventDefault();
  if (!move.disabled) operate("move", { channel_id: channel.value });
});

byID("relay-form").addEventListener("submit", (event) => {
  event.preventDefault();
  if (!relay.disabled) operate("relay", { stream_id: stream.value, channel_id: snapshot.channel_id });
});

stop.addEventListener("click", () => {
  if (!stop.disabled) operate("stop", {});
});

qualityPresets.addEventListener("click", (event) => {
  const button = event.target.closest("button[data-preset]");
  if (button && !button.disabled) operate("quality", { preset: button.dataset.preset });
});

bitrateSlider.addEventListener("pointerdown", (event) => {
  if (event.isPrimary && event.button === 0) bitratePointer = event.pointerId;
});

function finishBitrateDrag(event) {
  if (bitratePointer === null || (event.type !== "blur" && event.pointerId !== bitratePointer)) return;
  bitratePointer = null;
  if (mode) render();
}

window.addEventListener("pointerup", finishBitrateDrag);
window.addEventListener("pointercancel", finishBitrateDrag);
window.addEventListener("blur", finishBitrateDrag);

bitrateSlider.addEventListener("input", () => {
  bitrateDraft = bitrateSlider.valueAsNumber;
  showQualityNotice("");
  render();
});

byID("quality-form").addEventListener("submit", (event) => {
  event.preventDefault();
  if (!applyBitrate.disabled) {
    operate("quality", { preset: "custom", bitrate_kbps: bitrateSlider.value });
  }
});

loadAuthStatus();
