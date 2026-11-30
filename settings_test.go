package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const settingsAPIPath = "/api/settings"

func settingsTestConfig(t *testing.T) config {
	t.Helper()
	var cfg config
	cfg.Server.Address = "base.example:9987"
	cfg.Server.IdentityFile = filepath.Join(t.TempDir(), "bot.key")
	cfg.Server.IdentityLevel = 8
	cfg.Server.Nickname = "Base Relay"
	cfg.Server.PasswordEnv = "TS6_TEST_SETTINGS_PASSWORD"
	cfg.Policy.MaxViewers = 8
	cfg.ICE.UDPPort = 50000
	return cfg
}

func openTestSettings(t *testing.T, cfg config) *settingsStore {
	t.Helper()
	store, err := openSettings(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func settingsTestFields(revision string) map[string]string {
	return map[string]string{
		"address": "relay.example", "port": "9998", "nickname": "Edited Relay",
		"password_mode": "keep", "advertise_ip": "192.0.2.1", "revision": revision,
		"stun_urls": "stun:stun.example:3478",
	}
}

func settingsTestHandler(t *testing.T, store *settingsStore) http.Handler {
	t.Helper()
	return newWebHandler(testWebToken, func(context.Context, controlAction) (controlState, error) {
		t.Fatal("settings request reached the live control plane")
		return controlState{}, nil
	}, store)
}

func requestTestSettings(t *testing.T, handler http.Handler, method, path string, fields map[string]string, authorized bool, want int) []byte {
	t.Helper()
	body := ""
	if fields != nil {
		encoded, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		body = string(encoded)
	}
	request := webTestRequest(method, path, body)
	if method == http.MethodPut {
		request.Header.Set("Content-Type", "application/json")
	}
	if !authorized {
		request.Header.Del("Authorization")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != want {
		t.Fatalf("%s %s status = %d, want %d; body = %s", method, path, response.Code, want, response.Body.String())
	}
	return response.Body.Bytes()
}

func decodeTestSettings(t *testing.T, body []byte, secrets ...string) settingsView {
	t.Helper()
	for _, value := range append([]string{`"password"`, `"password_mode"`, `"password_override"`}, secrets...) {
		if strings.Contains(string(body), value) {
			t.Errorf("response exposes a protected password field or value")
		}
	}
	var view settingsView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestSettingsWebAuthorization(t *testing.T) {
	store := openTestSettings(t, settingsTestConfig(t))
	handler := settingsTestHandler(t, store)
	before := store.view()
	fields := settingsTestFields(before.Revision)

	requestTestSettings(t, handler, http.MethodGet, settingsAPIPath, nil, false, http.StatusUnauthorized)
	requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, false, http.StatusUnauthorized)
	requestTestSettings(t, handler, http.MethodPost, settingsAPIPath+"/test", fields, false, http.StatusUnauthorized)
	if after := store.view(); after != before {
		t.Errorf("unauthorized request changed settings from %+v to %+v", before, after)
	}
}

func TestSettingsWebSaveAndReload(t *testing.T) {
	const inherited = "sample-environment-password"
	const changedEnv = "sample-updated-environment-password"
	const replacement = "sample-replacement-password"
	cfg := settingsTestConfig(t)
	t.Setenv(cfg.Server.PasswordEnv, inherited)
	store := openTestSettings(t, cfg)
	handler := settingsTestHandler(t, store)
	get := func() settingsView {
		return decodeTestSettings(t, requestTestSettings(t, handler, http.MethodGet, settingsAPIPath, nil, true, http.StatusOK), inherited, changedEnv, replacement)
	}
	initial := get()
	if initial.Address != "base.example" || initial.Port != "9987" || initial.Nickname != "Base Relay" ||
		initial.ICEUDPPort != 50000 || !initial.HasPassword || initial.Revision == "" {
		t.Fatalf("initial settings = %+v", initial)
	}

	save := func(mode, password string) settingsView {
		t.Helper()
		before := get()
		_, changed := store.snapshot()
		fields := settingsTestFields(before.Revision)
		fields["password_mode"] = mode
		if password != "" {
			fields["password"] = password
		}
		view := decodeTestSettings(t, requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, true, http.StatusOK), inherited, changedEnv, replacement)
		if view.Revision == before.Revision || get() != view {
			t.Fatalf("save did not publish revision %q", view.Revision)
		}
		select {
		case <-changed:
		default:
			t.Fatal("save did not notify the connection loop")
		}
		return view
	}
	reload := func(view settingsView, wantPassword string) {
		t.Helper()
		store = openTestSettings(t, cfg)
		handler = settingsTestHandler(t, store)
		current, _ := store.snapshot()
		if get() != view || current.serverPassword() != wantPassword {
			t.Fatal("settings or effective password changed on reload")
		}
	}

	view := save("keep", "")
	if view.Address != "relay.example" || view.Port != "9998" || view.Nickname != "Edited Relay" ||
		view.AdvertiseIP != "192.0.2.1" || view.STUNURLs != "stun:stun.example:3478" ||
		view.ICEUDPPort != 50000 || !view.HasPassword {
		t.Fatalf("saved settings = %+v", view)
	}
	path := filepath.Join(filepath.Dir(cfg.Server.IdentityFile), "settings.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(inherited)) {
		t.Fatal("inherited password was persisted")
	}
	t.Setenv(cfg.Server.PasswordEnv, changedEnv)
	reload(view, changedEnv)

	view = save("set", replacement)
	if !view.HasPassword {
		t.Fatal("replacement password is missing")
	}
	reload(view, replacement)
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Errorf("settings file mode = %04o, want 0600", info.Mode().Perm())
		}
	}

	view = save("clear", "")
	if view.HasPassword {
		t.Fatal("password is still active after clearing")
	}
	reload(view, "")
}

