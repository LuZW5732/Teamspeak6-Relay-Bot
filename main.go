package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/identity"
	"github.com/honeybbq/teamspeak-go/stream"
)

const healthPath = "/run/ts6-relay/health"

type bot struct {
	ctx       context.Context
	cfg       config
	client    *client.Client
	streams   *stream.Streams
	media     *mediaNetwork
	active    *relayRun
	lists     map[teamspeak.UID][]source
	lastError string

	qualityMu         sync.Mutex // Guards the quality selection and the current run's video metrics.
	qualityRun        *relayRun
	QualityPreset     string
	TargetBitrateKbps int
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	if err := run(os.Args[1:]); err != nil {
		slog.Error("relay bot", "error", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "healthcheck" {
		s, err := os.Stat(healthPath)
		if err != nil || time.Since(s.ModTime()) > 15*time.Second {
			return errors.New("TS6 heartbeat unavailable")
		}
		return nil
	}
	flags := flag.NewFlagSet("relaybot", flag.ContinueOnError)
	file := flags.String("config", "/etc/ts6-relay/config.yaml", "path to YAML configuration")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("unexpected positional argument")
	}
	cfg, err := loadConfig(*file)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	id, err := loadIdentity(ctx, cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(healthPath), 0700); err != nil {
		return fmt.Errorf("health directory: %w", err)
	}
	_ = os.Remove(healthPath)
	defer os.Remove(healthPath)
	controls := &controlPlane{}
	settings, err := openSettings(cfg)
	if err != nil {
		return err
	}
	stopWeb, err := startWeb(ctx, cfg, controls, settings)
	if err != nil {
		return err
	}
	defer stopWeb()
	return runConfigured(ctx, settings, id, controls, healthPath)
}

func runConfigured(ctx context.Context, settings *settingsStore, id *identity.Identity, controls *controlPlane, heartbeat string) error {
	for ctx.Err() == nil {
		cfg, changed := settings.snapshot()
		if cfg.Server.Address == "" {
			slog.Info("waiting for TeamSpeak settings")
			select {
			case <-ctx.Done():
			case <-changed:
			}
			continue
		}
		media, err := openMediaNetwork(cfg)
		if err != nil {
			return fmt.Errorf("bind ICE UDP port %d: %w", cfg.ICE.UDPPort, err)
		}
		session, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-session.Done():
			case <-changed:
				cancel()
			}
		}()
		runReconnectLoop(session, settings, changed, id, media, controls, heartbeat)
		cancel()
		_ = media.mux.Close()
	}
	return nil
}

func runReconnectLoop(ctx context.Context, settings *settingsStore, changed <-chan struct{}, id *identity.Identity, media *mediaNetwork, controls *controlPlane, heartbeat string) {
	backoff := 10 * time.Second
	for ctx.Err() == nil {
		// Read settings at each connection attempt so a default channel saved
		// during a session takes effect on reconnect without cancelling it.
		cfg, currentChanged := settings.snapshot()
		if currentChanged != changed {
			return
		}
		start := time.Now()
		err := connect(ctx, cfg, id, media, heartbeat, controls)
		if ctx.Err() != nil {
			break
		}
		slog.Warn("TS6 session ended", "error", err, "retry_in", backoff)
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
		}
		if time.Since(start) > 2*time.Minute {
			backoff = 10 * time.Second
		} else {
			backoff = min(backoff*2, time.Minute)
		}
	}
}

