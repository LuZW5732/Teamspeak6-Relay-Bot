package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
)

//go:embed web/*.html web/*.js web/*.css
var webAssets embed.FS

func startWeb(ctx context.Context, cfg config, controls *controlPlane, settings *settingsStore) (stop func(), err error) {
	if !cfg.Web.Enabled {
		return func() {}, nil
	}
	auth, err := openWebAuth(cfg.Server.IdentityFile, os.Getenv(cfg.Web.TokenEnv))
	if err != nil {
		return nil, fmt.Errorf("open web authentication: %w", err)
	}
	listener, err := net.Listen("tcp", cfg.Web.Listen)
	if err != nil {
		return nil, fmt.Errorf("listen for web management: %w", err)
	}
	server := &http.Server{
		Handler:           newWebHandlerWithAuth(auth, controls.request, settings),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      35 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 << 10,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	var shutdown sync.Once
	closeServer := func() {
		shutdown.Do(func() {
			deadline, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := server.Shutdown(deadline); err != nil {
				_ = server.Close()
			}
		})
	}
	slog.Info("web management listening", "address", listener.Addr())
	if auth.status().AdminPasswordSet {
		slog.Info("web admin password configured", "token_file", auth.tokenFile())
	} else {
		slog.Info("web initial admin token ready", "token", auth.initialToken(), "token_file", auth.tokenFile())
	}
	stopCallback := context.AfterFunc(ctx, closeServer)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("web management server stopped unexpectedly")
		}
	}()
	return func() {
		stopCallback()
		closeServer()
	}, nil
}

func newWebHandler(token string, request func(context.Context, controlAction) (controlState, error), stores ...*settingsStore) http.Handler {
	var settings *settingsStore
	if len(stores) > 0 {
		settings = stores[0]
	}
	return newWebHandlerWithAuth(newMemoryWebAuth(token), request, settings)
}

func newWebHandlerWithAuth(auth *webAuthStore, request func(context.Context, controlAction) (controlState, error), settings *settingsStore) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Cache-Control", "no-store")
		header.Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'; object-src 'none'")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")

		path, isAPI := strings.CutPrefix(r.URL.EscapedPath(), "/api/")
		if !isAPI {
			serveWebAsset(w, r)
			return
		}
		if strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") || !validWebOrigin(r) {
			writeWebError(w, http.StatusForbidden, "禁止跨站请求。")
			return
		}
		bearer := webBearer(r)
		isAdmin := auth.isAdminBearer(bearer)
		switch path {
		case "auth/status", "auth/admin/login", "auth/admin/reset", "auth/guest/login":
			serveWebAuth(w, r, path, auth, bearer)
			return
		}
		if (path == "settings" || path == "settings/test" || path == "default-channel" ||
			path == "auth/admin/password" || path == "auth/guest-policy") && !isAdmin {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeWebError(w, http.StatusUnauthorized, "管理员令牌无效。")
			return
		}

		if path == "auth/admin/password" || path == "auth/guest-policy" {
			serveWebAuth(w, r, path, auth, bearer)
			return
		}
		if path == "settings" || path == "settings/test" {
			serveWebSettings(w, r, path, settings)
			return
		}
		if path == "default-channel" {
			serveDefaultChannel(w, r, settings)
			return
		}

		method := http.MethodPost
		switch path {
		case "state":
			method = http.MethodGet
		case "relay", "stop", "move", "quality":
		default:
			writeWebError(w, http.StatusNotFound, "接口不存在。")
			return
		}
		if !isAdmin && !auth.guestOpen() && !auth.isGuestBearer(bearer) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeWebError(w, http.StatusUnauthorized, "需要游客密码或管理员登录。")
			return
		}
		if r.Method != method {
			w.Header().Set("Allow", method)
			writeWebError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
			return
		}

		action := controlAction{Kind: path}
		if method == http.MethodPost && !decodeWebAction(w, r, &action) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		state, err := request(ctx, action)
		if err != nil {
			writeWebRequestError(w, err)
			return
		}
		var defaultChannel *string
		if isAdmin {
			if settings != nil {
				cfg, _ := settings.snapshot()
				state.DefaultChannel = cfg.Server.DefaultChannel
			}
			defaultChannel = &state.DefaultChannel
		}
		// Override the embedded field so only administrators receive it.
		writeWebJSON(w, http.StatusOK, struct {
			controlState
			DefaultChannel *string `json:"default_channel,omitempty"`
		}{state, defaultChannel})
	})
}

func webBearer(r *http.Request) string {
	scheme, provided, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if len(r.Header.Values("Authorization")) != 1 || !strings.EqualFold(scheme, "Bearer") {
		return ""
	}
	return provided
}

