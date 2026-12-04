package main

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/ice/v4"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

type mediaNetwork struct {
	settings webrtc.SettingEngine
	config   webrtc.Configuration
	mux      interface{ Close() error }
}

func openMediaNetwork(c config) (*mediaNetwork, error) {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: c.ICE.UDPPort})
	if err != nil {
		return nil, err
	}
	mux := webrtc.NewICEUDPMux(nil, socket)
	n := &mediaNetwork{mux: mux}
	n.settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	n.settings.SetICEUDPMux(mux)
	n.settings.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	if c.ICE.AdvertiseIP != "" {
		n.settings.SetNAT1To1IPs([]string{c.ICE.AdvertiseIP}, webrtc.ICECandidateTypeHost)
	}
	if len(c.ICE.URLs) != 0 {
		n.config.ICEServers = []webrtc.ICEServer{{URLs: c.ICE.URLs}}
	}
	return n, nil
}

func newMediaAPI(settings webrtc.SettingEngine, audio, video *webrtc.RTPCodecCapability) (*webrtc.API, error) {
	m := &webrtc.MediaEngine{}
	// Register exactly the negotiated source codec. Pion resolves the downstream PT.
	if audio == nil {
		audio = &webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: *audio, PayloadType: 111}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	if video != nil {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: *video, PayloadType: 96}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(m)), nil
}

func newUpstreamMediaAPI(settings webrtc.SettingEngine) (*webrtc.API, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterDefaultCodecs(); err != nil {
		return nil, fmt.Errorf("register default upstream codecs: %w", err)
	}
	feedback := []webrtc.RTCPFeedback{
		{Type: "goog-remb"}, {Type: "transport-cc"}, {Type: "ccm", Parameter: "fir"},
		{Type: "nack"}, {Type: "nack", Parameter: "pli"},
	}
	// Use unused local PTs. Pion matches the formats and answers with the offer's PTs.
	for mode := 0; mode <= 1; mode++ {
		codec := webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{
				MimeType:     webrtc.MimeTypeH264,
				ClockRate:    90000,
				SDPFmtpLine:  fmt.Sprintf("level-asymmetry-allowed=1;packetization-mode=%d;profile-level-id=640c1f", mode),
				RTCPFeedback: feedback,
			},
			PayloadType: webrtc.PayloadType(114 + mode),
		}
		if err := m.RegisterCodec(codec, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, fmt.Errorf("register upstream H264 High mode %d: %w", mode, err)
		}
	}
	// NewAPI's default interceptors register MID on video through simulcast setup.
	mid := webrtc.RTPHeaderExtensionCapability{URI: "urn:ietf:params:rtp-hdrext:sdes:mid"}
	if err := m.RegisterHeaderExtension(mid, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, fmt.Errorf("register upstream audio MID extension: %w", err)
	}
	return webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(m)), nil
}

type relayTrack struct {
	remote *webrtc.TrackRemote
	local  *webrtc.TrackLocalStaticRTP
}

func supportedCodec(mime string) bool {
	switch strings.ToLower(mime) {
	case "video/vp8", "video/vp9", "video/h264", "video/av1", "audio/opus":
		return true
	}
	return false
}

func forwardRTP(dst *webrtc.TrackLocalStaticRTP, src *webrtc.TrackRemote, observe func(*rtp.Packet)) error {
	for {
		pkt, _, err := src.ReadRTP()
		if err != nil {
			return err
		}
		if observe != nil {
			observe(pkt)
		}
		// Source RTP header extensions and CSRCs belong to the upstream session.
		pkt.Extension = false
		pkt.ExtensionProfile = 0
		pkt.Extensions = nil
		pkt.CSRC = nil
		// A single disconnected viewer must not interrupt the source or other viewers.
		_ = dst.WriteRTP(pkt)
	}
}

type mediaLink struct {
	pc        *webrtc.PeerConnection
	local     chan stream.IceCandidate
	fault     chan error
	signalMu  sync.Mutex // Serializes upstream renegotiation with candidate sends.
	mu        sync.Mutex
	remote    []webrtc.ICECandidateInit
	remoteSet bool
}

func newMediaLink(pc *webrtc.PeerConnection) *mediaLink {
	l := &mediaLink{pc: pc, local: make(chan stream.IceCandidate, 64), fault: make(chan error, 1)}
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		v := c.ToJSON()
		if v.SDPMid != nil && *v.SDPMid == "" {
			v.SDPMid = nil
		}
		slog.Debug("ICE local candidate", "candidate", v.Candidate)
		select {
		case l.local <- stream.IceCandidate{Candidate: v.Candidate, SDPMid: v.SDPMid, SDPMLineIndex: v.SDPMLineIndex}:
		default:
			l.fail(fmt.Errorf("local ICE candidate queue full"))
		}
	})
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateFailed || state == webrtc.PeerConnectionStateClosed {
			l.fail(fmt.Errorf("WebRTC connection %s", state))
		}
	})
	return l
}

func (l *mediaLink) fail(err error) {
	select {
	case l.fault <- err:
	default:
	}
}

