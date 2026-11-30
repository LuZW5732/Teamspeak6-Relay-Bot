package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func authRequest(t *testing.T, handler http.Handler, method, path, token, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	r := webTestRequest(method, "/api/"+path, body)
	r.Header.Del("Authorization")
	r.Header.Set("Origin", "https://relay.example")
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("%s %s returned %d, want %d. Body: %s", method, path, w.Code, want, w.Body)
	}
	return w
}

func authJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(w.Body.Bytes(), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func openTestWebAuth(t *testing.T, identityFile, override string) *webAuthStore {
	t.Helper()
	auth, err := openWebAuth(identityFile, override)
	if err != nil {
		t.Fatal(err)
	}
	return auth
}

func expectWebAuthStatus(t *testing.T, handler http.Handler, want authStatus) {
	t.Helper()
	response := authRequest(t, handler, http.MethodGet, "auth/status", "", "", http.StatusOK)
	fields := authJSON[map[string]json.RawMessage](t, response)
	got := authJSON[authStatus](t, response)
	if len(fields) != 3 || fields["admin_password_set"] == nil || fields["guest_mode"] == nil ||
		fields["guest_password_set"] == nil || got != want {
		t.Fatalf("unexpected public auth status: %s", response.Body)
	}
}

func TestWebAuthInitialTokenPersists(t *testing.T) {
	identityFile := filepath.Join(t.TempDir(), "nested", "bot.key")
	auth := openTestWebAuth(t, identityFile, "")
	token := auth.initialToken()
	decoded, err := hex.DecodeString(token)
	if err != nil || len(decoded) != 16 {
		t.Fatal("initial token must encode 16 bytes as hexadecimal")
	}
	tokenFile := filepath.Join(filepath.Dir(identityFile), "initial_token.txt")
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(data)) != token {
		t.Fatal("initial token does not match the file")
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("initial token file permissions = %o, want 600", info.Mode().Perm())
	}
	if openTestWebAuth(t, identityFile, "").initialToken() != token {
		t.Fatal("reopening auth changed the initial token")
	}

	override := strings.Repeat("X", 32)
	if openTestWebAuth(t, identityFile, override).initialToken() != override ||
		openTestWebAuth(t, identityFile, "").initialToken() != override {
		t.Fatal("environment override did not replace the persisted token")
	}
}

func TestWebAuthAdministratorLifecycle(t *testing.T) {
	identityFile := filepath.Join(t.TempDir(), "bot.key")
	auth := openTestWebAuth(t, identityFile, "")
	handler := newWebHandlerWithAuth(auth, nil, nil)
	initialToken := auth.initialToken()
	const password = "admin-first"
	const replacement = "admin-next"

	login := func(credential string, mustSetPassword bool) string {
		t.Helper()
		w := authRequest(t, handler, http.MethodPost, "auth/admin/login", "",
			`{"credential":"`+credential+`"}`, http.StatusOK)
		reply := authJSON[struct {
			Token           string `json:"token"`
			Role            string `json:"role"`
			MustSetPassword *bool  `json:"must_set_password"`
		}](t, w)
		if reply.Token == "" || reply.Token == initialToken || reply.Role != "admin" ||
			reply.MustSetPassword == nil || *reply.MustSetPassword != mustSetPassword {
			t.Fatal("unexpected administrator login response")
		}
		return reply.Token
	}
	expectWebAuthStatus(t, handler, authStatus{GuestMode: "open"})
	bootstrap := login(initialToken, true)
	authRequest(t, handler, http.MethodPost, "auth/admin/password", bootstrap, `{"password":"short"}`, http.StatusBadRequest)
	authRequest(t, handler, http.MethodPost, "auth/admin/password", bootstrap,
		`{"password":"`+password+`"}`, http.StatusOK)
	expectWebAuthStatus(t, handler, authStatus{AdminPasswordSet: true, GuestMode: "open"})
	session := login(password, false)
	authRequest(t, handler, http.MethodPost, "auth/admin/login", "",
		`{"credential":"`+initialToken+`"}`, http.StatusUnauthorized)
	authRequest(t, handler, http.MethodGet, "settings", initialToken, "", http.StatusUnauthorized)

	authRequest(t, handler, http.MethodPost, "auth/admin/reset", "",
		`{"token":"wrong","new_password":"`+replacement+`"}`, http.StatusUnauthorized)
	authRequest(t, handler, http.MethodPost, "auth/admin/reset", "",
		`{"token":"`+initialToken+`","new_password":"short"}`, http.StatusBadRequest)
	otherSession := login(password, false)
	authRequest(t, handler, http.MethodPost, "auth/admin/reset", "",
		`{"token":"`+initialToken+`","new_password":"`+replacement+`"}`, http.StatusOK)
	for _, old := range []string{bootstrap, session, otherSession} {
		authRequest(t, handler, http.MethodGet, "settings", old, "", http.StatusUnauthorized)
	}
	authRequest(t, handler, http.MethodPost, "auth/admin/login", "",
		`{"credential":"`+password+`"}`, http.StatusUnauthorized)
	newSession := login(replacement, false)

	handler = newWebHandlerWithAuth(openTestWebAuth(t, identityFile, ""), nil, nil)
	expectWebAuthStatus(t, handler, authStatus{AdminPasswordSet: true, GuestMode: "open"})
	authRequest(t, handler, http.MethodGet, "settings", newSession, "", http.StatusUnauthorized)
	login(replacement, false)
}

