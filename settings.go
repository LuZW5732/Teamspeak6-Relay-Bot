package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/identity"
	"github.com/honeybbq/teamspeak-go/stream"
)

type settingsView struct {
	Address        string `json:"address"`
	Port           string `json:"port"`
	Nickname       string `json:"nickname"`
	AdvertiseIP    string `json:"advertise_ip"`
	STUNURLs       string `json:"stun_urls"`
	DefaultChannel string `json:"default_channel"`
	Revision       string `json:"revision"`
	ICEUDPPort     int    `json:"ice_udp_port"`
	HasPassword    bool   `json:"has_password"`
}

type settingsTestResult struct {
	ElapsedMS int64 `json:"elapsed_ms"`
}

type savedSettings struct {
	View     settingsView `json:"settings"`
	Password *string      `json:"password_override,omitempty"`
}

type settingsStore struct {
	mu        sync.Mutex
	base      config
	current   config
	revision  uint64
	changed   chan struct{}
	path      string
	probe     chan struct{}
	lastProbe time.Time
}

func openSettings(base config) (*settingsStore, error) {
	base.Server.DefaultChannel = strings.TrimSpace(base.Server.DefaultChannel)
	s := &settingsStore{
		base: base, current: base, revision: 1, changed: make(chan struct{}),
		path: filepath.Join(filepath.Dir(base.Server.IdentityFile), "settings.json"), probe: make(chan struct{}, 1),
	}
	if filepath.Clean(base.Server.IdentityFile) == s.path {
		return nil, errors.New("identity path conflicts with settings.json")
	}
	info, err := os.Lstat(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect saved settings: %w", err)
	}
	if !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) || info.Size() > 64<<10 {
		return nil, errors.New("saved settings must be a private regular file (max 64 KiB)")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("read saved settings: %w", err)
	}
	var saved savedSettings
	saved.View.DefaultChannel = base.Server.DefaultChannel
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil, errors.New("saved settings.json is invalid")
	}
	s.revision, err = strconv.ParseUint(saved.View.Revision, 10, 64)
	if err != nil || s.revision < 2 {
		return nil, errors.New("saved settings revision is invalid")
	}
	s.current, err = configFromView(base, saved.View, saved.Password)
	if err != nil {
		return nil, fmt.Errorf("validate saved settings: %w", err)
	}
	return s, nil
}

func (s *settingsStore) snapshot() (config, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current, s.changed
}

func (s *settingsStore) view() settingsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return publicSettings(s.current, s.revision)
}

func publicSettings(c config, revision uint64) settingsView {
	address, port, err := net.SplitHostPort(c.Server.Address)
	if err != nil {
		address, port = c.Server.Address, "9987"
	}
	return settingsView{
		Address: address, Port: port, Nickname: c.Server.Nickname,
		AdvertiseIP: c.ICE.AdvertiseIP, STUNURLs: strings.Join(c.ICE.URLs, "\n"),
		DefaultChannel: c.Server.DefaultChannel, Revision: strconv.FormatUint(revision, 10),
		ICEUDPPort: c.ICE.UDPPort, HasPassword: c.serverPassword() != "",
	}
}

func settingsLines(value string) []string {
	var lines []string
	for _, line := range strings.Split(value, "\n") {
		if v := strings.TrimSpace(line); v != "" {
			lines = append(lines, v)
		}
	}
	return lines
}

func configFromView(base config, view settingsView, password *string) (config, error) {
	if !(base.Web.Enabled && view.Address == "" && view.Port == "9987") &&
		(!validIPv4Host(view.Address) || !validPort(view.Port)) {
		return config{}, errors.New("TeamSpeak 地址或 UDP 端口格式不正确。")
	}
	if len(view.Nickname) > 96 || strings.ContainsAny(view.Nickname, "\x00\r\n") {
		return config{}, errors.New("Bot 昵称过长或包含换行。")
	}
	base.Server.Address = ""
	if view.Address != "" {
		base.Server.Address = net.JoinHostPort(view.Address, view.Port)
	}
	base.Server.Nickname = view.Nickname
	base.Server.DefaultChannel = strings.TrimSpace(view.DefaultChannel)
	base.passwordOverride = password
	base.ICE.AdvertiseIP = view.AdvertiseIP
	base.ICE.URLs = settingsLines(view.STUNURLs)
	return base, base.validate()
}

