package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

const relayPrefix = "[TS6 Relay] "

const (
	relayAwaitingApproval int32 = iota
	relayAwaitingVideo
	relayReceiving
	relayPublished
)

type source struct {
	info    stream.Info
	uid     teamspeak.UID
	channel teamspeak.ChannelID
}

type relayRun struct {
	source
	cancel  context.CancelFunc
	done    chan struct{}
	phase   atomic.Int32
	viewers atomic.Int32
	packets atomic.Uint64
	err     error // read after done closes
	dirty   bool  // failed publication teardown requires a new TS6 connection

	qualityTarget     atomic.Int32
	qualitySDPLimited atomic.Bool
	qualityWake       chan struct{}

	// Video metrics are read and updated under bot.qualityMu.
	videoCodec        string
	sourceWidth       int
	sourceHeight      int
	sourceBitrateKbps int
	bitrate           bitrateMeter
}

func (r *relayRun) qualityLimit() int {
	if r == nil {
		return maxBitrateForSource(0, 0, 0)
	}
	return maxBitrateForSource(r.sourceWidth, r.sourceHeight, r.sourceBitrateKbps)
}

func (r *relayRun) setQualityTarget(kbps int) {
	if r.qualityTarget.Swap(int32(kbps)) != int32(kbps) {
		r.wakeQuality()
	}
}

func (r *relayRun) wakeQuality() {
	select {
	case r.qualityWake <- struct{}{}:
	default:
	}
}

func (b *bot) observeVideo(r *relayRun, now time.Time, mime string, pkt *rtp.Packet) {
	width, height, detected := probeVideoResolution(mime, pkt.Payload)
	b.qualityMu.Lock()
	defer b.qualityMu.Unlock()
	if b.qualityRun != r {
		return
	}
	r.bitrate.add(now, pkt.MarshalSize())
	r.sourceBitrateKbps = max(r.sourceBitrateKbps, r.bitrate.kbps(now))
	if detected && (width != r.sourceWidth || height != r.sourceHeight) {
		r.sourceWidth, r.sourceHeight = width, height
		b.clampQualityLocked(r)
		r.setQualityTarget(b.TargetBitrateKbps)
	}
}

func (r *relayRun) sendQualityREMB(ctx context.Context, ssrc uint32, writeRTCP func([]rtcp.Packet) error) {
	const interval = time.Second
	const liftBitrate = 25_000_000
	var timer *time.Timer
	var tick <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	var lastTarget int32
	repeatLift := false
	update := func(periodic bool) {
		if ctx.Err() != nil {
			return
		}
		target := r.qualityTarget.Load()
		sdpLimited := r.qualitySDPLimited.Swap(false)
		var bps int32
		switch {
		case target > 0 && (periodic || target != lastTarget):
			bps = target * 1000
			repeatLift = false
		case target == 0 && (lastTarget > 0 || sdpLimited):
			bps = liftBitrate
			repeatLift = true
		case target == 0 && periodic && repeatLift:
			bps = liftBitrate
			repeatLift = false
		default:
			return
		}
		lastTarget = target
		if err := writeRTCP([]rtcp.Packet{&rtcp.ReceiverEstimatedMaximumBitrate{
			Bitrate: float32(bps), SSRCs: []uint32{ssrc},
		}}); err != nil {
			slog.Debug("upstream REMB send failed", "ssrc", ssrc, "error", err)
		}
		if target > 0 || repeatLift {
			if timer == nil {
				timer = time.NewTimer(interval)
			} else {
				timer.Reset(interval)
			}
			tick = timer.C
		} else {
			tick = nil
		}
	}
	update(false)
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.qualityWake:
			update(false)
		case <-tick:
			update(true)
		}
	}
}

func (r *relayRun) phaseName() string {
	switch r.phase.Load() {
	case relayAwaitingVideo:
		return "awaiting_video"
	case relayReceiving:
		return "receiving"
	case relayPublished:
		return "published"
	default:
		return "awaiting_approval"
	}
}

func (b *bot) launch(origin source) *relayRun {
	ctx, cancel := context.WithCancel(b.ctx)
	r := &relayRun{source: origin, cancel: cancel, done: make(chan struct{}), qualityWake: make(chan struct{}, 1)}
	b.qualityMu.Lock()
	b.qualityRun = r
	b.clampQualityLocked(r)
	r.setQualityTarget(b.TargetBitrateKbps)
	b.qualityMu.Unlock()
	go func() {
		defer close(r.done)
		defer cancel()
		defer func() {
			b.qualityMu.Lock()
			b.qualityRun = nil
			b.qualityMu.Unlock()
		}()
		r.err = b.runRelay(ctx, r)
		if r.err != nil && !errors.Is(r.err, context.Canceled) {
			slog.Warn("relay ended", "stream", r.info.ID, "error", r.err)
		}
	}()
	return r
}

