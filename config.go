package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/identity"
	"go.yaml.in/yaml/v3"
)

type config struct {
	passwordOverride *string
	Server           struct {
		Address        string `yaml:"address"`
		Nickname       string `yaml:"nickname"`
		PasswordEnv    string `yaml:"password_env"`
		IdentityFile   string `yaml:"identity_file"`
		IdentityLevel  int    `yaml:"identity_level"`
		DefaultChannel string `yaml:"default_channel"`
	} `yaml:"server"`
	Policy struct {
		// Deprecated: these fields are accepted for compatibility with existing YAML.
		AdminUIDs  []teamspeak.UID `yaml:"admin_uids"`
		SourceUIDs []teamspeak.UID `yaml:"source_uids"`
		ViewerUIDs []teamspeak.UID `yaml:"viewer_uids"`
		MaxViewers int             `yaml:"max_viewers"`
	} `yaml:"policy"`
	ICE struct {
		UDPPort     int      `yaml:"udp_port"`
		AdvertiseIP string   `yaml:"advertise_ip"`
		URLs        []string `yaml:"urls"`
	} `yaml:"ice"`
	Web struct {
		Enabled  bool   `yaml:"enabled"`
		Listen   string `yaml:"listen"`
		TokenEnv string `yaml:"token_env"`
	} `yaml:"web"`
}

func loadConfig(path string) (config, error) {
	var c config
	c.Server.Nickname = "TS6 Relay"
	c.Server.PasswordEnv = "TS6_SERVER_PASSWORD"
	c.Server.IdentityFile = "/data/identity/bot.key"
	c.Server.IdentityLevel = 8
	c.Policy.MaxViewers = 8
	c.ICE.UDPPort = 50000
	c.Web.Listen = "127.0.0.1:8080"
	c.Web.TokenEnv = "TS6_RELAY_WEB_TOKEN"

	file, err := os.Open(path)
	if err != nil {
		return config{}, fmt.Errorf("open configuration: %w", err)
	}
	defer file.Close()

	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&c); err != nil {
		return config{}, fmt.Errorf("decode configuration: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		return config{}, errors.New("configuration must contain exactly one YAML document")
	}
	c.Server.DefaultChannel = strings.TrimSpace(c.Server.DefaultChannel)
	if err := c.validate(); err != nil {
		return config{}, err
	}
	return c, nil
}

func (c config) validate() error {
	host, port, err := net.SplitHostPort(c.Server.Address)
	if err != nil {
		host, port = c.Server.Address, "9987"
	}
	if !(c.Web.Enabled && c.Server.Address == "") && (!validIPv4Host(host) || !validPort(port)) {
		return errors.New("server.address must contain a hostname or IPv4 address with an optional valid port")
	}
	if strings.TrimSpace(c.Server.Nickname) == "" || strings.TrimSpace(c.Server.IdentityFile) == "" {
		return errors.New("server.nickname and server.identity_file must be nonempty")
	}
	if strings.ContainsAny(c.Server.PasswordEnv, "=\x00") || strings.TrimSpace(c.Server.PasswordEnv) != c.Server.PasswordEnv {
		return errors.New("server.password_env must be an environment variable name")
	}
	if c.Server.IdentityLevel < 0 || c.Server.IdentityLevel > identity.MaxSecurityLevel {
		return fmt.Errorf("server.identity_level must be between 0 and %d", identity.MaxSecurityLevel)
	}
	if c.Policy.MaxViewers < 1 || c.Policy.MaxViewers > 65535 {
		return errors.New("policy.max_viewers must be between 1 and 65535")
	}
	if c.ICE.UDPPort < 1 || c.ICE.UDPPort > 65535 {
		return errors.New("ice.udp_port must be between 1 and 65535")
	}
	if c.ICE.AdvertiseIP != "" {
		ip, err := netip.ParseAddr(c.ICE.AdvertiseIP)
		if err != nil || !ip.Is4() || !ip.IsGlobalUnicast() {
			return errors.New("ice.advertise_ip must be a unicast IPv4 address")
		}
	}
	for i, value := range c.ICE.URLs {
		if !validSTUNURL(value) {
			return fmt.Errorf("ice.urls entry %d must be a UDP IPv4 STUN URL", i+1)
		}
	}
	if c.Web.Enabled {
		host, port, err := net.SplitHostPort(c.Web.Listen)
		if err != nil || !validIPv4Host(host) || !validPort(port) {
			return errors.New("web.listen must contain a hostname or IPv4 address and port")
		}
		// The variable name is validated here. Its value is optional at startup.
		if c.Web.TokenEnv == "" || strings.ContainsAny(c.Web.TokenEnv, "=\x00") ||
			strings.ContainsFunc(c.Web.TokenEnv, unicode.IsSpace) {
			return errors.New("web.token_env must be an environment variable name")
		}
	}
	return nil
}

