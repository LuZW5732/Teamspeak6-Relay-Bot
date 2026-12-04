package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const testWebToken = "test-abcdefghijklmnopqrstuvwx12345678"

func webTestRequest(method, path, body string) *http.Request {
	request := httptest.NewRequest(method, "https://relay.example"+path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+testWebToken)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	return request
}

func TestWebPolicyRejectsRequestsBeforeDispatch(t *testing.T) {
	tests := []struct {
		name, method, path, body string
		headers                  map[string]string
		want                     int
	}{
		{
			name: "foreign origin", method: http.MethodPost, path: "/api/stop", body: `{}`,
			headers: map[string]string{"Origin": "https://other.example"}, want: http.StatusForbidden,
		},
		{
			name: "cross-site fetch", method: http.MethodGet, path: "/api/state",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden,
		},
		{
			name: "cross-site rejected before admin authentication", method: http.MethodGet, path: "/api/settings",
			headers: map[string]string{"Origin": "https://other.example"}, want: http.StatusForbidden,
		},
		{
			name: "invalid channel", method: http.MethodPost, path: "/api/move",
			body: `{"channel_id":"invalid"}`, want: http.StatusBadRequest,
		},
		{
			name: "missing stream", method: http.MethodPost, path: "/api/relay",
			body: `{"channel_id":"7"}`, want: http.StatusBadRequest,
		},
		{
			name: "trailing JSON", method: http.MethodPost, path: "/api/stop",
			body: `{} {}`, want: http.StatusBadRequest,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
				t.Errorf("unexpected action %+v", action)
				return controlState{}, nil
			})
			request := webTestRequest(test.method, test.path, test.body)
			request.Header.Del("Authorization")
			for key, value := range test.headers {
				request.Header.Set(key, value)
			}
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, test.want, recorder.Body.String())
			}
		})
	}
}

func TestWebRequiresAdminTokenForSettings(t *testing.T) {
	store := openTestSettings(t, settingsTestConfig(t))
	handler := settingsTestHandler(t, store)
	initial := store.view()
	tests := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/settings", ""},
		{http.MethodPut, "/api/settings", `{}`},
		{http.MethodPost, "/api/settings/test", `{}`},
		{http.MethodPost, "/api/default-channel", `{"default_channel":"Lobby"}`},
	}
	for _, test := range tests {
		t.Run(test.method+" "+test.path, func(t *testing.T) {
			for _, credential := range []struct{ name, bearer string }{
				{"missing token", ""},
				{"incorrect token", "Bearer incorrect"},
			} {
				t.Run(credential.name, func(t *testing.T) {
					request := webTestRequest(test.method, test.path, test.body)
					request.Header.Del("Authorization")
					if credential.bearer != "" {
						request.Header.Set("Authorization", credential.bearer)
					}
					if test.method == http.MethodPut {
						request.Header.Set("Content-Type", "application/json")
					}
					request.Header.Set("Origin", "https://relay.example")
					recorder := httptest.NewRecorder()
					handler.ServeHTTP(recorder, request)
					if recorder.Code != http.StatusUnauthorized || recorder.Header().Get("WWW-Authenticate") != "Bearer" {
						t.Fatalf("status = %d, WWW-Authenticate = %q; body = %s",
							recorder.Code, recorder.Header().Get("WWW-Authenticate"), recorder.Body.String())
					}
					var response struct {
						Error string `json:"error"`
					}
					if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
						t.Fatal(err)
					}
					if response.Error != "管理员令牌无效。" {
						t.Fatalf("error = %q", response.Error)
					}
				})
			}
		})
	}
	if after := store.view(); after != initial {
		t.Fatalf("unauthorized requests changed settings from %+v to %+v", initial, after)
	}
}