func (b *bot) runRelay(ctx context.Context, r *relayRun) error {
	setup, cancelSetup := context.WithTimeout(ctx, 25*time.Second)
	defer cancelSetup()
	view, err := b.streams.Watch(setup, r.info.ID, stream.WatchOptions{Message: "TS6 Relay Bot: request to watch and republish"})
	if err != nil {
		return fmt.Errorf("watch source: %w", err)
	}
	slog.Info("watch approved", "stream", r.info.ID, "audio", r.info.Audio)
	r.phase.Store(relayAwaitingVideo)
	defer func() {
		call, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := view.Leave(call); err != nil && !errors.Is(err, teamspeak.ErrNotConnected) {
			r.dirty = true
			slog.Warn("leave source", "error", err)
		}
	}()
	removeSignalHandler := view.OnSignal(func(raw stream.RawSignal) {
		slog.Info("upstream raw signal", "stream", r.info.ID, "cmd", raw.Cmd, "json", raw.JSON)
	})
	defer removeSignalHandler()
	upstreamAPI, err := newUpstreamMediaAPI(b.media.settings)
	if err != nil {
		return err
	}
	pc, err := upstreamAPI.NewPeerConnection(b.media.config)
	if err != nil {
		return err
	}
	defer pc.Close()
	rembCtx, cancelREMB := context.WithCancel(ctx)
	defer cancelREMB()
	link := newMediaLink(pc)
	answerSource := func(ctx context.Context, offer string) (string, error) {
		target := int(r.qualityTarget.Load())
		answer, err := link.acceptOffer(offer, target)
		if err != nil {
			return "", fmt.Errorf("accept source offer: %w", err)
		}
		if err := view.Answer(ctx, answer); err != nil {
			return "", fmt.Errorf("answer source offer: %w", err)
		}
		// A cap can be cleared while the answer is in flight or before video arrives.
		if target > 0 {
			r.qualitySDPLimited.Store(true)
			r.wakeQuality()
		}
		return answer, nil
	}
	pc.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		slog.Info("upstream ICE state", "stream", r.info.ID, "state", state.String())
	})
	view.OnCandidate(func(c stream.IceCandidate) {
		slog.Debug("upstream remote candidate", "stream", r.info.ID, "candidate", c.Candidate)
		link.onCandidate(c)
	})
	view.OnClosed(func(stream.PeerClosedEvent) { link.fail(errors.New("source stopped")) })
	offers := make(chan string, 8)
	removeOfferHandler := view.OnOffer(func(sdp string) {
		select {
		case offers <- sdp:
		default:
			link.fail(errors.New("source offer queue full"))
		}
	})
	defer removeOfferHandler()
	tracks := make(chan relayTrack, 2)
	var videoTime atomic.Int64
	var gotAudio, gotVideo atomic.Bool
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		mime := remote.Codec().MimeType
		slog.Info("upstream track", "stream", r.info.ID, "kind", remote.Kind().String(), "codec", mime)
		if !supportedCodec(mime) {
			if remote.Kind() == webrtc.RTPCodecTypeVideo {
				link.fail(fmt.Errorf("unsupported video codec %s", mime))
			}
			return
		}
		got := &gotAudio
		id := "audio"
		if remote.Kind() == webrtc.RTPCodecTypeVideo {
			got, id = &gotVideo, "video"
		}
		if !got.CompareAndSwap(false, true) {
			return
		}
		out, err := webrtc.NewTrackLocalStaticRTP(remote.Codec().RTPCodecCapability, id, "screen")
		if err != nil {
			link.fail(err)
			return
		}
		var observe func(*rtp.Packet)
		if remote.Kind() == webrtc.RTPCodecTypeVideo {
			_, codec, _ := strings.Cut(mime, "/")
			b.qualityMu.Lock()
			r.videoCodec = strings.ToUpper(codec)
			b.qualityMu.Unlock()
			r.phase.CompareAndSwap(relayAwaitingVideo, relayReceiving)
			go r.sendQualityREMB(rembCtx, uint32(remote.SSRC()), pc.WriteRTCP)
			observe = func(pkt *rtp.Packet) {
				now := time.Now()
				r.packets.Add(1)
				videoTime.Store(now.UnixNano())
				b.observeVideo(r, now, mime, pkt)
			}
		}
		tracks <- relayTrack{remote: remote, local: out}
		err = forwardRTP(out, remote, observe)
		if remote.Kind() == webrtc.RTPCodecTypeVideo {
			link.fail(err)
		}
	})
	offerSDP := view.Offer()
	slog.Debug("upstream offer", "stream", r.info.ID, "bytes", len(offerSDP), "sdp", offerSDP)
	answerSDP, err := answerSource(setup, offerSDP)
	if err != nil {
		return err
	}
	waitDelay := func(ctx context.Context, delay time.Duration) error {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		return ctx.Err()
	}
	slog.Debug("upstream answer sent", "stream", r.info.ID, "bytes", len(answerSDP), "sdp", answerSDP)
	// The TS6 client installs the remote description asynchronously after Answer.
	if err := waitDelay(ctx, 50*time.Millisecond); err != nil {
		return err
	}
	signalCtx, cancelSignal := context.WithCancel(ctx)
	answerRenegotiation := func(sdp string) error {
		// Accepting an ICE restart can queue candidates before the answer is sent.
		link.signalMu.Lock()
		defer link.signalMu.Unlock()
		if err := signalCtx.Err(); err != nil {
			return err
		}
		call, cancel := context.WithTimeout(signalCtx, 5*time.Second)
		_, err := answerSource(call, sdp)
		cancel()
		if err != nil {
			cancelSignal()
			return err
		}
		slog.Info("upstream renegotiation answered", "stream", r.info.ID)
		return waitDelay(signalCtx, 50*time.Millisecond)
	}
	offersDone := make(chan struct{})
	defer func() {
		cancelSignal()
		<-offersDone
	}()
	go func() {
		defer close(offersDone)
		for {
			select {
			case <-signalCtx.Done():
				return
			case sdp := <-offers:
				if signalCtx.Err() != nil {
					return
				}
				slog.Info("upstream renegotiation offer", "stream", r.info.ID, "bytes", len(sdp))
				if err := answerRenegotiation(sdp); err != nil {
					link.fail(err)
					return
				}
			}
		}
	}()
	go link.signal(signalCtx, view.Peer)
	video, audio, err := waitTracks(setup, tracks, link.fault, r.info.Audio)
	if err != nil {
		return err
	}
	if !b.validSource(r.source) {
		return errors.New("source is no longer eligible")
	}
	media := video.remote.Codec().RTPCodecCapability
	var sound *webrtc.RTPCodecCapability
	if audio.remote != nil {
		codec := audio.remote.Codec().RTPCodecCapability
		sound = &codec
	}
	api, err := newMediaAPI(b.media.settings, sound, &media)
	if err != nil {
		return err
	}
	pub, err := b.streams.Publish(setup, stream.PublishOptions{
		Name: relayPrefix + "Screen share", ViewerLimit: b.cfg.Policy.MaxViewers, Audio: sound != nil,
	})
	if err != nil {
		// If the attempt reached the server, disconnect before another publish.
		r.dirty = true
		return fmt.Errorf("publish: %w", err)
	}
	slog.Info("relay published", "source", r.info.ID, "publication", pub.ID(), "video", media.MimeType, "audio", sound != nil)
	defer func() {
		call, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := pub.Stop(call, 0); err != nil && !pub.Ended() {
			r.dirty = true
			slog.Warn("stop publication", "error", err)
		}
	}()
	r.phase.Store(relayPublished)
	return b.serveViewers(ctx, r, pub, api, link, video, audio, &videoTime)
}