func (l *mediaLink) setRemote(kind webrtc.SDPType, sdp string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.setRemoteLocked(kind, sdp)
}

func (l *mediaLink) acceptOffer(sdp string, maxVideoBitrateKbps ...int) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.setRemoteLocked(webrtc.SDPTypeOffer, sdp); err != nil {
		return "", err
	}
	answer, err := l.pc.CreateAnswer(nil)
	if err != nil {
		return "", err
	}
	if err := l.pc.SetLocalDescription(answer); err != nil {
		return "", err
	}
	if len(maxVideoBitrateKbps) != 0 {
		return normalizeAnswerSDPWithBitrate(answer.SDP, maxVideoBitrateKbps[0]), nil
	}
	return normalizeAnswerSDP(answer.SDP), nil
}

func normalizeAnswerSDP(sdp string) string {
	return normalizeAnswerSDPWithBitrate(sdp, 0)
}

func normalizeAnswerSDPWithBitrate(sdp string, maxVideoBitrateKbps int) string {
	const (
		fingerprint = "a=fingerprint:"
		extmapMixed = "a=extmap-allow-mixed"
		msidWMS     = "a=msid-semantic: WMS"
	)
	newline := "\r\n"
	if !strings.Contains(sdp, newline) {
		newline = "\n"
	}
	body, trailingNewline := strings.CutSuffix(sdp, newline)
	lines := strings.Split(body, newline)
	firstMedia := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "m=") })
	if firstMedia == -1 {
		firstMedia = len(lines)
	}
	session := make([]string, 0, firstMedia)
	var fingerprints []string
	for _, line := range lines[:firstMedia] {
		switch {
		case strings.HasPrefix(line, "o="):
			fields := strings.Fields(line)
			if len(fields) == 6 {
				line = strings.Join(fields[:2], " ") + " 2 IN IP4 127.0.0.1"
			}
		case strings.HasPrefix(line, "a=msid-semantic:"):
			value := strings.TrimSpace(strings.TrimPrefix(line, "a=msid-semantic:"))
			if value == "WMS" || value == "WMS *" {
				line = msidWMS
			}
		case firstMedia < len(lines) && strings.HasPrefix(line, fingerprint):
			fingerprints = append(fingerprints, line)
			continue
		}
		session = append(session, line)
	}
	if firstMedia < len(lines) {
		if !slices.Contains(session, extmapMixed) {
			session = append(session, extmapMixed)
		}
		if !slices.ContainsFunc(session, func(line string) bool { return strings.HasPrefix(line, "a=msid-semantic:") }) {
			session = append(session, msidWMS)
		}
	}
	orderAnswerLines(session, []string{
		"v=", "o=", "s=", "i=", "u=", "e=", "p=", "c=", "b=", "t=", "r=", "z=", "k=",
		"a=group:", extmapMixed, "a=msid-semantic:",
	})
	result := session
	for remaining := lines[firstMedia:]; len(remaining) > 0; {
		end := 1
		for end < len(remaining) && !strings.HasPrefix(remaining[end], "m=") {
			end++
		}
		media := normalizeAnswerMedia(slices.Clone(remaining[:end]), fingerprints, maxVideoBitrateKbps)
		remaining = remaining[end:]
		result = append(result, media...)
	}
	if trailingNewline {
		result = append(result, "")
	}
	return strings.Join(result, newline)
}

func normalizeAnswerMedia(media, fingerprints []string, maxVideoBitrateKbps int) []string {
	m := strings.Fields(media[0])
	isRTP := len(m) >= 4 && (m[0] == "m=audio" || m[0] == "m=video")
	if isRTP && m[0] == "m=video" && maxVideoBitrateKbps > 0 {
		media = slices.DeleteFunc(media, func(line string) bool {
			return strings.HasPrefix(line, "b=AS:") || strings.HasPrefix(line, "b=TIAS:")
		})
		media = append(media, "b=AS:"+strconv.Itoa(maxVideoBitrateKbps))
	}
	if isRTP && m[1] != "0" {
		if !slices.ContainsFunc(media, func(line string) bool { return strings.HasPrefix(line, "a=rtcp:") }) {
			media = append(media, "a=rtcp:9 IN IP4 0.0.0.0")
		}
		if !slices.Contains(media, "a=rtcp-rsize") {
			media = append(media, "a=rtcp-rsize")
		}
	}
	const iceOptions = "a=ice-options:"
	if i := slices.IndexFunc(media, func(line string) bool { return strings.HasPrefix(line, iceOptions) }); i == -1 {
		media = append(media, iceOptions+"trickle")
	} else if !slices.Contains(strings.Fields(strings.TrimPrefix(media[i], iceOptions)), "trickle") {
		media[i] += " trickle"
	}
	if !slices.ContainsFunc(media, func(line string) bool { return strings.HasPrefix(line, "a=fingerprint:") }) {
		media = append(media, fingerprints...)
	}
	if isRTP && m[0] == "m=audio" {
		const opusFmtp = "a=fmtp:111 "
		for i, line := range media {
			if value, ok := strings.CutPrefix(line, opusFmtp); ok {
				params := strings.Split(value, ";")
				for j, param := range params {
					params[j] = strings.TrimSpace(param)
				}
				if slices.Contains(params, "minptime=10") && slices.Contains(params, "stereo=1") {
					media[i] = opusFmtp + "minptime=10;stereo=1;useinbandfec=1"
				}
			}
		}
	}
	order := []string{
		"m=", "i=", "c=", "b=", "k=", "a=rtcp:", "a=ice-ufrag:", "a=ice-pwd:", iceOptions,
		"a=fingerprint:", "a=setup:", "a=mid:", "a=extmap:",
		"a=recvonly", "a=sendonly", "a=sendrecv", "a=inactive", "a=rtcp-mux", "a=rtcp-rsize",
	}
	if isRTP {
		for _, pt := range m[3:] {
			order = append(order, "a=rtpmap:"+pt, "a=rtcp-fb:"+pt, "a=fmtp:"+pt)
		}
		order = append(order, "a=rtcp-fb:*")
	}
	orderAnswerLines(media, order)
	return media
}