func TestWebQualityAuthorizationAndState(t *testing.T) {
	auth := newMemoryWebAuth(testWebToken)
	wantAction := controlAction{Kind: "quality", Preset: "custom", BitrateKbps: 1800}
	calls := 0
	handler := newWebHandlerWithAuth(auth, func(_ context.Context, action controlAction) (controlState, error) {
		calls++
		if action != wantAction {
			t.Errorf("action = %+v, want %+v", action, wantAction)
		}
		return controlState{Online: true, Phase: "published", DefaultChannel: "Lobby", VideoCodec: "H264",
			SourceWidth: 1920, SourceHeight: 1080, CurrentBitrateKbps: 1600, SourceBitrateKbps: 3000,
			MaxBitrateKbps: 3000, TargetBitrateKbps: 1800, QualityPreset: "custom"}, nil
	}, nil)
	check := func(t *testing.T, bearer string, wantStatus int, admin bool) {
		t.Helper()
		request := webTestRequest(http.MethodPost, "/api/quality", `{"preset":"custom","bitrate_kbps":"1800"}`)
		request.Header.Del("Authorization")
		if bearer != "" {
			request.Header.Set("Authorization", "Bearer "+bearer)
		}
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != wantStatus {
			t.Fatalf("status = %d, want %d; body = %s", recorder.Code, wantStatus, recorder.Body.String())
		}
		if wantStatus == http.StatusUnauthorized {
			if got := recorder.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("WWW-Authenticate = %q, want Bearer", got)
			}
			return
		}
		var response map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		for key, want := range map[string]any{
			"online": true, "phase": "published", "video_codec": "H264", "quality_preset": "custom",
			"source_width": float64(1920), "source_height": float64(1080), "current_bitrate_kbps": float64(1600),
			"source_bitrate_kbps": float64(3000), "max_bitrate_kbps": float64(3000), "target_bitrate_kbps": float64(1800),
		} {
			if got := response[key]; got != want {
				t.Errorf("%s = %v, want %v", key, got, want)
			}
		}
		if _, present := response["default_channel"]; present != admin {
			t.Errorf("default_channel present = %t, want %t", present, admin)
		}
	}
	t.Run("open guest", func(t *testing.T) { check(t, "", http.StatusOK, false) })
	const password = "guest-test-password"
	if err := auth.setGuestPolicy("password", password); err != nil {
		t.Fatal(err)
	}
	t.Run("locked guest", func(t *testing.T) { check(t, "", http.StatusUnauthorized, false) })
	t.Run("invalid token", func(t *testing.T) { check(t, "incorrect", http.StatusUnauthorized, false) })
	guest, err := auth.loginGuest(password)
	if err != nil {
		t.Fatal(err)
	}
	admin, _, err := auth.loginAdmin(testWebToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("guest bearer", func(t *testing.T) { check(t, guest, http.StatusOK, false) })
	t.Run("admin bearer", func(t *testing.T) { check(t, admin, http.StatusOK, true) })
	if calls != 3 {
		t.Errorf("control calls = %d, want 3", calls)
	}
}

func TestWebQualityRequestValidation(t *testing.T) {
	tests := []struct {
		name, method, body string
		want               int
	}{
		{"read", http.MethodGet, "", http.StatusMethodNotAllowed},
		{"missing preset", http.MethodPost, `{"bitrate_kbps":"1200"}`, http.StatusBadRequest},
		{"blank preset", http.MethodPost, `{"preset":" "}`, http.StatusBadRequest},
		{"missing custom bitrate", http.MethodPost, `{"preset":"custom"}`, http.StatusBadRequest},
		{"numeric bitrate", http.MethodPost, `{"preset":"custom","bitrate_kbps":1200}`, http.StatusBadRequest},
		{"negative bitrate", http.MethodPost, `{"preset":"custom","bitrate_kbps":"-1"}`, http.StatusBadRequest},
		{"non-decimal bitrate", http.MethodPost, `{"preset":"custom","bitrate_kbps":"0xff"}`, http.StatusBadRequest},
		{"out of range bitrate", http.MethodPost, `{"preset":"custom","bitrate_kbps":"18446744073709551616"}`, http.StatusBadRequest},
		{"preset with override", http.MethodPost, `{"preset":"original","bitrate_kbps":"1200"}`, http.StatusBadRequest},
		{"unexpected field", http.MethodPost, `{"preset":"original","extra":"0"}`, http.StatusBadRequest},
		{"duplicate preset", http.MethodPost, `{"preset":"original","preset":"custom"}`, http.StatusBadRequest},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
				t.Errorf("unexpected action %+v", action)
				return controlState{}, nil
			})
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, webTestRequest(test.method, "/api/quality", test.body))
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, test.want, recorder.Body.String())
			}
		})
	}
}