func waitTracks(ctx context.Context, tracks <-chan relayTrack, fault <-chan error, wantAudio bool) (video, audio relayTrack, err error) {
	var audioDeadline <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return video, audio, fmt.Errorf("source media: %w", ctx.Err())
		case err = <-fault:
			return video, audio, err
		case <-audioDeadline:
			return video, audio, nil
		case t := <-tracks:
			if t.remote.Kind() == webrtc.RTPCodecTypeVideo {
				video = t
				if !wantAudio || audio.remote != nil {
					return video, audio, nil
				}
				timer := time.NewTimer(2 * time.Second)
				defer timer.Stop()
				audioDeadline = timer.C
			} else {
				audio = t
				if video.remote != nil {
					return video, audio, nil
				}
			}
		}
	}
}

type downstream struct {
	viewer   stream.Viewer
	peer     *stream.ViewerPeer
	link     *mediaLink
	cancel   context.CancelFunc
	deadline time.Time
}

func (d *downstream) close() {
	d.cancel()
	_ = d.link.pc.Close()
	call, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = d.peer.Close(call)
}

func (b *bot) serveViewers(ctx context.Context, r *relayRun, pub *stream.Published, api *webrtc.API, upstream *mediaLink,
	video, audio relayTrack, lastVideo *atomic.Int64) error {
	requests := make(chan *stream.JoinRequest, 32)
	pub.OnRequest(func(req *stream.JoinRequest) {
		select {
		case <-ctx.Done():
		case requests <- req:
		default:
			b.deny(ctx, req)
		}
	})
	pub.OnEnded(func(e stream.EndedEvent) { upstream.fail(fmt.Errorf("publication ended: %s", e.Cause)) })
	peers := make(map[teamspeak.ClientID]*downstream)
	defer func() {
		for _, d := range peers {
			// Publication stop sends the signalling cleanup for all remaining peers.
			d.cancel()
			_ = d.link.pc.Close()
		}
	}()
	keyframe := make(chan struct{}, 1)
	requestKeyframe := func() {
		select {
		case keyframe <- struct{}{}:
		default:
		}
	}
	var lastPLI time.Time
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-upstream.fault:
			return err
		case req := <-requests:
			v := req.Viewer()
			if ctx.Err() != nil || !b.validSource(r.source) || !b.allowedViewer(r.source, v) ||
				len(peers) >= b.cfg.Policy.MaxViewers || peers[v.ClientID] != nil {
				b.deny(ctx, req)
				continue
			}
			d, err := b.openViewer(ctx, req, api, video, audio, requestKeyframe)
			if err != nil {
				slog.Warn("viewer setup failed", "client", v.ClientID, "error", err)
				b.deny(ctx, req)
				continue
			}
			if ctx.Err() != nil || !b.validSource(r.source) || !b.allowedViewer(r.source, v) {
				d.close()
				continue
			}
			peers[v.ClientID] = d
			r.viewers.Store(int32(len(peers)))
		case <-keyframe:
			if time.Since(lastPLI) >= time.Second {
				_ = upstream.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(video.remote.SSRC())}})
				lastPLI = time.Now()
			}
		case now := <-tick.C:
			if !b.validSource(r.source) {
				return errors.New("source or bot left the channel, or source authorization changed")
			}
			if last := lastVideo.Load(); last != 0 && now.Sub(time.Unix(0, last)) > 25*time.Second {
				return errors.New("source RTP timed out")
			}
			for id, d := range peers {
				state := d.link.pc.ConnectionState()
				var fault error
				select {
				case fault = <-d.link.fault:
				default:
				}
				if fault != nil || !b.allowedViewer(r.source, d.viewer) ||
					(!d.deadline.IsZero() && now.After(d.deadline)) {
					d.close()
					delete(peers, id)
					r.viewers.Store(int32(len(peers)))
				} else if state == webrtc.PeerConnectionStateConnected && !d.deadline.IsZero() {
					d.deadline = time.Time{}
					requestKeyframe()
				}
			}
		}
	}
}

