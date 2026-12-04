package main

import (
	"bytes"
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

func TestNormalizeAnswerSDP(t *testing.T) {
	t.Run("canonical form", func(t *testing.T) {
		const audioFingerprint = "a=fingerprint:sha-256 AA:BB:CC"
		input := `v=0
o=- 123 456 IN IP4 0.0.0.0
s=-
t=0 0
a=x-session:kept
a=msid-semantic:WMS *
a=fingerprint:sha-256 11:22:33
a=group:BUNDLE 0 1
m=video 9 UDP/TLS/RTP/SAVPF 112 110
c=IN IP4 0.0.0.0
a=recvonly
a=rtcp-mux
a=fmtp:110 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640c1f
a=rtpmap:110 H264/90000
a=rtcp-fb:110 nack
a=ice-pwd:video-password
a=x-media:kept
a=setup:active
a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid
a=mid:0
a=ice-ufrag:video-ufrag
a=rtcp-rsize
a=rtpmap:112 H264/90000
a=fmtp:112 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f
a=rtcp-fb:112 nack
a=rtcp-fb:112 nack pli
m=audio 9 UDP/TLS/RTP/SAVPF 111
c=IN IP4 0.0.0.0
a=mid:1
a=fmtp:111 stereo=1;minptime=10
a=ice-pwd:audio-password
a=ice-ufrag:audio-ufrag
a=ice-options:trickle
a=fingerprint:sha-256 AA:BB:CC
a=rtpmap:111 opus/48000/2
a=rtcp-mux
a=recvonly
a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid
a=setup:active
`
		expected := `v=0
o=- 123 2 IN IP4 127.0.0.1
s=-
t=0 0
a=group:BUNDLE 0 1
a=extmap-allow-mixed
a=msid-semantic: WMS
a=x-session:kept
m=video 9 UDP/TLS/RTP/SAVPF 112 110
c=IN IP4 0.0.0.0
a=rtcp:9 IN IP4 0.0.0.0
a=ice-ufrag:video-ufrag
a=ice-pwd:video-password
a=ice-options:trickle
a=fingerprint:sha-256 11:22:33
a=setup:active
a=mid:0
a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid
a=recvonly
a=rtcp-mux
a=rtcp-rsize
a=rtpmap:112 H264/90000
a=rtcp-fb:112 nack
a=rtcp-fb:112 nack pli
a=fmtp:112 level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f
a=rtpmap:110 H264/90000
a=rtcp-fb:110 nack
a=fmtp:110 level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640c1f
a=x-media:kept
m=audio 9 UDP/TLS/RTP/SAVPF 111
c=IN IP4 0.0.0.0
a=rtcp:9 IN IP4 0.0.0.0
a=ice-ufrag:audio-ufrag
a=ice-pwd:audio-password
a=ice-options:trickle
a=fingerprint:sha-256 AA:BB:CC
a=setup:active
a=mid:1
a=extmap:4 urn:ietf:params:rtp-hdrext:sdes:mid
a=recvonly
a=rtcp-mux
a=rtcp-rsize
a=rtpmap:111 opus/48000/2
a=fmtp:111 minptime=10;stereo=1;useinbandfec=1
`
		for _, tc := range []struct {
			name     string
			input    string
			expected string
		}{
			{name: "media override", input: input, expected: expected},
			{
				name:     "inherited fingerprint in both media sections",
				input:    strings.Replace(input, audioFingerprint+"\n", "", 1),
				expected: strings.Replace(expected, audioFingerprint, "a=fingerprint:sha-256 11:22:33", 1),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				got := normalizeAnswerSDP(strings.ReplaceAll(tc.input, "\n", "\r\n"))
				if want := strings.ReplaceAll(tc.expected, "\n", "\r\n"); got != want {
					t.Fatalf("normalized SDP = %q\nwant %q", got, want)
				}
				if second := normalizeAnswerSDP(got); second != got {
					t.Fatalf("normalizing the SDP twice changed it to %q", second)
				}
			})
		}
	})

	t.Run("Pion upstream negotiation", func(t *testing.T) {
		const (
			midURI     = "urn:ietf:params:rtp-hdrext:sdes:mid"
			highMode1  = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f"
			highMode0  = "level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=640c1f"
			baseline   = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"
			opusStereo = "minptime=10;stereo=1;useinbandfec=1"
		)
		feedback := []webrtc.RTCPFeedback{
			{Type: "goog-remb"}, {Type: "transport-cc"}, {Type: "ccm", Parameter: "fir"},
			{Type: "nack"}, {Type: "nack", Parameter: "pli"},
		}
		publisherMedia := &webrtc.MediaEngine{}
		for _, codec := range []struct {
			kind webrtc.RTPCodecType
			webrtc.RTPCodecParameters
		}{
			{
				kind: webrtc.RTPCodecTypeVideo,
				RTPCodecParameters: webrtc.RTPCodecParameters{
					PayloadType:        112,
					RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: highMode1, RTCPFeedback: feedback},
				},
			},
			{
				kind: webrtc.RTPCodecTypeVideo,
				RTPCodecParameters: webrtc.RTPCodecParameters{
					PayloadType:        110,
					RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: highMode0, RTCPFeedback: feedback},
				},
			},
			{
				kind: webrtc.RTPCodecTypeVideo,
				RTPCodecParameters: webrtc.RTPCodecParameters{
					PayloadType:        120,
					RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: baseline},
				},
			},
			{
				kind: webrtc.RTPCodecTypeAudio,
				RTPCodecParameters: webrtc.RTPCodecParameters{
					PayloadType:        111,
					RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: opusStereo},
				},
			},
		} {
			if err := publisherMedia.RegisterCodec(codec.RTPCodecParameters, codec.kind); err != nil {
				t.Fatal(err)
			}
		}
		if err := publisherMedia.RegisterHeaderExtension(webrtc.RTPHeaderExtensionCapability{URI: midURI}, webrtc.RTPCodecTypeAudio); err != nil {
			t.Fatal(err)
		}

		var settings webrtc.SettingEngine
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		newPeer := func(api *webrtc.API) *webrtc.PeerConnection {
			t.Helper()
			pc, err := api.NewPeerConnection(webrtc.Configuration{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pc.Close() })
			return pc
		}
		publisher := newPeer(webrtc.NewAPI(webrtc.WithSettingEngine(settings), webrtc.WithMediaEngine(publisherMedia)))
		for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeVideo, webrtc.RTPCodecTypeAudio} {
			if _, err := publisher.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendonly}); err != nil {
				t.Fatal(err)
			}
		}
		offer, err := publisher.CreateOffer(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := publisher.SetLocalDescription(offer); err != nil {
			t.Fatal(err)
		}
		receiverAPI, err := newUpstreamMediaAPI(settings)
		if err != nil {
			t.Fatal(err)
		}
		receiver := newPeer(receiverAPI)
		answer, err := newMediaLink(receiver).acceptOffer(offer.SDP)
		if err != nil {
			t.Fatal(err)
		}
		for _, description := range []struct {
			name string
			sdp  string
		}{
			{name: "publisher offer", sdp: offer.SDP},
			{name: "native answer", sdp: receiver.LocalDescription().SDP},
			{name: "normalized answer", sdp: answer},
		} {
			t.Run(description.name, func(t *testing.T) {
				_, media, foundVideo := strings.Cut(description.sdp, "\r\nm=video ")
				video, audio, foundAudio := strings.Cut(media, "\r\nm=audio ")
				if !foundVideo || !foundAudio {
					t.Fatalf("missing video or audio section in SDP:\n%s", description.sdp)
				}
				header, _, _ := strings.Cut(video, "\r\n")
				if fields := strings.Fields(header); len(fields) < 4 || !slices.Contains(fields[2:], "112") || !slices.Contains(fields[2:], "110") {
					t.Errorf("both H264 payload types must be in the video media line: %q", header)
				}
				for _, line := range []string{
					"a=rtpmap:112 H264/90000",
					"a=fmtp:112 " + highMode1,
					"a=rtpmap:110 H264/90000",
					"a=fmtp:110 " + highMode0,
					"a=rtpmap:120 H264/90000",
					"a=fmtp:120 " + baseline,
				} {
					if !strings.Contains("\r\n"+video+"\r\n", "\r\n"+line+"\r\n") {
						t.Errorf("missing %q in video section:\n%s", line, video)
					}
				}
				for _, pt := range []string{"112", "110"} {
					for _, fb := range []string{"goog-remb", "transport-cc", "ccm fir", "nack", "nack pli"} {
						line := "a=rtcp-fb:" + pt + " " + fb
						if !strings.Contains("\r\n"+video+"\r\n", "\r\n"+line+"\r\n") {
							t.Errorf("missing %q in video section:\n%s", line, video)
						}
					}
				}
				foundMID := false
				for line := range strings.Lines(audio) {
					fields := strings.Fields(line)
					if len(fields) == 2 && strings.HasPrefix(fields[0], "a=extmap:") && fields[1] == midURI {
						foundMID = true
						break
					}
				}
				if !foundMID {
					t.Errorf("missing MID extension in audio section:\n%s", audio)
				}
			})
		}
		if err := publisher.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
			t.Fatalf("publisher rejected normalized answer: %v", err)
		}
	})
}