func TestWebDispatchesControlActions(t *testing.T) {
	tests := []struct {
		method, kind, body string
		want               controlAction
	}{
		{http.MethodGet, "state", "", controlAction{Kind: "state"}},
		{http.MethodPost, "relay", `{"stream_id":"source-123","channel_id":"7"}`, controlAction{Kind: "relay", ChannelID: 7, StreamID: "source-123"}},
		{http.MethodPost, "move", `{"channel_id":"42"}`, controlAction{Kind: "move", ChannelID: 42}},
		{http.MethodPost, "stop", `{}`, controlAction{Kind: "stop"}},
		{http.MethodPost, "quality", `{"preset":"original"}`, controlAction{Kind: "quality", Preset: "original"}},
		{http.MethodPost, "quality", `{"preset":"original","bitrate_kbps":"0"}`, controlAction{Kind: "quality", Preset: "original"}},
	}
	for _, test := range tests {
		t.Run(test.kind, func(t *testing.T) {
			var got []controlAction
			handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
				got = append(got, action)
				return controlState{Online: true, ChannelID: "42", Phase: "idle", DefaultChannel: "Control channel"}, nil
			})
			request := webTestRequest(test.method, "/api/"+test.kind, test.body)
			request.Header.Del("Authorization")
			request.Header.Set("Origin", "https://relay.example")
			request.Header.Set("Sec-Fetch-Site", "same-origin")
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK || len(got) != 1 || got[0] != test.want {
				t.Fatalf("status = %d, actions = %+v, want action %+v; body = %s", recorder.Code, got, test.want, recorder.Body.String())
			}
			var state controlState
			if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
			if !state.Online || state.ChannelID != "42" || state.Phase != "idle" {
				t.Fatalf("state = %+v", state)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(recorder.Body.Bytes(), &fields); err != nil {
				t.Fatal(err)
			}
			if _, exists := fields["default_channel"]; exists {
				t.Fatalf("guest response includes default_channel: %s", recorder.Body.String())
			}
		})
	}
}

func TestWebOfflineStateAndWriteError(t *testing.T) {
	const offlineMessage = "connection unavailable"
	handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
		if action.Kind == "state" {
			return controlState{Phase: "offline"}, nil
		}
		if action.Kind != "stop" {
			t.Errorf("unexpected action %+v", action)
		}
		return controlState{}, &controlError{Status: http.StatusServiceUnavailable, Message: offlineMessage}
	})

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, webTestRequest(http.MethodGet, "/api/state", ""))
	if recorder.Code != http.StatusOK {
		t.Fatalf("state status = %d; body = %s", recorder.Code, recorder.Body.String())
	}
	var state controlState
	if err := json.Unmarshal(recorder.Body.Bytes(), &state); err != nil {
		t.Fatal(err)
	}
	if state.Online || state.ChannelID != "" || state.Phase != "offline" {
		t.Fatalf("offline state = %+v", state)
	}

	recorder = httptest.NewRecorder()
	handler.ServeHTTP(recorder, webTestRequest(http.MethodPost, "/api/stop", `{}`))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("stop status = %d; body = %s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Error != offlineMessage {
		t.Fatalf("error = %q, want %q", response.Error, offlineMessage)
	}
}