func connect(ctx context.Context, cfg config, id *identity.Identity, media *mediaNetwork, heartbeat string, controls *controlPlane) error {
	c, err := client.New(id, cfg.Server.Address, cfg.Server.Nickname,
		client.WithServerPassword(cfg.serverPassword()))
	if err != nil {
		return err
	}
	s := stream.New(c, stream.Options{})
	b := &bot{
		ctx: ctx, cfg: cfg, client: c, streams: s, media: media,
		lists: make(map[teamspeak.UID][]source), QualityPreset: "original",
	}
	defer func() {
		b.stopRelay()
		call, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.Close(call)
		cancel()
		call, cancel = context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = c.Disconnect(call)
	}()
	done := make(chan struct{}, 1)
	c.OnDisconnected(func(client.DisconnectedEvent) { wake(done) })
	commands := make(chan client.TextMessageEvent, 24)
	c.OnTextMessage(func(e client.TextMessageEvent) {
		if strings.HasPrefix(strings.TrimSpace(e.Message), "!") &&
			(e.TargetMode == teamspeak.TextMessageTargetChannel || e.TargetMode == teamspeak.TextMessageTargetClient) {
			select {
			case commands <- e:
			default:
			}
		}
	})
	s.OnError(func(err error) { slog.Warn("TS6 stream signalling", "error", err) })
	call, cancel := context.WithTimeout(ctx, 20*time.Second)
	err = c.Connect(call)
	cancel()
	if err != nil {
		return err
	}
	if !s.Supported() {
		return errors.New("server did not advertise STREAM_P2P")
	}
	ready, cancelReady := context.WithTimeout(ctx, 8*time.Second)
	err = waitForChannel(ready, c, done)
	cancelReady()
	if err != nil {
		return err
	}
	muteBotVoice(ctx, c.UpdateClient)
	b.enterDefaultChannel(strings.TrimSpace(cfg.Server.DefaultChannel))
	slog.Info("connected to TS6", "channel", c.ChannelID())
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	defer os.Remove(heartbeat)
	if err := writeHeartbeat(heartbeat); err != nil {
		return err
	}
	web, detach := controls.attach()
	defer detach()
	for {
		var relayDone <-chan struct{}
		if b.active != nil {
			relayDone = b.active.done
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-done:
			return errors.New("disconnected from TS6")
		case <-tick.C:
			if c.Status() != client.StatusConnected {
				return errors.New("disconnected from TS6")
			}
			if err := writeHeartbeat(heartbeat); err != nil {
				return err
			}
		case <-relayDone:
			dirty := b.active.dirty
			b.lastError = relayErrorMessage(b.active.err)
			b.active = nil
			if dirty {
				return errors.New("relay cleanup requires reconnect")
			}
		case e := <-commands:
			if !b.handle(e) {
				return errors.New("relay cleanup requires reconnect")
			}
		case request := <-web.in:
			if request.ctx.Err() != nil {
				continue
			}
			err := b.applyControl(request.action)
			if errors.Is(err, errOffline) && request.action.Kind == "state" {
				request.result <- controlResult{state: offlineState()}
			} else if err != nil {
				request.result <- controlResult{err: err}
			} else {
				request.result <- controlResult{state: b.controlState()}
			}
			if errors.Is(err, errCleanup) {
				return err
			}
		}
	}
}

func muteBotVoice(ctx context.Context, update func(context.Context, teamspeak.ClientUpdateOptions) error) {
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	yes := true
	if err := update(call, teamspeak.ClientUpdateOptions{IsInputMuted: &yes, IsOutputMuted: &yes}); err != nil {
		slog.Warn("mute bot voice audio", "error", err)
	}
}

func (b *bot) enterDefaultChannel(target string) {
	if target == "" {
		return
	}
	ready, cancel := context.WithTimeout(b.ctx, 8*time.Second)
	defer cancel()
	if err := b.client.WaitView(ready); err != nil {
		slog.Warn("could not load TS6 channels", "target", target, "error", err)
		return
	}
	view := b.client.View()
	var channel teamspeak.ChannelID
	for _, entry := range view.Channels() {
		if entry.Name == target {
			channel = entry.ID
			break
		}
	}
	if channel == 0 {
		if id, err := strconv.ParseUint(target, 10, 64); err == nil {
			if entry, ok := view.Channel(teamspeak.ChannelID(id)); ok {
				channel = entry.ID
			}
		}
	}
	if channel == 0 {
		slog.Warn("default TS6 channel not found", "target", target)
		return
	}
	if err := b.moveChannel(channel); err != nil {
		slog.Warn("could not enter default TS6 channel", "target", target, "channel", channel, "error", err)
	}
}