func validWebToken(token string) bool {
	return len(token) >= 32 && len(token) <= 256 && !strings.ContainsFunc(token, func(r rune) bool {
		return r < '!' || r > '~'
	})
}

func (c config) serverPassword() string {
	if c.passwordOverride != nil {
		return *c.passwordOverride
	}
	return os.Getenv(c.Server.PasswordEnv)
}

func validIPv4Host(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Is4()
	}
	if host == "" || strings.ContainsAny(host, ":/\\?#[]@%") {
		return false
	}
	return !strings.ContainsFunc(host, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func validPort(value string) bool {
	port, err := strconv.ParseUint(value, 10, 16)
	return err == nil && port != 0
}

func validSTUNURL(value string) bool {
	server, ok := strings.CutPrefix(value, "stun:")
	if !ok {
		return false
	}
	if !strings.Contains(server, ":") {
		return validIPv4Host(server)
	}
	host, port, err := net.SplitHostPort(server)
	return err == nil && validIPv4Host(host) && validPort(port)
}

func loadIdentity(ctx context.Context, c config) (*identity.Identity, error) {
	path := c.Server.IdentityFile
	id, err := readIdentity(path)
	if !errors.Is(err, os.ErrNotExist) {
		return id, err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create identity directory: %w", err)
	}
	id, err = identity.Generate(ctx, c.Server.IdentityLevel)
	if err != nil {
		return nil, fmt.Errorf("generate TeamSpeak identity: %w", err)
	}
	data := id.Export()
	if data == "" {
		return nil, errors.New("generated TeamSpeak identity could not be exported")
	}

	file, err := os.CreateTemp(dir, ".identity-*")
	if err != nil {
		return nil, fmt.Errorf("create temporary identity file: %w", err)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := io.WriteString(file, data+"\n"); err != nil {
		return nil, fmt.Errorf("write temporary identity file: %w", err)
	}
	if err := file.Sync(); err != nil {
		return nil, fmt.Errorf("sync temporary identity file: %w", err)
	}
	if err := file.Close(); err != nil {
		return nil, fmt.Errorf("close temporary identity file: %w", err)
	}
	if err := os.Link(file.Name(), path); errors.Is(err, os.ErrExist) {
		return readIdentity(path)
	} else if err != nil {
		return nil, fmt.Errorf("publish identity file: %w", err)
	}
	if runtime.GOOS != "windows" {
		parent, err := os.Open(dir)
		if err != nil {
			return nil, fmt.Errorf("open identity directory for sync: %w", err)
		}
		defer parent.Close()
		if err := parent.Sync(); err != nil {
			return nil, fmt.Errorf("sync identity directory: %w", err)
		}
	}
	return id, nil
}

func readIdentity(path string) (*identity.Identity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("inspect identity file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("identity file must be a regular file")
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("identity file permissions must restrict access to its owner")
	}
	const maxIdentitySize = 256
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open identity file: %w", err)
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened identity file: %w", err)
	}
	if !os.SameFile(info, openedInfo) {
		return nil, errors.New("identity file changed while opening it")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxIdentitySize+1))
	if err != nil {
		return nil, fmt.Errorf("read identity file: %w", err)
	}
	if len(data) > maxIdentitySize {
		return nil, errors.New("identity file exceeds the supported size")
	}
	id, err := identity.Parse(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, errors.New("identity file has an invalid TeamSpeak identity")
	}
	return id, nil
}