func serveWebAuth(w http.ResponseWriter, r *http.Request, path string, auth *webAuthStore, bearer string) {
	method := http.MethodPost
	var required []string
	switch path {
	case "auth/status":
		method = http.MethodGet
	case "auth/admin/login":
		required = []string{"credential"}
	case "auth/admin/reset":
		required = []string{"token", "new_password"}
	case "auth/admin/password", "auth/guest/login":
		required = []string{"password"}
	case "auth/guest-policy":
		method = http.MethodPut
		required = []string{"guest_mode"}
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeWebError(w, http.StatusMethodNotAllowed, "请求方法不支持。")
		return
	}
	if method == http.MethodGet {
		writeWebJSON(w, http.StatusOK, auth.status())
		return
	}
	fields, ok := decodeWebFields(w, r, 4<<10)
	if !ok {
		return
	}
	extra := 0
	if _, found := fields["password"]; path == "auth/guest-policy" && found {
		extra = 1
	}
	valid := len(fields) == len(required)+extra
	for _, name := range required {
		_, found := fields[name]
		valid = valid && found
	}
	if !valid {
		writeWebError(w, http.StatusBadRequest, "请求字段不符合此操作的要求。")
		return
	}

	var result any = map[string]bool{"ok": true}
	var err error
	switch path {
	case "auth/admin/login":
		var token string
		var mustSetPassword bool
		token, mustSetPassword, err = auth.loginAdmin(fields["credential"])
		result = struct {
			Token           string `json:"token"`
			Role            string `json:"role"`
			MustSetPassword bool   `json:"must_set_password"`
		}{token, "admin", mustSetPassword}
	case "auth/admin/reset":
		err = auth.resetAdminPassword(fields["token"], fields["new_password"])
	case "auth/guest/login":
		var token string
		token, err = auth.loginGuest(fields["password"])
		result = map[string]string{"token": token, "role": "guest"}
	case "auth/admin/password", "auth/guest-policy":
		result, err = updateWebAuth(auth, path, bearer, fields)
	}
	if errors.Is(err, errWebCredential) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeWebError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if err != nil {
		writeWebRequestError(w, err)
		return
	}
	writeWebJSON(w, http.StatusOK, result)
}

func updateWebAuth(auth *webAuthStore, path, bearer string, fields map[string]string) (any, error) {
	auth.mu.Lock()
	defer auth.mu.Unlock()
	// Recheck after decoding the body in case a reset invalidated this session.
	if !auth.hasAdminSession(bearer) {
		return nil, errWebCredential
	}
	if path == "auth/admin/password" {
		return map[string]bool{"ok": true}, auth.saveAdminPassword(fields["password"])
	}
	if err := auth.saveGuestPolicy(fields["guest_mode"], fields["password"]); err != nil {
		return nil, err
	}
	return struct {
		GuestMode        string `json:"guest_mode"`
		GuestPasswordSet bool   `json:"guest_password_set"`
	}{auth.saved.GuestMode, auth.saved.GuestPasswordHash != ""}, nil
}