func TestNormalizeAnswerSDPWithBitrate(t *testing.T) {
	const input = "v=0\r\nb=AS:8000\r\nt=0 0\r\n" +
		"m=video 9 UDP/TLS/RTP/SAVPF 96\r\nc=IN IP4 0.0.0.0\r\n" +
		"b=AS:6000\r\nb=TIAS:5900000\r\nb=CT:7000\r\na=recvonly\r\n" +
		"m=audio 9 UDP/TLS/RTP/SAVPF 111\r\nc=IN IP4 0.0.0.0\r\n" +
		"b=AS:192\r\nb=TIAS:128000\r\na=recvonly\r\n"
	original := normalizeAnswerSDP(input)
	if got := normalizeAnswerSDPWithBitrate(input, 0); got != original {
		t.Fatalf("zero cap normalized to %q, want %q", got, original)
	}
	got := normalizeAnswerSDPWithBitrate(input, 1800)
	want := strings.Replace(original, "\r\nb=AS:6000\r\nb=TIAS:5900000\r\n", "\r\n", 1)
	want = strings.Replace(want, "\r\nb=CT:7000\r\n", "\r\nb=CT:7000\r\nb=AS:1800\r\n", 1)
	if got != want {
		t.Fatalf("capped SDP normalized to %q, want %q", got, want)
	}
	if second := normalizeAnswerSDPWithBitrate(got, 1800); second != got {
		t.Fatalf("normalizing the capped SDP twice changed it to %q", second)
	}
}