func (b *bot) deny(ctx context.Context, req *stream.JoinRequest) {
	call, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = req.Deny(call, "Relay viewing unavailable or not authorized")
}

func (b *bot) openViewer(ctx context.Context, req *stream.JoinRequest, api *webrtc.API,
	video, audio relayTrack, keyframe func()) (*downstream, error) {
	pc, err := api.NewPeerConnection(b.media.config)
	if err != nil {
		return nil, err
	}
	pending := true
	defer func() {
		if pending {
			_ = pc.Close()
		}
	}()
	link := newMediaLink(pc)
	sendOnly := webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}
	// The native TS6 client expects m=audio before m=video, even without audio.
	if audio.local == nil {
		if _, err := pc.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, sendOnly); err != nil {
			return nil, err
		}
	} else {
		tx, err := pc.AddTransceiverFromTrack(audio.local, sendOnly)
		if err != nil {
			return nil, err
		}
		go drainRTCP(tx.Sender(), nil)
	}
	tx, err := pc.AddTransceiverFromTrack(video.local, sendOnly)
	if err != nil {
		return nil, err
	}
	go drainRTCP(tx.Sender(), keyframe)
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return nil, err
	}
	if err := pc.SetLocalDescription(offer); err != nil {
		return nil, err
	}
	call, cancelCall := context.WithTimeout(ctx, 5*time.Second)
	defer cancelCall()
	peer, err := req.Accept(call, offer.SDP, "TS6 Relay")
	if err != nil {
		return nil, err
	}
	peer.OnAnswer(func(sdp string) {
		if err := link.setRemote(webrtc.SDPTypeAnswer, sdp); err != nil {
			link.fail(err)
		}
	})
	peer.OnCandidate(link.onCandidate)
	peer.OnClosed(func(stream.PeerClosedEvent) { link.fail(errors.New("viewer left")) })
	peer.OnOffer(func(string) { link.fail(errors.New("viewer tried to renegotiate")) })
	peerCtx, cancelPeer := context.WithCancel(ctx)
	go link.signal(peerCtx, peer.Peer)
	pending = false
	return &downstream{viewer: req.Viewer(), peer: peer, link: link, cancel: cancelPeer, deadline: time.Now().Add(15 * time.Second)}, nil
}
