package main

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	guestModeOpen     = "open"
	guestModePassword = "password"
	webAuthMaxSize    = 16 << 10
	passwordRounds    = 100000
)

var errWebCredential = errors.New("登录凭据无效。")

type authStatus struct {
	AdminPasswordSet bool   `json:"admin_password_set"`
	GuestMode        string `json:"guest_mode"`
	GuestPasswordSet bool   `json:"guest_password_set"`
	TokenFile        string `json:"-"`
}

type savedWebAuth struct {
	AdminPasswordHash string `json:"admin_password_hash,omitempty"`
	GuestMode         string `json:"guest_mode"`
	GuestPasswordHash string `json:"guest_password_hash,omitempty"`
}

type webAuthStore struct {
	token     string
	tokenPath string
	authPath  string

	mu            sync.Mutex
	saved         savedWebAuth
	adminSessions map[string]struct{}
	guestSessions map[string]struct{}
}

func newMemoryWebAuth(token string) *webAuthStore {
	return &webAuthStore{
		token:         token,
		saved:         savedWebAuth{GuestMode: guestModeOpen},
		adminSessions: make(map[string]struct{}),
		guestSessions: make(map[string]struct{}),
	}
}

func openWebAuth(identityFile string, envToken string) (*webAuthStore, error) {
	if envToken != "" && !validWebToken(envToken) {
		return nil, errors.New("web token must contain 32 to 256 visible ASCII characters")
	}
	dir := filepath.Dir(identityFile)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create web auth directory: %w", err)
	}
	auth := newMemoryWebAuth(envToken)
	auth.tokenPath = filepath.Join(dir, "initial_token.txt")
	auth.authPath = filepath.Join(dir, "web_auth.json")
	data, err := readWebAuthFile(auth.authPath, webAuthMaxSize)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &auth.saved); err != nil {
			return nil, fmt.Errorf("decode web auth: %w", err)
		}
		if !auth.saved.valid() {
			return nil, errors.New("invalid web authentication settings")
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("read web auth: %w", err)
	}
	if envToken == "" {
		if err := auth.loadOrCreateToken(); err != nil {
			return nil, err
		}
	} else if err := writeWebAuthFile(auth.tokenPath, []byte(envToken+"\n"), os.Rename); err != nil {
		return nil, fmt.Errorf("save initial token: %w", err)
	}
	return auth, nil
}

func (a *webAuthStore) loadOrCreateToken() error {
	token, err := readInitialWebToken(a.tokenPath)
	if errors.Is(err, os.ErrNotExist) {
		token, err = randomWebSecret()
		if err != nil {
			return fmt.Errorf("generate initial token: %w", err)
		}
		// Publish only if another process has not already created the token.
		err = writeWebAuthFile(a.tokenPath, []byte(token+"\n"), os.Link)
		if errors.Is(err, os.ErrExist) {
			token, err = readInitialWebToken(a.tokenPath)
		} else if err != nil {
			return fmt.Errorf("save initial token: %w", err)
		}
	}
	if err != nil {
		return fmt.Errorf("read initial token: %w", err)
	}
	a.token = token
	return nil
}

func readInitialWebToken(path string) (string, error) {
	data, err := readWebAuthFile(path, 258)
	if err != nil {
		return "", err
	}
	token := strings.TrimRight(string(data), "\r\n")
	if !validWebToken(token) {
		return "", errors.New("invalid initial token file")
	}
	return token, nil
}

func (s savedWebAuth) valid() bool {
	if s.GuestMode != guestModeOpen && s.GuestMode != guestModePassword {
		return false
	}
	if s.GuestMode == guestModePassword && s.GuestPasswordHash == "" {
		return false
	}
	for _, hash := range []string{s.AdminPasswordHash, s.GuestPasswordHash} {
		if hash != "" {
			if _, _, ok := parseWebPasswordHash(hash); !ok {
				return false
			}
		}
	}
	return true
}

func readWebAuthFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected a regular file")
	}
	// Windows represents write access with a read-only attribute.
	if info.Mode().Perm() != 0600 {
		if err := file.Chmod(0600); err != nil {
			return nil, err
		}
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if int64(len(data)) > limit {
		return nil, errors.New("file exceeds size limit")
	}
	return data, err
}

func writeWebAuthFile(path string, data []byte, publish func(string, string) error) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".web-auth-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return publish(file.Name(), path)
}

func randomWebSecret() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(random[:]), nil
}

func hashWebPassword(password string) (string, error) {
	var salt [16]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return "", err
	}
	hash, err := pbkdf2.Key(sha256.New, password, salt[:], passwordRounds, sha256.Size)
	if err != nil {
		return "", err
	}
	return "pbkdf2-sha256$" + hex.EncodeToString(salt[:]) + "$" + hex.EncodeToString(hash), nil
}