func serveDefaultChannel(w http.ResponseWriter, r *http.Request, settings *settingsStore) {
	if settings == nil {
		writeWebError(w, http.StatusNotFound, "接口不存在。")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeWebError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	fields, ok := decodeWebFields(w, r, 4<<10)
	if !ok {
		return
	}
	// Require the exact field name. decodeWebFields also rejects duplicate keys.
	channel, found := fields["default_channel"]
	if !found || len(fields) != 1 {
		writeWebError(w, http.StatusBadRequest, "请求字段不符合此操作的要求。")
		return
	}
	channel, err := settings.setDefaultChannel(channel)
	if err != nil {
		writeWebRequestError(w, err)
		return
	}
	writeWebJSON(w, http.StatusOK, struct {
		DefaultChannel string `json:"default_channel"`
	}{DefaultChannel: channel})
}

func serveWebSettings(w http.ResponseWriter, r *http.Request, path string, settings *settingsStore) {
	if settings == nil {
		writeWebError(w, http.StatusNotFound, "接口不存在。")
		return
	}
	if path == "settings" && r.Method == http.MethodGet {
		writeWebJSON(w, http.StatusOK, settings.view())
		return
	}
	method, allowed := http.MethodPut, "GET, PUT"
	if path == "settings/test" {
		method, allowed = http.MethodPost, http.MethodPost
	}
	if r.Method != method {
		w.Header().Set("Allow", allowed)
		writeWebError(w, http.StatusMethodNotAllowed, "请求方法不受支持。")
		return
	}
	fields, ok := decodeWebFields(w, r, 16<<10)
	if !ok {
		return
	}
	if r.Method == http.MethodPut {
		view, err := settings.save(fields)
		if err != nil {
			writeWebRequestError(w, err)
			return
		}
		writeWebJSON(w, http.StatusOK, view)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	result, err := settings.test(ctx, fields)
	if err != nil {
		writeWebRequestError(w, err)
		return
	}
	writeWebJSON(w, http.StatusOK, result)
}

func validWebOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 || strings.ContainsAny(origins[0], "#, \t\r\n") {
		return false
	}
	origin, err := url.Parse(origins[0])
	return err == nil && (origin.Scheme == "http" || origin.Scheme == "https") &&
		origin.User == nil && origin.Hostname() != "" && origin.Path == "" &&
		!origin.ForceQuery && origin.RawQuery == "" && strings.EqualFold(origin.Host, r.Host)
}

func serveWebAsset(w http.ResponseWriter, r *http.Request) {
	var name, mediaType string
	switch r.URL.EscapedPath() {
	case "/", "/index.html":
		name, mediaType = "index.html", "text/html; charset=utf-8"
	case "/app.js":
		name, mediaType = "app.js", "text/javascript; charset=utf-8"
	case "/style.css":
		name, mediaType = "style.css", "text/css; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	body, err := webAssets.ReadFile("web/" + name)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", mediaType)
	_, _ = w.Write(body)
}

func decodeWebAction(w http.ResponseWriter, r *http.Request, action *controlAction) bool {
	fields, ok := decodeWebFields(w, r, 4<<10)
	if !ok {
		return false
	}
	switch action.Kind {
	case "stop":
		if len(fields) == 0 {
			return true
		}
	case "move":
		if _, hasChannel := fields["channel_id"]; hasChannel && len(fields) == 1 {
			return setWebChannel(w, fields["channel_id"], action)
		}
	case "relay":
		if _, hasChannel := fields["channel_id"]; hasChannel && len(fields) == 2 && strings.TrimSpace(fields["stream_id"]) != "" {
			action.StreamID = stream.ID(fields["stream_id"])
			return setWebChannel(w, fields["channel_id"], action)
		}
	case "quality":
		preset := fields["preset"]
		bitrate, hasBitrate := fields["bitrate_kbps"]
		if strings.TrimSpace(preset) == "" {
			break
		}
		if !hasBitrate {
			if len(fields) == 1 && preset != "custom" {
				action.Preset = preset
				return true
			}
			break
		}
		if len(fields) == 2 {
			kbps, err := strconv.ParseUint(bitrate, 10, strconv.IntSize-1)
			if err == nil && (preset == "custom" || kbps == 0) {
				action.Preset = preset
				action.BitrateKbps = int(kbps)
				return true
			}
		}
	}
	writeWebError(w, http.StatusBadRequest, "请求字段不符合此操作的要求。")
	return false
}

func decodeWebFields(w http.ResponseWriter, r *http.Request, maxBody int64) (map[string]string, bool) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeWebError(w, http.StatusUnsupportedMediaType, "请求必须使用 application/json。")
		return nil, false
	}
	tooLarge := fmt.Sprintf("请求内容超过 %d KB。", maxBody>>10)
	if r.ContentLength > maxBody {
		writeWebError(w, http.StatusRequestEntityTooLarge, tooLarge)
		return nil, false
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	fields, err := readWebFields(json.NewDecoder(r.Body))
	if err != nil {
		var limitErr *http.MaxBytesError
		if errors.As(err, &limitErr) {
			writeWebError(w, http.StatusRequestEntityTooLarge, tooLarge)
		} else {
			writeWebError(w, http.StatusBadRequest, "请求必须是一个字段值均为字符串的 JSON 对象。")
		}
		return nil, false
	}
	return fields, true
}

func setWebChannel(w http.ResponseWriter, value string, action *controlAction) bool {
	channel, err := strconv.ParseUint(value, 10, 64)
	if err != nil || channel == 0 {
		writeWebError(w, http.StatusBadRequest, "频道 ID 必须是有效的十进制字符串。")
		return false
	}
	action.ChannelID = teamspeak.ChannelID(channel)
	return true
}

func readWebFields(decoder *json.Decoder) (map[string]string, error) {
	invalid := errors.New("invalid JSON object")
	start, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	if start != json.Delim('{') {
		return nil, invalid
	}
	fields := make(map[string]string)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, ok := key.(string)
		if !ok {
			return nil, invalid
		}
		if _, duplicate := fields[name]; duplicate {
			return nil, invalid
		}
		value, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		text, ok := value.(string)
		if !ok {
			return nil, invalid
		}
		fields[name] = text
	}
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, invalid
	}
	return fields, nil
}

func writeWebRequestError(w http.ResponseWriter, err error) {
	var controlErr *controlError
	if errors.As(err, &controlErr) {
		writeWebError(w, controlErr.Status, controlErr.Message)
	} else if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		writeWebError(w, http.StatusServiceUnavailable, "请求未能及时完成。")
	} else {
		writeWebError(w, http.StatusInternalServerError, "管理请求处理失败。")
	}
}

func writeWebError(w http.ResponseWriter, status int, message string) {
	writeWebJSON(w, status, struct {
		Error string `json:"error"`
	}{Error: message})
}

func writeWebJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