func TestQualityREMBTracksCapAndLiftsOnOriginal(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
	defer cancel()
	const ssrc uint32 = 4321
	run := &relayRun{qualityWake: make(chan struct{}, 1)}
	run.setQualityTarget(1800)
	writes := make(chan []rtcp.Packet, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run.sendQualityREMB(ctx, ssrc, func(packets []rtcp.Packet) error {
			select {
			case writes <- packets:
			case <-ctx.Done():
			}
			return nil
		})
	}()
	receive := func(within time.Duration, wantBitrate float32) {
		t.Helper()
		select {
		case packets := <-writes:
			if len(packets) != 1 {
				t.Fatalf("RTCP packet count = %d, want 1", len(packets))
			}
			remb, ok := packets[0].(*rtcp.ReceiverEstimatedMaximumBitrate)
			if !ok {
				t.Fatalf("RTCP packet type = %T, want REMB", packets[0])
			}
			if remb.Bitrate != wantBitrate || !slices.Equal(remb.SSRCs, []uint32{ssrc}) {
				t.Errorf("REMB = %+v, want %g bps for SSRC %d", remb, wantBitrate, ssrc)
			}
		case <-time.After(within):
			t.Fatalf("missing REMB for %g bps", wantBitrate)
		}
	}
	receive(800*time.Millisecond, 1_800_000)
	receive(2*time.Second, 1_800_000)
	run.setQualityTarget(0)
	receive(800*time.Millisecond, 25_000_000)
	receive(2*time.Second, 25_000_000)
	select {
	case packets := <-writes:
		t.Fatalf("unexpected REMB in original mode: %v", packets)
	case <-time.After(1100 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(800 * time.Millisecond):
		t.Fatal("REMB sender did not stop after cancellation")
	}
}

func TestMediaLinkReplaysEarlyICERestartCandidate(t *testing.T) {
	var settings webrtc.SettingEngine
	settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	settings.SetIncludeLoopbackCandidate(true)
	settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	api, err := newMediaAPI(settings, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	newPeer := func() *webrtc.PeerConnection {
		peer, err := api.NewPeerConnection(webrtc.Configuration{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = peer.Close() })
		return peer
	}
	publisher, receiver := newPeer(), newPeer()
	link := newMediaLink(receiver)
	if _, err := publisher.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio); err != nil {
		t.Fatal(err)
	}
	makeOffer := func(options *webrtc.OfferOptions) webrtc.SessionDescription {
		offer, err := publisher.CreateOffer(options)
		if err != nil {
			t.Fatal(err)
		}
		if err := publisher.SetLocalDescription(offer); err != nil {
			t.Fatal(err)
		}
		return offer
	}
	applyOffer := func(offer webrtc.SessionDescription) {
		answer, err := link.acceptOffer(offer.SDP)
		if err != nil {
			t.Fatal(err)
		}
		if err := publisher.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
			t.Fatal(err)
		}
	}
	ufrag := func(offer webrtc.SessionDescription) string {
		for line := range strings.Lines(offer.SDP) {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "a=ice-ufrag:"); ok {
				return value
			}
		}
		t.Fatal("offer has no ICE ufrag")
		return ""
	}
	initial := makeOffer(nil)
	applyOffer(initial)
	restart := makeOffer(&webrtc.OfferOptions{ICERestart: true})
	restartUfrag := ufrag(restart)
	if restartUfrag == ufrag(initial) {
		t.Fatal("ICE restart did not change the ufrag")
	}

	// Use a known address to distinguish this trickled candidate in Pion's stats.
	const candidateIP, candidatePort = "127.0.0.1", 45999
	candidate := stream.IceCandidate{Candidate: "candidate:1 1 udp 2130706431 " + candidateIP + " 45999 typ host ufrag " + restartUfrag}
	link.onCandidate(candidate)
	if len(link.remote) != 1 || link.remote[0].Candidate != candidate.Candidate {
		t.Fatalf("restart candidate was not queued: %+v", link.remote)
	}
	applyOffer(restart)
	if len(link.remote) != 0 {
		t.Fatalf("candidate queue was not cleared: %+v", link.remote)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, stat := range receiver.GetStats() {
			if c, ok := stat.(webrtc.ICECandidateStats); ok && c.Type == webrtc.StatsTypeRemoteCandidate && c.IP == candidateIP && c.Port == candidatePort {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("replayed candidate did not appear in the receiver's ICE stats")
}

func TestForwardRTPToTwoViewers(t *testing.T) {
	opus := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}
	vp8 := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000}
	for _, tc := range []struct {
		name         string
		audio, video *webrtc.RTPCodecCapability
		codec        webrtc.RTPCodecCapability
	}{
		{name: "opus", audio: &opus, codec: opus},
		{name: "vp8", video: &vp8, codec: vp8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			var settings webrtc.SettingEngine
			settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
			settings.SetIncludeLoopbackCandidate(true)
			settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
			api, err := newMediaAPI(settings, tc.audio, tc.video)
			if err != nil {
				t.Fatal(err)
			}

			newPeer := func() *webrtc.PeerConnection {
				peer, err := api.NewPeerConnection(webrtc.Configuration{})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = peer.Close() })
				return peer
			}
			newTrack := func(id string) *webrtc.TrackLocalStaticRTP {
				track, err := webrtc.NewTrackLocalStaticRTP(tc.codec, id, "test-stream")
				if err != nil {
					t.Fatal(err)
				}
				return track
			}
			published := newTrack("publisher")
			relayed := newTrack("relay")
			publisher, upstream := newPeer(), newPeer()
			if _, err := publisher.AddTrack(published); err != nil {
				t.Fatal(err)
			}
			forwarded := make(chan struct{}, 1)
			forwardErr := make(chan error, 1)
			upstream.OnTrack(func(src *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
				forwardErr <- forwardRTP(relayed, src, func(*rtp.Packet) {
					select {
					case forwarded <- struct{}{}:
					default:
					}
				})
			})
			connectMediaTestPeers(t, ctx, publisher, upstream)

			type reception struct {
				viewer int
				packet *rtp.Packet
				err    error
			}
			const viewers = 2
			received := make(chan reception, viewers)
			for i := range viewers {
				downstream, viewer := newPeer(), newPeer()
				if _, err := downstream.AddTrack(relayed); err != nil {
					t.Fatal(err)
				}
				viewer.OnTrack(func(src *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
					deadline, _ := ctx.Deadline()
					if err := src.SetReadDeadline(deadline); err != nil {
						received <- reception{viewer: i, err: err}
						return
					}
					packet, _, err := src.ReadRTP()
					received <- reception{viewer: i, packet: packet, err: err}
				})
				connectMediaTestPeers(t, ctx, downstream, viewer)
			}

			payload := []byte{0x17, 0x00, 0xff, 0x80, 0x00, 0x53, 0xa1}
			tick := time.NewTicker(20 * time.Millisecond)
			defer tick.Stop()
			var sequence uint16
			seen := [viewers]bool{}
			for count := 0; count < viewers; {
				select {
				case <-ctx.Done():
					t.Fatalf("waiting for relayed RTP: viewers received %v", seen)
				case err := <-forwardErr:
					t.Fatalf("RTP forwarding ended early: %v", err)
				case <-tick.C:
					sequence++
					packet := &rtp.Packet{Header: rtp.Header{
						Version: 2, Marker: true, SequenceNumber: sequence,
						Timestamp: uint32(sequence) * (tc.codec.ClockRate / 50), CSRC: []uint32{0x12345678},
					}, Payload: payload}
					if err := packet.SetExtension(1, []byte{0x22, 0x33}); err != nil {
						t.Fatal(err)
					}
					if err := published.WriteRTP(packet); err != nil {
						t.Fatal(err)
					}
				case got := <-received:
					if got.err != nil {
						t.Fatalf("viewer %d: %v", got.viewer, got.err)
					}
					if !bytes.Equal(got.packet.Payload, payload) {
						t.Fatalf("viewer %d: payload %x, want %x", got.viewer, got.packet.Payload, payload)
					}
					if got.packet.Extension || len(got.packet.CSRC) != 0 {
						t.Fatalf("viewer %d: source extension or CSRC leaked to destination", got.viewer)
					}
					if !seen[got.viewer] {
						seen[got.viewer] = true
						count++
					}
				}
			}
			select {
			case <-forwarded:
			case <-ctx.Done():
				t.Fatal("no forwarding observation")
			}
		})
	}
}

func connectMediaTestPeers(t *testing.T, ctx context.Context, sender, receiver *webrtc.PeerConnection) {
	t.Helper()
	setLocal := func(peer *webrtc.PeerConnection, description webrtc.SessionDescription) {
		t.Helper()
		gathered := webrtc.GatheringCompletePromise(peer)
		if err := peer.SetLocalDescription(description); err != nil {
			t.Fatal(err)
		}
		select {
		case <-gathered:
		case <-ctx.Done():
			t.Fatal("ICE gathering did not finish")
		}
	}
	offer, err := sender.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	setLocal(sender, offer)
	if err := receiver.SetRemoteDescription(*sender.LocalDescription()); err != nil {
		t.Fatal(err)
	}
	answer, err := receiver.CreateAnswer(nil)
	if err != nil {
		t.Fatal(err)
	}
	setLocal(receiver, answer)
	if err := sender.SetRemoteDescription(*receiver.LocalDescription()); err != nil {
		t.Fatal(err)
	}
}
