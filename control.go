package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/stream"
)

type controlAction struct {
	Kind        string
	ChannelID   teamspeak.ChannelID
	StreamID    stream.ID
	Preset      string
	BitrateKbps int
}

type controlState struct {
	Online             bool             `json:"online"`
	ChannelID          string           `json:"channel_id"`
	DefaultChannel     string           `json:"default_channel"`
	Channels           []controlChannel `json:"channels"`
	Streams            []controlStream  `json:"streams"`
	Phase              string           `json:"phase"`
	SourceID           string           `json:"source_id"`
	SourceName         string           `json:"source_name"`
	Viewers            int32            `json:"viewers"`
	Packets            uint64           `json:"packets"`
	LastError          string           `json:"last_error"`
	VideoCodec         string           `json:"video_codec"`
	SourceWidth        int              `json:"source_width"`
	SourceHeight       int              `json:"source_height"`
	CurrentBitrateKbps int              `json:"current_bitrate_kbps"`
	SourceBitrateKbps  int              `json:"source_bitrate_kbps"`
	MaxBitrateKbps     int              `json:"max_bitrate_kbps"`
	TargetBitrateKbps  int              `json:"target_bitrate_kbps"`
	QualityPreset      string           `json:"quality_preset"`
}

type controlChannel struct {
	ID       string `json:"id"`
	ParentID string `json:"parent_id"`
	Name     string `json:"name"`
}

type controlStream struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Publisher string `json:"publisher"`
}

type controlError struct {
	Status  int
	Message string
}

func (e *controlError) Error() string { return e.Message }

var (
	errOffline = &controlError{http.StatusServiceUnavailable, "Bot 与 TS6 的连接暂不可用。"}
	errCleanup = &controlError{http.StatusServiceUnavailable, "旧转播需要重新连接才能完成清理。"}
	errSource  = &controlError{http.StatusConflict, "该来源已离开频道或无法转播。"}
)

type controlPlane struct {
	session atomic.Pointer[controlSession]
}

type controlSession struct {
	in   chan controlRequest
	done chan struct{}
}

type controlRequest struct {
	ctx    context.Context
	action controlAction
	result chan controlResult
}

type controlResult struct {
	state controlState
	err   error
}

func offlineState() controlState {
	return controlState{
		Phase: "offline", Channels: []controlChannel{}, Streams: []controlStream{},
		QualityPreset: "original", MaxBitrateKbps: maxBitrateForSource(0, 0, 0),
	}
}

func (p *controlPlane) attach() (*controlSession, func()) {
	s := &controlSession{in: make(chan controlRequest), done: make(chan struct{})}
	p.session.Store(s)
	return s, func() {
		p.session.CompareAndSwap(s, nil)
		close(s.done)
	}
}

func (p *controlPlane) request(ctx context.Context, action controlAction) (controlState, error) {
	offline := func() (controlState, error) {
		if action.Kind == "state" {
			return offlineState(), nil
		}
		return controlState{}, errOffline
	}
	s := p.session.Load()
	if s == nil {
		return offline()
	}
	req := controlRequest{ctx: ctx, action: action, result: make(chan controlResult, 1)}
	select {
	case <-s.done:
		return offline()
	case <-ctx.Done():
		return controlState{}, ctx.Err()
	case s.in <- req:
	}
	select {
	case result := <-req.result:
		return result.state, result.err
	case <-s.done:
		select {
		case result := <-req.result:
			return result.state, result.err
		default:
			return offline()
		}
	case <-ctx.Done():
		return controlState{}, ctx.Err()
	}
}

func (b *bot) applyControl(action controlAction) error {
	if b.client.Status() != client.StatusConnected || b.client.ChannelID() == 0 {
		return errOffline
	}
	switch action.Kind {
	case "state":
		return nil
	case "relay":
		channel := b.client.ChannelID()
		if channel != action.ChannelID {
			return &controlError{http.StatusConflict, "Bot 已换频道，请刷新来源后重试。"}
		}
		info, ok := b.streams.Get(action.StreamID)
		if !ok {
			return errSource
		}
		src, ok := b.eligible(info, channel)
		if !ok {
			return errSource
		}
		return b.startRelay(src)
	case "stop":
		return b.stopCurrent()
	case "move":
		return b.moveChannel(action.ChannelID)
	case "quality":
		return b.applyQuality(action.Preset, action.BitrateKbps)
	default:
		return &controlError{http.StatusBadRequest, "未知操作。"}
	}
}

func (b *bot) applyQuality(preset string, bitrateKbps int) error {
	selected, ok := qualityPresets[preset]
	if !ok {
		return &controlError{http.StatusBadRequest, "未知画质档位。"}
	}
	b.qualityMu.Lock()
	defer b.qualityMu.Unlock()
	r := b.qualityRun
	if r != nil && r.sourceHeight > 0 && selected.minSourceHeight > r.sourceHeight {
		return &controlError{http.StatusBadRequest, "所选档位高于当前源直播清晰度。"}
	}
	target := selected.bitrateKbps
	if preset == "custom" {
		limit := r.qualityLimit()
		if bitrateKbps < minBitrateKbps || bitrateKbps > limit {
			return &controlError{http.StatusBadRequest, fmt.Sprintf("自定义码率必须在 %d 到 %d kbps 之间。", minBitrateKbps, limit)}
		}
		target = bitrateKbps
	}
	b.QualityPreset, b.TargetBitrateKbps = preset, target
	if r != nil {
		r.setQualityTarget(target)
	}
	return nil
}