func TestWebDefaultChannelSaveAndReload(t *testing.T) {
	for _, online := range []bool{false, true} {
		t.Run(strconv.FormatBool(online), func(t *testing.T) {
			cfg := settingsTestConfig(t)
			if !online {
				cfg.Server.Address = ""
				cfg.Web.Enabled = true
				cfg.Web.Listen = "127.0.0.1:8080"
				cfg.Web.TokenEnv = "TS6_RELAY_WEB_TOKEN"
			}
			store := openTestSettings(t, cfg)
			baseline := store.view()
			_, changed := store.snapshot()
			var actions []controlAction
			handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
				actions = append(actions, action)
				return controlState{Online: online, DefaultChannel: "Control channel"}, nil
			}, store)
			body := requestTestSettings(t, handler, http.MethodPost, "/api/default-channel",
				map[string]string{"default_channel": "  Lobby  "}, true, http.StatusOK)
			var result map[string]string
			if err := json.Unmarshal(body, &result); err != nil {
				t.Fatal(err)
			}
			if len(result) != 1 || result["default_channel"] != "Lobby" {
				t.Fatalf("save response = %s", body)
			}
			if len(actions) != 0 {
				t.Fatalf("default channel save reached the control plane: %+v", actions)
			}
			saved := store.view()
			previousRevision, err := strconv.ParseUint(baseline.Revision, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			if saved.Revision != strconv.FormatUint(previousRevision+1, 10) || saved.DefaultChannel != "Lobby" {
				t.Fatalf("saved settings = %+v; previous revision = %q", saved, baseline.Revision)
			}
			select {
			case <-changed:
				t.Fatal("default channel save notified the connection loop")
			default:
			}
			reloaded := openTestSettings(t, cfg).view()
			if reloaded.DefaultChannel != "Lobby" || reloaded.Address != baseline.Address {
				t.Fatalf("reloaded settings = %+v", reloaded)
			}
			body = requestTestSettings(t, handler, http.MethodGet, "/api/state", nil, true, http.StatusOK)
			var state struct {
				Online         bool   `json:"online"`
				DefaultChannel string `json:"default_channel"`
			}
			if err := json.Unmarshal(body, &state); err != nil {
				t.Fatal(err)
			}
			if state.Online != online || state.DefaultChannel != "Lobby" {
				t.Fatalf("state response = %s", body)
			}
			body = requestTestSettings(t, handler, http.MethodGet, "/api/state", nil, false, http.StatusOK)
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			if _, exists := fields["default_channel"]; exists {
				t.Fatalf("guest response includes default_channel: %s", body)
			}
			if len(actions) != 2 || actions[0].Kind != "state" || actions[1].Kind != "state" {
				t.Fatalf("state request actions = %+v", actions)
			}
		})
	}
}

func TestWebDefaultChannelRejectsMalformedRequests(t *testing.T) {
	store := openTestSettings(t, settingsTestConfig(t))
	handler := settingsTestHandler(t, store)
	initial := store.view()
	tests := []struct {
		name, body string
	}{
		{"missing field", `{}`},
		{"unknown field", `{"default_channel":"Lobby","channel_id":"42"}`},
		{"duplicate field", `{"default_channel":"Lobby","default_channel":"Other"}`},
		{"non-string field", `{"default_channel":42}`},
		{"null field", `{"default_channel":null}`},
		{"trailing JSON", `{"default_channel":"Lobby"} {}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, webTestRequest(http.MethodPost, "/api/default-channel", test.body))
			if recorder.Code != http.StatusBadRequest || store.view() != initial {
				t.Fatalf("status = %d; body = %s; settings = %+v", recorder.Code, recorder.Body.String(), store.view())
			}
		})
	}
}

func TestWebHTMLSecurityHeaders(t *testing.T) {
	handler := newWebHandler(testWebToken, func(_ context.Context, action controlAction) (controlState, error) {
		t.Errorf("unexpected action %+v", action)
		return controlState{}, nil
	})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://relay.example/", nil))
	if recorder.Code != http.StatusOK || !strings.HasPrefix(recorder.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("status = %d, content type = %q", recorder.Code, recorder.Header().Get("Content-Type"))
	}
	if policy := recorder.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "frame-ancestors 'none'") {
		t.Errorf("Content-Security-Policy = %q", policy)
	}
	if options := recorder.Header().Get("X-Content-Type-Options"); options != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", options)
	}
	if strings.Contains(recorder.Body.String(), testWebToken) {
		t.Error("HTML contains the administrator token")
	}
}