func waitForChannel(ctx context.Context, c *client.Client, disconnected <-chan struct{}) error {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for c.ChannelID() == 0 {
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for TS6 channel: %w", ctx.Err())
		case <-disconnected:
			return errors.New("disconnected before TS6 channel became available")
		case <-tick.C:
		}
	}
	return nil
}

func writeHeartbeat(path string) error {
	if err := os.WriteFile(path, []byte("ok\n"), 0600); err != nil {
		return fmt.Errorf("write health heartbeat: %w", err)
	}
	return nil
}

func wake(ch chan<- struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *bot) eligible(info stream.Info, channel teamspeak.ChannelID) (source, bool) {
	if channel == 0 || info.ClientID == b.client.ClientID() ||
		strings.HasPrefix(strings.ToLower(info.Name), strings.ToLower(relayPrefix)) ||
		info.Source == nil || (*info.Source != stream.SourceScreen && *info.Source != stream.SourceWindow) ||
		info.Accessibility == nil || *info.Accessibility != stream.AccessibilityPublic ||
		(info.Transport != nil && *info.Transport != stream.TransportP2P) {
		return source{}, false
	}
	e, ok := b.client.View().Client(info.ClientID)
	if !ok || e.ChannelID != channel || e.UID == nil || *e.UID == "" {
		return source{}, false
	}
	return source{info: info, uid: *e.UID, channel: channel}, true
}

func (b *bot) validSource(origin source) bool {
	if b.client.Status() != client.StatusConnected || b.client.ChannelID() != origin.channel {
		return false
	}
	info, ok := b.streams.Get(origin.info.ID)
	if !ok || info.ClientID != origin.info.ClientID {
		return false
	}
	current, ok := b.eligible(info, origin.channel)
	return ok && current.uid == origin.uid
}

func (b *bot) allowedViewer(origin source, v stream.Viewer) bool {
	if v.UID == "" || v.ClientID == b.client.ClientID() || v.UID == origin.uid ||
		b.client.ChannelID() != origin.channel {
		return false
	}
	e, ok := b.client.View().Client(v.ClientID)
	return ok && e.ChannelID == origin.channel && e.UID != nil && *e.UID == v.UID
}

func (b *bot) stopRelay() bool {
	if b.active == nil {
		return true
	}
	b.active.cancel()
	<-b.active.done
	clean := !b.active.dirty
	b.active = nil
	return clean
}

func (b *bot) sources(channel teamspeak.ChannelID) []source {
	var list []source
	for _, info := range b.streams.List() {
		if s, ok := b.eligible(info, channel); ok {
			list = append(list, s)
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].info.ID < list[j].info.ID })
	return list
}

const help = "!streams | !relay <列表序号、直播 ID 或昵称> | !stop | !status | !come | !help。跨频道时可私聊 Bot 发送 !come。"