func TestSettingsWebRejectedUpdatesPreserveState(t *testing.T) {
	cfg := settingsTestConfig(t)
	t.Setenv(cfg.Server.PasswordEnv, "")
	store := openTestSettings(t, cfg)
	handler := settingsTestHandler(t, store)
	previousRevision := store.view().Revision
	requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, settingsTestFields(previousRevision), true, http.StatusOK)
	before := store.view()
	_, changed := store.snapshot()
	path := filepath.Join(filepath.Dir(cfg.Server.IdentityFile), "settings.json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, field, value string
		status             int
	}{
		{"invalid port", "port", "65536", http.StatusBadRequest},
		{"invalid password mode", "password_mode", "replace", http.StatusBadRequest},
		{"unknown field", "ice_udp_port", "50001", http.StatusBadRequest},
		{"stale revision", "revision", previousRevision, http.StatusConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fields := settingsTestFields(before.Revision)
			fields["nickname"] = "Rejected Relay"
			fields[test.field] = test.value
			requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, true, test.status)
			if after := store.view(); after != before {
				t.Errorf("rejected update changed view from %+v to %+v", before, after)
			}
			select {
			case <-changed:
				t.Error("rejected update notified the connection loop")
			default:
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(data, original) {
				t.Error("rejected update changed the persisted settings")
			}
		})
	}
}

func TestSettingsWebDefaultChannelOptionalUpdate(t *testing.T) {
	cfg := settingsTestConfig(t)
	store := openTestSettings(t, cfg)
	handler := settingsTestHandler(t, store)
	fields := settingsTestFields(store.view().Revision)
	fields["default_channel"] = "Lobby"
	save := func(want string) {
		t.Helper()
		body := requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, true, http.StatusOK)
		view := decodeTestSettings(t, body)
		if view.DefaultChannel != want || view.Revision == fields["revision"] {
			t.Fatalf("saved default channel = %q, want %q; revision = %q", view.DefaultChannel, want, view.Revision)
		}
		if reloaded := openTestSettings(t, cfg).view(); reloaded.DefaultChannel != want {
			t.Fatalf("reloaded default channel = %q, want %q", reloaded.DefaultChannel, want)
		}
		fields["revision"] = view.Revision
	}
	save("Lobby")
	delete(fields, "default_channel")
	save("Lobby")
	fields["default_channel"] = ""
	save("")
}