func TestWebAuthGuestPolicyLifecycle(t *testing.T) {
	identityFile := filepath.Join(t.TempDir(), "bot.key")
	auth := openTestWebAuth(t, identityFile, "")
	var actions []string
	dispatch := func(_ context.Context, action controlAction) (controlState, error) {
		actions = append(actions, action.Kind)
		return controlState{DefaultChannel: "Operator lobby"}, nil
	}
	handler := newWebHandlerWithAuth(auth, dispatch, nil)
	admin := auth.initialToken()
	controlRoutes := []struct{ method, path, body string }{
		{http.MethodGet, "state", ""},
		{http.MethodPost, "move", `{"channel_id":"42"}`},
		{http.MethodPost, "relay", `{"stream_id":"source-123","channel_id":"42"}`},
		{http.MethodPost, "stop", `{}`},
	}
	expectGuestControl := func(token string, index int) {
		t.Helper()
		route := controlRoutes[index]
		count := len(actions)
		w := authRequest(t, handler, route.method, route.path, token, route.body, http.StatusOK)
		if len(actions) != count+1 || actions[count] != route.path {
			t.Fatalf("unexpected control actions: %v", actions)
		}
		if _, found := authJSON[map[string]json.RawMessage](t, w)["default_channel"]; found {
			t.Fatal("guest control response includes the default channel")
		}
	}
	expectAdminRoutesDenied := func(token string) {
		t.Helper()
		authRequest(t, handler, http.MethodGet, "settings", token, "", http.StatusUnauthorized)
		authRequest(t, handler, http.MethodPost, "settings/test", token, `{}`, http.StatusUnauthorized)
		authRequest(t, handler, http.MethodPost, "default-channel", token, `{"default_channel":"New lobby"}`, http.StatusUnauthorized)
		authRequest(t, handler, http.MethodPut, "auth/guest-policy", token, `{"guest_mode":"open"}`, http.StatusUnauthorized)
		authRequest(t, handler, http.MethodPost, "auth/admin/password", token, `{"password":"admin-next"}`, http.StatusUnauthorized)
	}
	for i := range controlRoutes {
		expectGuestControl("", i)
	}
	expectAdminRoutesDenied("")
	authRequest(t, handler, http.MethodPost, "auth/guest/login", "", `{"password":"guest-first"}`, http.StatusBadRequest)
	authRequest(t, handler, http.MethodPut, "auth/guest-policy", admin,
		`{"guest_mode":"password"}`, http.StatusBadRequest)
	expectWebAuthStatus(t, handler, authStatus{GuestMode: "open"})
	authRequest(t, handler, http.MethodPut, "auth/guest-policy", admin,
		`{"guest_mode":"password","password":"guest-first"}`, http.StatusOK)
	expectWebAuthStatus(t, handler, authStatus{GuestMode: "password", GuestPasswordSet: true})
	for _, route := range []int{0, 2} {
		req := controlRoutes[route]
		w := authRequest(t, handler, req.method, req.path, "", req.body, http.StatusUnauthorized)
		reply := authJSON[map[string]string](t, w)
		if w.Header().Get("WWW-Authenticate") != "Bearer" || reply["error"] != "需要游客密码或管理员登录。" {
			t.Fatalf("unexpected guest authentication challenge: %s", w.Body)
		}
	}
	if len(actions) != len(controlRoutes) {
		t.Fatalf("restricted requests reached the control plane: %v", actions)
	}
	loginGuest := func(password string) string {
		t.Helper()
		w := authRequest(t, handler, http.MethodPost, "auth/guest/login", "",
			`{"password":"`+password+`"}`, http.StatusOK)
		reply := authJSON[map[string]string](t, w)
		if reply["token"] == "" || reply["role"] != "guest" {
			t.Fatal("unexpected guest login response")
		}
		return reply["token"]
	}
	guest := loginGuest("guest-first")
	expectGuestControl(guest, 0)
	expectGuestControl(guest, 1)
	expectAdminRoutesDenied(guest)
	authRequest(t, handler, http.MethodPut, "auth/guest-policy", admin,
		`{"guest_mode":"password","password":"guest-next"}`, http.StatusOK)
	authRequest(t, handler, http.MethodGet, "state", guest, "", http.StatusUnauthorized)
	authRequest(t, handler, http.MethodPost, "auth/guest/login", "", `{"password":"guest-first"}`, http.StatusUnauthorized)
	rotatedGuest := loginGuest("guest-next")
	expectGuestControl(rotatedGuest, 0)
	authRequest(t, handler, http.MethodPut, "auth/guest-policy", admin, `{"guest_mode":"open"}`, http.StatusOK)
	expectWebAuthStatus(t, handler, authStatus{GuestMode: "open", GuestPasswordSet: true})
	expectGuestControl("", 0)
	authRequest(t, handler, http.MethodPut, "auth/guest-policy", admin, `{"guest_mode":"password"}`, http.StatusOK)
	authRequest(t, handler, http.MethodGet, "state", rotatedGuest, "", http.StatusUnauthorized)
	expectGuestControl(loginGuest("guest-next"), 0)

	handler = newWebHandlerWithAuth(openTestWebAuth(t, identityFile, ""), dispatch, nil)
	expectWebAuthStatus(t, handler, authStatus{GuestMode: "password", GuestPasswordSet: true})
	authRequest(t, handler, http.MethodGet, "state", "", "", http.StatusUnauthorized)
	expectGuestControl(loginGuest("guest-next"), 0)
}

func TestWebAuthRejectsMalformedAndCrossSiteLogin(t *testing.T) {
	handler := newWebHandlerWithAuth(newMemoryWebAuth(testWebToken), nil, nil)
	for _, body := range []string{
		`{}`,
		`{"credential":null}`,
		`{"credential":"a","credential":"b"}`,
		`{"credential":"a","password":"b"}`,
	} {
		authRequest(t, handler, http.MethodPost, "auth/admin/login", "", body, http.StatusBadRequest)
	}
	r := webTestRequest(http.MethodPost, "/api/auth/admin/login", `{"credential":"`+testWebToken+`"}`)
	r.Header.Set("Origin", "https://other.example")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cross-site login returned %d with headers %v", w.Code, w.Header())
	}
}