func (b *bot) handle(e client.TextMessageEvent) bool {
	text := strings.TrimSpace(e.Message)
	command, arg, _ := strings.Cut(text, " ")
	command, arg = strings.ToLower(command), strings.TrimSpace(arg)
	switch command {
	case "!streams", "!relay", "!stop", "!status", "!come", "!help":
	default:
		return true
	}
	private := e.TargetMode == teamspeak.TextMessageTargetClient
	if e.InvokerID == 0 || e.InvokerID == b.client.ClientID() ||
		(!private && e.TargetMode != teamspeak.TextMessageTargetChannel) ||
		(private && (e.TargetID != b.client.ClientID() || command != "!come")) {
		return true
	}
	channel := b.client.ChannelID()
	call, cancel := context.WithTimeout(b.ctx, 5*time.Second)
	defer cancel()
	sender, known := b.client.View().Client(e.InvokerID)
	// A private !come can arrive from outside the set of subscribed channels.
	if private && (!known || sender.UID == nil || *sender.UID == "" || sender.ChannelID == 0) {
		entries, err := b.client.ListClients(call, teamspeak.ClientListOptions{})
		if err == nil {
			for _, entry := range entries {
				if entry.ID == e.InvokerID {
					sender, known = entry, true
					break
				}
			}
		}
	}
	if !known || sender.UID == nil || *sender.UID == "" ||
		(e.InvokerUID != "" && *sender.UID != e.InvokerUID) ||
		sender.ChannelID == 0 || (!private && sender.ChannelID != channel) {
		return true
	}
	var reply string
	var operationErr error
	switch command {
	case "!help":
		reply = help
	case "!streams":
		list := b.sources(channel)
		list = list[:min(len(list), 8)]
		b.lists[*sender.UID] = list
		lines := make([]string, 0, len(list))
		for i, src := range list {
			e, _ := b.client.View().Client(src.info.ClientID)
			lines = append(lines, fmt.Sprintf("%d. %s / %s [ID %s]", i+1, chatName(e.Nickname), chatName(src.info.Name), src.info.ID))
		}
		reply = strings.Join(lines, "\n")
		if reply == "" {
			reply = "当前频道没有可转播的公开屏幕共享。"
		}
	case "!relay":
		origin, ok := b.selectSource(channel, *sender.UID, arg)
		if !ok {
			reply = "无法唯一匹配可转播来源。请发送 !streams 后使用序号或直播 ID。"
		} else {
			operationErr = b.startRelay(origin)
			reply = "已选择来源。使用 !status 查看状态。"
		}
	case "!stop":
		operationErr = b.stopCurrent()
		reply = "已停止转播。"
	case "!status":
		reply = fmt.Sprintf("频道 %d，空闲。", channel)
		if r := b.active; r != nil {
			if r.phase.Load() != relayPublished {
				reply = fmt.Sprintf("正在等待直播 %s 的视频。", r.info.ID)
			} else {
				reply = fmt.Sprintf("正在转播 %s，已接受观众 %d，累计入站视频 RTP %d 包。",
					r.info.ID, r.viewers.Load(), r.packets.Load())
			}
		}
	case "!come":
		if channel == sender.ChannelID {
			reply = "Bot 已在你的频道。"
		} else if sender.ChannelID != 0 {
			operationErr = b.moveChannel(sender.ChannelID)
			reply = "Bot 已移动到你的频道。"
		}
	}
	if operationErr != nil {
		reply = operationErr.Error()
	}
	if reply != "" {
		b.reply(e, channel, reply)
	}
	return !errors.Is(operationErr, errCleanup)
}

func (b *bot) reply(e client.TextMessageEvent, channel teamspeak.ChannelID, reply string) {
	call, cancel := context.WithTimeout(b.ctx, 4*time.Second)
	defer cancel()
	var err error
	if e.TargetMode == teamspeak.TextMessageTargetChannel && b.client.ChannelID() == channel {
		err = b.client.SendChannelMessage(call, reply)
	} else {
		err = b.client.SendPrivateMessage(call, e.InvokerID, reply)
	}
	if err != nil {
		slog.Warn("command reply failed", "error", err)
	}
}

func (b *bot) selectSource(channel teamspeak.ChannelID, sender teamspeak.UID, arg string) (source, bool) {
	if arg == "" {
		return source{}, false
	}
	list := b.sources(channel)
	for _, s := range list {
		if string(s.info.ID) == arg {
			return s, true
		}
	}
	if index, err := strconv.Atoi(arg); err == nil {
		snapshot := b.lists[sender]
		if index >= 1 && index <= len(snapshot) {
			s := snapshot[index-1]
			if s.channel == channel && b.validSource(s) {
				return s, true
			}
		}
	}
	var match source
	for _, s := range list {
		e, ok := b.client.View().Client(s.info.ClientID)
		if ok && strings.EqualFold(e.Nickname, arg) {
			if match.info.ID != "" {
				return source{}, false
			}
			match = s
		}
	}
	return match, match.info.ID != ""
}

func chatName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '[' || r == ']' {
			return ' '
		}
		return r
	}, name)
	runes := []rune(name)
	return string(runes[:min(30, len(runes))])
}