func (s *settingsStore) draft(fields map[string]string) (config, error) {
	expected := []string{"address", "port", "nickname", "password_mode", "advertise_ip", "stun_urls"}
	for _, key := range expected {
		if _, ok := fields[key]; !ok {
			return config{}, &controlError{http.StatusBadRequest, "设置字段不完整。"}
		}
	}
	size := len(expected)
	if _, ok := fields["revision"]; ok {
		size++
	}
	defaultChannel := s.current.Server.DefaultChannel
	if value, ok := fields["default_channel"]; ok {
		defaultChannel = value
		size++
	}
	supplied, hasPassword := fields["password"]
	if hasPassword {
		size++
	}
	if len(fields) != size {
		return config{}, &controlError{http.StatusBadRequest, "存在未知设置字段。"}
	}
	password := s.current.passwordOverride
	mode := fields["password_mode"]
	switch {
	case mode == "keep" && !hasPassword:
	case mode == "clear" && !hasPassword:
		empty := ""
		password = &empty
	case mode == "set" && hasPassword && supplied != "" && len(supplied) <= 512 && !strings.ContainsAny(supplied, "\x00\r\n"):
		password = &supplied
	default:
		return config{}, &controlError{http.StatusBadRequest, "密码操作或密码格式不正确。"}
	}
	address := strings.TrimSpace(fields["address"])
	if address == "" {
		return config{}, &controlError{http.StatusBadRequest, "TeamSpeak 地址或 UDP 端口格式不正确。"}
	}
	cfg, err := configFromView(s.base, settingsView{
		Address: address, Port: strings.TrimSpace(fields["port"]),
		Nickname: strings.TrimSpace(fields["nickname"]), AdvertiseIP: strings.TrimSpace(fields["advertise_ip"]),
		STUNURLs: fields["stun_urls"], DefaultChannel: defaultChannel,
	}, password)
	if err != nil {
		return config{}, &controlError{http.StatusBadRequest, err.Error()}
	}
	return cfg, nil
}

func (s *settingsStore) save(fields map[string]string) (settingsView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fields["revision"] != strconv.FormatUint(s.revision, 10) {
		return settingsView{}, &controlError{http.StatusConflict, "设置已变更，请重新加载后再保存。"}
	}
	next, err := s.draft(fields)
	if err != nil {
		return settingsView{}, err
	}
	view, err := s.persist(next)
	if err != nil {
		return settingsView{}, err
	}
	close(s.changed)
	s.changed = make(chan struct{})
	return view, nil
}

func (s *settingsStore) setDefaultChannel(channel string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.current
	next.Server.DefaultChannel = strings.TrimSpace(channel)
	view, err := s.persist(next)
	return view.DefaultChannel, err
}

// persist commits the new revision while the caller holds s.mu.
func (s *settingsStore) persist(next config) (settingsView, error) {
	view := publicSettings(next, s.revision+1)
	if err := writeSettings(s.path, savedSettings{View: view, Password: next.passwordOverride}); err != nil {
		return settingsView{}, fmt.Errorf("persist settings: %w", err)
	}
	s.current = next
	s.revision++
	return view, nil
}

func writeSettings(path string, value savedSettings) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".settings-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if err := json.NewEncoder(file).Encode(value); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func (s *settingsStore) test(ctx context.Context, fields map[string]string) (settingsTestResult, error) {
	select {
	case s.probe <- struct{}{}:
		defer func() { <-s.probe }()
	default:
		return settingsTestResult{}, &controlError{http.StatusTooManyRequests, "已有连接测试正在运行。"}
	}
	s.mu.Lock()
	cfg, err := s.draft(fields)
	if err == nil {
		if time.Since(s.lastProbe) < 5*time.Second {
			err = &controlError{http.StatusTooManyRequests, "请稍等几秒再测试。"}
		} else {
			s.lastProbe = time.Now()
		}
	}
	s.mu.Unlock()
	if err != nil {
		return settingsTestResult{}, err
	}
	call, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	id, err := identity.Generate(call, cfg.Server.IdentityLevel)
	if err != nil {
		return settingsTestResult{}, &controlError{http.StatusServiceUnavailable, "暂时无法生成测试身份。"}
	}
	c, err := client.New(id, cfg.Server.Address, "Relay connection test", client.WithServerPassword(cfg.serverPassword()))
	if err != nil {
		return settingsTestResult{}, &controlError{http.StatusBadRequest, "无法使用此 TeamSpeak 地址。"}
	}
	sk := stream.New(c, stream.Options{})
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = sk.Close(stop)
		_ = c.Disconnect(stop)
	}()
	start := time.Now()
	if err := c.Connect(call); err != nil {
		return settingsTestResult{}, &controlError{http.StatusBadGateway, "无法登录 TeamSpeak。请检查地址、UDP 端口、密码及服务器身份要求。"}
	}
	if !sk.Supported() {
		return settingsTestResult{}, &controlError{http.StatusBadGateway, "TeamSpeak 已连接，但未通告 STREAM_P2P 屏幕共享能力。"}
	}
	return settingsTestResult{ElapsedMS: time.Since(start).Milliseconds()}, nil
}