// clampQualityLocked reconciles the selection with a new source or a resolution change.
func (b *bot) clampQualityLocked(r *relayRun) {
	if b.QualityPreset == "" || b.TargetBitrateKbps == 0 {
		b.QualityPreset = "original"
		return
	}
	preset := qualityPresets[b.QualityPreset]
	limit := r.qualityLimit()
	if b.TargetBitrateKbps > limit || (r.sourceHeight > 0 && preset.minSourceHeight > r.sourceHeight) {
		b.QualityPreset = "custom"
		b.TargetBitrateKbps = min(b.TargetBitrateKbps, limit)
	}
}

func (b *bot) startRelay(origin source) error {
	if !b.validSource(origin) {
		return errSource
	}
	if b.active != nil && b.active.info.ID == origin.info.ID {
		select {
		case <-b.active.done:
			// Finish cleanup before retrying the same source.
		default:
			return nil
		}
	}
	if err := b.stopCurrent(); err != nil {
		return err
	}
	if !b.validSource(origin) {
		return errSource
	}
	b.active = b.launch(origin)
	return nil
}

func (b *bot) stopCurrent() error {
	if !b.stopRelay() {
		return errCleanup
	}
	b.lastError = ""
	return nil
}

func (b *bot) moveChannel(channel teamspeak.ChannelID) error {
	if channel == b.client.ChannelID() && channel != 0 {
		return nil
	}
	if _, ok := b.client.View().Channel(channel); !ok || channel == 0 {
		return &controlError{http.StatusConflict, "所选频道已不可用。"}
	}
	if err := b.stopCurrent(); err != nil {
		return err
	}
	call, cancel := context.WithTimeout(b.ctx, 7*time.Second)
	defer cancel()
	err := b.client.MoveClient(call, b.client.ClientID(), channel, teamspeak.ClientMoveOptions{})
	if delay, limited := teamspeak.FloodWait(err); limited && delay <= 4*time.Second {
		// Error 524 means TS6 rejected the command before applying it.
		timer := time.NewTimer(delay + 150*time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			err = b.client.MoveClient(call, b.client.ClientID(), channel, teamspeak.ClientMoveOptions{})
		case <-call.Done():
		}
	}
	if err != nil {
		slog.Warn("move failed", "error", err)
		if _, limited := teamspeak.FloodWait(err); limited {
			return &controlError{http.StatusTooManyRequests, "TS6 暂时限制了频道操作，请稍后重试。"}
		}
		return &controlError{http.StatusConflict, "移动失败。请检查 Bot 的频道权限。"}
	}
	clear(b.lists)
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for b.client.ChannelID() != channel {
		select {
		case <-call.Done():
			return &controlError{http.StatusConflict, "服务器尚未确认频道变更，请刷新状态。"}
		case <-poll.C:
		}
	}
	return nil
}

func (b *bot) controlState() controlState {
	view := b.client.View()
	channel := b.client.ChannelID()
	state := controlState{
		Online: true, ChannelID: channelIDString(channel), Phase: "idle",
		DefaultChannel: b.cfg.Server.DefaultChannel,
		Channels:       []controlChannel{}, Streams: []controlStream{}, LastError: b.lastError,
	}
	for _, entry := range view.Channels() {
		state.Channels = append(state.Channels, controlChannel{
			ID: channelIDString(entry.ID), ParentID: channelIDString(entry.ParentID), Name: entry.Name,
		})
	}
	sort.Slice(state.Channels, func(i, j int) bool { return state.Channels[i].Name < state.Channels[j].Name })
	for _, src := range b.sources(channel) {
		publisher, _ := view.Client(src.info.ClientID)
		state.Streams = append(state.Streams, controlStream{
			ID: string(src.info.ID), Name: src.info.Name, Publisher: publisher.Nickname,
		})
	}
	if active := b.active; active != nil {
		state.Phase = active.phaseName()
		state.SourceID = string(active.info.ID)
		state.SourceName = active.info.Name
		state.Viewers = active.viewers.Load()
		state.Packets = active.packets.Load()
	}
	b.qualityMu.Lock()
	r := b.qualityRun
	state.MaxBitrateKbps = r.qualityLimit()
	state.QualityPreset, state.TargetBitrateKbps = b.QualityPreset, b.TargetBitrateKbps
	if r != nil {
		state.VideoCodec = r.videoCodec
		state.SourceWidth, state.SourceHeight = r.sourceWidth, r.sourceHeight
		state.CurrentBitrateKbps = r.bitrate.kbps(time.Now())
		state.SourceBitrateKbps = r.sourceBitrateKbps
	}
	b.qualityMu.Unlock()
	return state
}

func channelIDString(id teamspeak.ChannelID) string {
	return strconv.FormatUint(uint64(id), 10)
}

func relayErrorMessage(err error) string {
	var denied *stream.JoinDeniedError
	switch {
	case err == nil, errors.Is(err, context.Canceled):
		return ""
	case errors.As(err, &denied):
		return "主播拒绝了 Bot 的观看请求。"
	case errors.Is(err, context.DeadlineExceeded):
		return "等待直播授权或视频超时。"
	default:
		return "转播已结束。详细原因见 Bot 日志。"
	}
}