func TestSettingsLiveHandshake(t *testing.T) {
	host, port := settingsLiveAddress(t)
	cfg := settingsTestConfig(t)
	t.Setenv(cfg.Server.PasswordEnv, "")
	store := openTestSettings(t, cfg)
	before := store.view()
	fields := settingsTestFields(before.Revision)
	fields["address"], fields["port"] = host, port
	if password := os.Getenv("TS6_SETTINGS_TEST_PASSWORD"); password != "" {
		fields["password_mode"], fields["password"] = "set", password
	}
	body := requestTestSettings(t, settingsTestHandler(t, store), http.MethodPost, settingsAPIPath+"/test", fields, true, http.StatusOK)
	var result struct {
		ElapsedMS *int64 `json:"elapsed_ms"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if result.ElapsedMS == nil || *result.ElapsedMS < 0 {
		t.Fatalf("invalid handshake duration in %s", body)
	}
	if store.view() != before {
		t.Error("connection test saved the draft")
	}
}

func settingsLiveAddress(t *testing.T) (string, string) {
	t.Helper()
	address := os.Getenv("TS6_SETTINGS_TEST_ADDR")
	if address == "" {
		t.Skip("set TS6_SETTINGS_TEST_ADDR to test a TS6 server")
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	return host, port
}

func TestSettingsLiveReconnect(t *testing.T) {
	host, port := settingsLiveAddress(t)
	cfg := settingsTestConfig(t)
	t.Setenv(cfg.Server.PasswordEnv, os.Getenv("TS6_SETTINGS_TEST_PASSWORD"))
	cfg.Server.Address = ""
	cfg.Web.Enabled, cfg.Web.Listen, cfg.Web.TokenEnv = true, "127.0.0.1:8080", "TS6_WEB_TEST_TOKEN"
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	cfg.ICE.UDPPort = socket.LocalAddr().(*net.UDPAddr).Port
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	store := openTestSettings(t, cfg)
	controls := &controlPlane{}
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	id, err := loadIdentity(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	heartbeat := filepath.Join(t.TempDir(), "health")
	go func() {
		done <- runConfigured(ctx, store, id, controls, heartbeat)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("configured loop did not exit after cancellation")
		}
	})
	initial, err := controls.request(ctx, controlAction{Kind: "state"})
	if err != nil || initial.Online || initial.Phase != "offline" {
		t.Fatalf("initial control state = %+v, error = %v", initial, err)
	}
	handler := settingsTestHandler(t, store)
	fields := settingsTestFields(store.view().Revision)
	fields["address"], fields["port"] = host, port
	requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, true, http.StatusOK)
	first := waitSettingsLiveSession(t, ctx, done, controls, nil)

	time.Sleep(2 * time.Second)
	fields["revision"] = store.view().Revision
	fields["nickname"] = "Updated Relay"
	requestTestSettings(t, handler, http.MethodPut, settingsAPIPath, fields, true, http.StatusOK)
	waitSettingsLiveSession(t, ctx, done, controls, first)
	select {
	case <-first.done:
	default:
		t.Error("original control session is still running after reconfiguration")
	}
}

func waitSettingsLiveSession(t *testing.T, ctx context.Context, done <-chan error, controls *controlPlane, old *controlSession) *controlSession {
	t.Helper()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		session := controls.session.Load()
		if session != nil && session != old {
			state, err := controls.request(ctx, controlAction{Kind: "state"})
			if err == nil && state.Online && controls.session.Load() == session {
				return session
			}
		}
		select {
		case err := <-done:
			t.Fatalf("configured loop exited before a new session came online: %v", err)
		case <-ctx.Done():
			t.Fatalf("waiting for a new online control session: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}