func parseWebPasswordHash(encoded string) (salt, hash []byte, ok bool) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 3 || parts[0] != "pbkdf2-sha256" {
		return nil, nil, false
	}
	salt, saltErr := hex.DecodeString(parts[1])
	hash, hashErr := hex.DecodeString(parts[2])
	return salt, hash, saltErr == nil && len(salt) == 16 && hashErr == nil && len(hash) == sha256.Size
}

func verifyWebPassword(password, encoded string) bool {
	salt, hash, ok := parseWebPasswordHash(encoded)
	if !ok {
		return false
	}
	actual, err := pbkdf2.Key(sha256.New, password, salt, passwordRounds, sha256.Size)
	return err == nil && subtle.ConstantTimeCompare(hash, actual) == 1
}

func (a *webAuthStore) initialToken() string { return a.token }
func (a *webAuthStore) tokenFile() string    { return a.tokenPath }

func (a *webAuthStore) matchesInitialToken(token string) bool {
	expected := sha256.Sum256([]byte(a.token))
	provided := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(expected[:], provided[:]) == 1 && a.token != ""
}

func (a *webAuthStore) status() authStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return authStatus{
		AdminPasswordSet: a.saved.AdminPasswordHash != "",
		GuestMode:        a.saved.GuestMode,
		GuestPasswordSet: a.saved.GuestPasswordHash != "",
		TokenFile:        a.tokenPath,
	}
}

func (a *webAuthStore) loginAdmin(credential string) (string, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	mustSetPassword := a.saved.AdminPasswordHash == ""
	if mustSetPassword {
		if !a.matchesInitialToken(credential) {
			return "", false, errWebCredential
		}
	} else if !verifyWebPassword(credential, a.saved.AdminPasswordHash) {
		return "", false, errWebCredential
	}
	session, err := createWebSession(a.adminSessions)
	return session, mustSetPassword, err
}

func (a *webAuthStore) setAdminPassword(password string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveAdminPassword(password)
}

func (a *webAuthStore) resetAdminPassword(token, newPassword string) error {
	if !a.matchesInitialToken(token) {
		return errWebCredential
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.saveAdminPassword(newPassword); err != nil {
		return err
	}
	clear(a.adminSessions)
	return nil
}

// saveAdminPassword requires a.mu.
func (a *webAuthStore) saveAdminPassword(password string) error {
	if len(strings.TrimSpace(password)) < 6 {
		return &controlError{http.StatusBadRequest, "管理员密码至少需要 6 个字符。"}
	}
	hash, err := hashWebPassword(password)
	if err != nil {
		return err
	}
	next := a.saved
	next.AdminPasswordHash = hash
	return a.persist(next)
}

func (a *webAuthStore) loginGuest(password string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.saved.GuestMode != guestModePassword {
		return "", &controlError{http.StatusBadRequest, "当前无需游客密码。"}
	}
	if !verifyWebPassword(password, a.saved.GuestPasswordHash) {
		return "", errWebCredential
	}
	return createWebSession(a.guestSessions)
}

func createWebSession(sessions map[string]struct{}) (string, error) {
	session, err := randomWebSecret()
	if err != nil {
		return "", err
	}
	sessions[session] = struct{}{}
	return session, nil
}

func (a *webAuthStore) setGuestPolicy(mode, password string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saveGuestPolicy(mode, password)
}

// saveGuestPolicy requires a.mu.
func (a *webAuthStore) saveGuestPolicy(mode, password string) error {
	if mode != guestModeOpen && mode != guestModePassword {
		return &controlError{http.StatusBadRequest, "游客访问模式无效。"}
	}
	next := a.saved
	next.GuestMode = mode
	if password != "" {
		if len(strings.TrimSpace(password)) < 4 {
			return &controlError{http.StatusBadRequest, "游客密码至少需要 4 个字符。"}
		}
		hash, err := hashWebPassword(password)
		if err != nil {
			return err
		}
		next.GuestPasswordHash = hash
	}
	if mode == guestModePassword && next.GuestPasswordHash == "" {
		return &controlError{http.StatusBadRequest, "请先设置游客密码。"}
	}
	if next == a.saved {
		return nil
	}
	if err := a.persist(next); err != nil {
		return err
	}
	clear(a.guestSessions)
	return nil
}

func (a *webAuthStore) isAdminBearer(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hasAdminSession(token)
}

// hasAdminSession requires a.mu and includes the bootstrap bearer.
func (a *webAuthStore) hasAdminSession(token string) bool {
	_, found := a.adminSessions[token]
	return found || (a.saved.AdminPasswordHash == "" && a.matchesInitialToken(token))
}

func (a *webAuthStore) isGuestBearer(token string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, found := a.guestSessions[token]
	return found
}

func (a *webAuthStore) guestOpen() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.saved.GuestMode == guestModeOpen
}

// persist publishes the new settings only after the write succeeds. It requires a.mu.
func (a *webAuthStore) persist(next savedWebAuth) error {
	if a.authPath != "" {
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := writeWebAuthFile(a.authPath, append(data, '\n'), os.Rename); err != nil {
			return fmt.Errorf("save web authentication settings: %w", err)
		}
	}
	a.saved = next
	return nil
}