func orderAnswerLines(lines, order []string) {
	ranks := make(map[string]int, len(order))
	for i, key := range order {
		ranks[key] = i + 1
	}
	rank := func(line string) int {
		key := line
		if name, value, ok := strings.Cut(line, ":"); ok && strings.HasPrefix(line, "a=") {
			key = name + ":"
			switch name {
			case "a=rtpmap", "a=rtcp-fb", "a=fmtp":
				pt, _, _ := strings.Cut(value, " ")
				key += pt
			}
		} else if len(line) >= 2 && !strings.HasPrefix(line, "a=") {
			key = line[:2]
		}
		if index := ranks[key]; index > 0 {
			return index
		}
		return len(order) + 1
	}
	slices.SortStableFunc(lines, func(a, b string) int { return cmp.Compare(rank(a), rank(b)) })
}

func (l *mediaLink) setRemoteLocked(kind webrtc.SDPType, sdp string) error {
	if err := l.pc.SetRemoteDescription(webrtc.SessionDescription{Type: kind, SDP: sdp}); err != nil {
		return err
	}
	l.remoteSet = true
	// Native peers can offer mDNS or other candidates Pion cannot use. Other
	// candidates may still connect; session timeouts handle the failure case.
	for _, c := range l.remote {
		if err := l.addRemote(c); err != nil {
			slog.Info("ICE candidate ignored after retry", "error", err)
		}
	}
	l.remote = nil
	return nil
}

func (l *mediaLink) onCandidate(c stream.IceCandidate) {
	l.mu.Lock()
	defer l.mu.Unlock()
	v := webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: c.SDPMid, SDPMLineIndex: c.SDPMLineIndex}
	if l.remoteSet {
		if err := l.addRemote(v); err == nil {
			return
		} else {
			slog.Debug("ICE candidate buffered for retry", "error", err)
		}
	}
	const maxRemoteCandidates = 128
	if len(l.remote) == maxRemoteCandidates {
		copy(l.remote, l.remote[1:])
		l.remote = l.remote[:maxRemoteCandidates-1]
	}
	l.remote = append(l.remote, v)
}

func (l *mediaLink) addRemote(c webrtc.ICECandidateInit) error {
	// Pion returns nil when it drops a candidate with an unmatched ufrag.
	if candidate, err := ice.UnmarshalCandidate(strings.TrimPrefix(c.Candidate, "candidate:")); err == nil {
		if ufrag, ok := candidate.GetExtension("ufrag"); ok {
			for line := range strings.Lines(l.pc.RemoteDescription().SDP) {
				if strings.TrimRight(line, "\r\n") == "a=ice-ufrag:"+ufrag.Value {
					return l.pc.AddICECandidate(c)
				}
			}
			return fmt.Errorf("ICE candidate ufrag %q is absent from remote SDP", ufrag.Value)
		}
	}
	return l.pc.AddICECandidate(c)
}

func (l *mediaLink) signal(ctx context.Context, peer *stream.Peer) {
	for {
		select {
		case <-ctx.Done():
			return
		case c := <-l.local:
			l.signalMu.Lock()
			if ctx.Err() != nil {
				l.signalMu.Unlock()
				return
			}
			call, cancel := context.WithTimeout(ctx, 5*time.Second)
			err := peer.SendCandidate(call, c)
			cancel()
			l.signalMu.Unlock()
			if err != nil {
				slog.Warn("ICE candidate send failed", "error", err)
				l.fail(err)
				return
			}
			mid := "<nil>"
			if c.SDPMid != nil {
				mid = *c.SDPMid
			}
			var mline any = "<nil>"
			if c.SDPMLineIndex != nil {
				mline = *c.SDPMLineIndex
			}
			slog.Debug("ICE candidate sent", "candidate", c.Candidate, "mid", mid, "mline", mline)
		}
	}
}

func drainRTCP(sender *webrtc.RTPSender, requestKeyframe func()) {
	for {
		packets, _, err := sender.ReadRTCP()
		if err != nil {
			return
		}
		for _, p := range packets {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				if requestKeyframe != nil {
					requestKeyframe()
				}
			}
		}
	}
}
