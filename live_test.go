package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	teamspeak "github.com/honeybbq/teamspeak-go"
	"github.com/honeybbq/teamspeak-go/client"
	"github.com/honeybbq/teamspeak-go/identity"
	"github.com/honeybbq/teamspeak-go/stream"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// TestLiveTS6Relay requires a dedicated test server that permits channel chat
// and P2P publication for freshly generated identities. The optional admin key
// enables a round trip through a temporary test-owned permanent channel.
func TestLiveTS6Relay(t *testing.T) {
	addr := os.Getenv("TS6_RELAY_TEST_ADDR")
	if addr == "" {
		t.Skip("TS6_RELAY_TEST_ADDR is unset")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
	defer cancel()
	name := fmt.Sprintf("relay-test-%x", time.Now().UnixMilli())
	const passwordEnv = "TS6_RELAY_TEST_PASSWORD"
	var lastConnect time.Time
	paceConnect := func() {
		// The test places four identities behind one address. Pace initial
		// handshakes so a fresh TS6 server does not throttle the fourth client.
		if delay := 4*time.Second - time.Since(lastConnect); delay > 0 {
			timer := time.NewTimer(delay)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
		lastConnect = time.Now()
	}
	newIdentity := func() *identity.Identity {
		id, err := identity.Generate(ctx, 8)
		requireLive(t, "generate test identity", err)
		return id
	}
	newClient := func(role string) (*client.Client, *stream.Streams) {
		c, err := client.New(newIdentity(), addr, name+"-"+role, client.WithServerPassword(os.Getenv(passwordEnv)))
		requireLive(t, "create "+role, err)
		s := stream.New(c, stream.Options{})
		t.Cleanup(func() {
			closeCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = s.Close(closeCtx)
			_ = c.Disconnect(closeCtx)
		})
		call, stop := context.WithTimeout(ctx, 15*time.Second)
		defer stop()
		paceConnect()
		requireLive(t, "connect "+role, c.Connect(call))
		requireLive(t, "wait for channel view of "+role, c.WaitView(call))
		if !s.Supported() {
			t.Fatal("server does not advertise STREAM_P2P")
		}
		return c, s
	}
	publisher, sources := newClient("pub")
	viewer, announcements := newClient("view")
	otherViewer, otherAnnouncements := newClient("other")
	original := publisher.ChannelID()
	if original != viewer.ChannelID() || original != otherViewer.ChannelID() {
		t.Fatal("test clients joined different default channels")
	}

	var cfg config
	cfg.Server.Address, cfg.Server.Nickname, cfg.Server.PasswordEnv = addr, name+"-bot", passwordEnv
	cfg.Policy.MaxViewers = 1
	var created teamspeak.ChannelID
	channelName := name + "-move"
	if adminKey := os.Getenv("TS6_RELAY_TEST_ADMIN_KEY"); adminKey != "" {
		requireLive(t, "redeem the dedicated server's test admin key", publisher.UsePrivilegeKey(ctx, adminKey))
		var err error
		created, err = publisher.CreateChannel(ctx, teamspeak.ChannelCreateOptions{
			Name: channelName, IsPermanent: new(true),
		})
		requireLive(t, "create a public test channel", err)
		if created == 0 || created == original {
			t.Fatalf("server returned an invalid ID for the newly created channel: %d", created)
		}
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			for _, member := range []*client.Client{otherViewer, publisher} {
				if member.ChannelID() == created {
					if err := member.MoveClient(cleanup, member.ClientID(), original, teamspeak.ClientMoveOptions{}); err != nil {
						t.Errorf("return test client %d to the original channel: %v", member.ClientID(), err)
					}
				}
			}
			if err := publisher.DeleteChannel(cleanup, created, teamspeak.ChannelDeleteOptions{}); err != nil {
				t.Errorf("delete test channel %q: %v", channelName, err)
			}
		})
		if publisher.ChannelID() == created {
			requireLive(t, "return the test channel creator to the original channel", publisher.MoveClient(ctx, publisher.ClientID(), original, teamspeak.ClientMoveOptions{}))
		}
		cfg.Server.DefaultChannel = channelName
	}
	media, err := openMediaNetwork(cfg)
	requireLive(t, "bind relay WebRTC UDP socket", err)
	defer media.mux.Close()
	botID := newIdentity()
	botCtx, stopBot := context.WithCancel(ctx)
	botDone := make(chan struct{})
	var botErr error
	heartbeat := filepath.Join(t.TempDir(), "health")
	controls := &controlPlane{}
	handler := newWebHandler(testWebToken, controls.request)
	webRequest := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		call, stop := context.WithTimeout(ctx, 8*time.Second)
		defer stop()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, webTestRequest(method, path, body).WithContext(call))
		return recorder
	}
	webCall := func(method, path, body string) controlState {
		t.Helper()
		recorder := webRequest(method, path, body)
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s %s returned %d: %s", method, path, recorder.Code, recorder.Body.String())
		}
		var state controlState
		requireLive(t, "decode Web API state", json.Unmarshal(recorder.Body.Bytes(), &state))
		return state
	}
	if state := webCall(http.MethodGet, "/api/state", ""); state.Online || state.Phase != "offline" {
		t.Fatalf("Web API state before connecting: %+v", state)
	}
	paceConnect()
	go func() {
		defer close(botDone)
		botErr = connect(botCtx, cfg, botID, media, heartbeat, controls)
	}()
	defer func() {
		stopBot()
		select {
		case <-botDone:
			if !t.Failed() && !errors.Is(botErr, context.Canceled) {
				t.Errorf("relay session ended: %v", botErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("relay session did not exit after cancellation")
		}
	}()
	wait := func(stage string, timeout time.Duration, ready func() bool) {
		t.Helper()
		t.Log(stage)
		call, stop := context.WithTimeout(ctx, timeout)
		defer stop()
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for !ready() {
			select {
			case <-tick.C:
			case <-botDone:
				t.Fatalf("%s: relay session ended: %v", stage, botErr)
			case <-call.Done():
				t.Fatalf("%s: %v", stage, call.Err())
			}
		}
	}
	restServerCommands := func() {
		t.Helper()
		// The optional channel operations add several commands to the bot's
		// TS6 flood counter. Let the counter decay before the next group.
		timer := time.NewTimer(10 * time.Second)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-botDone:
			t.Fatalf("relay session ended while pacing server commands: %v", botErr)
		}
	}
	wait("wait for relay to connect and advertise readiness", 20*time.Second, func() bool {
		_, err := os.Stat(heartbeat)
		return err == nil
	})
	moveRelay := func(target teamspeak.ChannelID) {
		t.Helper()
		targetID := channelIDString(target)
		body := fmt.Sprintf(`{"channel_id":%q}`, targetID)
		state := webCall(http.MethodPost, "/api/move", body)
		if !state.Online || state.ChannelID != targetID || state.Phase != "idle" {
			t.Fatalf("Web API move to channel %s returned state %+v", targetID, state)
		}
	}
	if created != 0 {
		state := webCall(http.MethodGet, "/api/state", "")
		if !state.Online || state.ChannelID != channelIDString(created) {
			t.Fatalf("Web API state after connecting to the configured default channel: %+v", state)
		}
		moveRelay(original)
		restServerCommands()
	}

	pub, err := sources.Publish(ctx, stream.PublishOptions{Name: name + "-screen"})
	requireLive(t, "publish source screen", err)
	requests := make(chan *stream.JoinRequest, 1)
	pub.OnRequest(func(request *stream.JoinRequest) {
		select {
		case requests <- request:
		default:
		}
	})
	wait("wait for source screen to reach the viewer", 10*time.Second, func() bool {
		_, ok := announcements.Get(pub.ID())
		return ok
	})

	// Confirm channel chat can list the same source that the Web API will relay.
	listed := make(chan struct{}, 1)
	viewer.OnTextMessage(func(e client.TextMessageEvent) {
		if e.InvokerName == cfg.Server.Nickname && strings.Contains(e.Message, "[ID "+string(pub.ID())+"]") {
			wake(listed)
		}
	})
	var lastList time.Time
	wait("wait for !streams to list the public source", 8*time.Second, func() bool {
		select {
		case <-listed:
			return true
		default:
		}
		if time.Since(lastList) >= time.Second {
			lastList = time.Now()
			call, stop := context.WithTimeout(ctx, 2*time.Second)
			defer stop()
			requireLive(t, "send !streams", viewer.SendChannelMessage(call, "!streams"))
		}
		return false
	})
	relayBody := func(id stream.ID) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{
			"stream_id":  string(id),
			"channel_id": channelIDString(original),
		})
		requireLive(t, "encode Web API relay request", err)
		return string(body)
	}
	private, err := otherAnnouncements.Publish(ctx, stream.PublishOptions{
		Name: name + "-private", Accessibility: new(stream.AccessibilityPrivate),
	})
	requireLive(t, "publish private source", err)
	wait("wait for private source announcement", 8*time.Second, func() bool {
		_, ok := announcements.Get(private.ID())
		return ok
	})
	privateResponse := webRequest(http.MethodPost, "/api/relay", relayBody(private.ID()))
	if privateResponse.Code != http.StatusConflict {
		t.Fatalf("private source got HTTP %d with body %s", privateResponse.Code, privateResponse.Body.String())
	}
	requireLive(t, "stop private source", private.Stop(ctx, 0))
	if state := webCall(http.MethodPost, "/api/relay", relayBody(pub.ID())); !state.Online || state.SourceID != string(pub.ID()) {
		t.Fatalf("Web API state after starting the relay: %+v", state)
	}
	var request *stream.JoinRequest
	wait("wait for the bot's upstream watch request", 10*time.Second, func() bool {
		select {
		case request = <-requests:
			return true
		default:
			return false
		}
	})

	newPeer := func() *webrtc.PeerConnection {
		var settings webrtc.SettingEngine
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetIncludeLoopbackCandidate(true)
		pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(settings)).NewPeerConnection(webrtc.Configuration{})
		requireLive(t, "create test WebRTC peer", err)
		t.Cleanup(func() { _ = pc.Close() })
		return pc
	}
	pubPC := newPeer()
	_, err = pubPC.AddTransceiverFromKind(webrtc.RTPCodecTypeAudio, webrtc.RTPTransceiverInit{
		Direction: webrtc.RTPTransceiverDirectionSendonly,
	})
	requireLive(t, "add idle audio section to source offer", err)
	video, err := webrtc.NewTrackLocalStaticRTP(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeVP8, ClockRate: 90000,
	}, "video", "screen")
	requireLive(t, "create synthetic VP8 track", err)
	sender, err := pubPC.AddTrack(video)
	requireLive(t, "add synthetic VP8 track", err)
	go drainRTCP(sender, nil)
	up := newMediaLink(pubPC)
	offer, err := pubPC.CreateOffer(nil)
	requireLive(t, "create publisher SDP offer", err)
	requireLive(t, "set publisher SDP offer", pubPC.SetLocalDescription(offer))
	accepted, err := request.Accept(ctx, offer.SDP, "relay integration test")
	requireLive(t, "accept relay's watch request", err)
	accepted.OnAnswer(func(sdp string) {
		if err := up.setRemote(webrtc.SDPTypeAnswer, sdp); err != nil {
			up.fail(err)
		}
	})
	accepted.OnCandidate(up.onCandidate)
	go up.signal(ctx, accepted.Peer)
	payload := []byte{0x10, 0x00, 0x53, 0xa1, 0xff, 0x5a, 0x63}
	go func() {
		tick := time.NewTicker(33 * time.Millisecond)
		defer tick.Stop()
		var sequence uint16
		var timestamp uint32
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				sequence++
				timestamp += 2970
				err := video.WriteRTP(&rtp.Packet{Header: rtp.Header{
					Version: 2, Marker: true, SequenceNumber: sequence, Timestamp: timestamp,
				}, Payload: payload})
				if err != nil {
					up.fail(err)
					return
				}
			}
		}
	}()
	var relayed stream.Info
	wait("wait for the relay to announce a new stream", 20*time.Second, func() bool {
		select {
		case err := <-up.fault:
			t.Fatalf("publisher WebRTC signalling: %v", err)
		default:
		}
		for _, info := range announcements.List() {
			entry, ok := viewer.View().Client(info.ClientID)
			if ok && entry.Nickname == cfg.Server.Nickname && strings.HasPrefix(info.Name, relayPrefix) {
				relayed = info
				return true
			}
		}
		return false
	})
	wait("wait for the Web API to report the published relay", 5*time.Second, func() bool {
		state := webCall(http.MethodGet, "/api/state", "")
		return state.Online && state.Phase == "published" && state.SourceID == string(pub.ID())
	})

	if created != 0 {
		requireLive(t, "move the other viewer into the test channel", otherViewer.MoveClient(ctx, otherViewer.ClientID(), created, teamspeak.ClientMoveOptions{}))
		wait("wait for the other viewer to join the test channel", 5*time.Second, func() bool {
			return otherViewer.ChannelID() == created
		})
		deniedCtx, stopDenied := context.WithTimeout(ctx, 5*time.Second)
		_, err = otherAnnouncements.Watch(deniedCtx, relayed.ID, stream.WatchOptions{
			Message: "relay integration test cross-channel viewer", ClientID: relayed.ClientID,
		})
		stopDenied()
		if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Fatalf("cross-channel viewer got %v, want a rejection for %s", err, relayed.ID)
		}
		t.Logf("cross-channel watch rejected: %v", err)
	}

	t.Log("watch relay publication through TeamSpeak as a same-channel viewer")
	watchCtx, stopWatch := context.WithTimeout(ctx, 15*time.Second)
	defer stopWatch()
	view, err := announcements.Watch(watchCtx, relayed.ID, stream.WatchOptions{Message: "relay integration test viewer"})
	requireLive(t, "watch relay publication", err)
	viewPC := newPeer()
	down := newMediaLink(viewPC)
	received := make(chan []byte, 1)
	viewPC.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		deadline, _ := watchCtx.Deadline()
		if err := remote.SetReadDeadline(deadline); err != nil {
			down.fail(err)
			return
		}
		packet, _, err := remote.ReadRTP()
		if err != nil {
			down.fail(err)
			return
		}
		select {
		case received <- packet.Payload:
		default:
		}
	})
	view.OnCandidate(down.onCandidate)
	requireLive(t, "set relay offer on viewer", down.setRemote(webrtc.SDPTypeOffer, view.Offer()))
	answer, err := viewPC.CreateAnswer(nil)
	requireLive(t, "create viewer SDP answer", err)
	requireLive(t, "set viewer SDP answer", viewPC.SetLocalDescription(answer))
	requireLive(t, "send viewer SDP answer", view.Answer(watchCtx, answer.SDP))
	go down.signal(ctx, view.Peer)
	select {
	case got := <-received:
		if !bytes.Equal(got, payload) {
			t.Fatalf("viewer RTP payload %x, want %x", got, payload)
		}
		t.Logf("viewer received unchanged VP8 RTP payload for relay %s", relayed.ID)
	case err := <-down.fault:
		t.Fatalf("viewer WebRTC signalling: %v", err)
	case <-watchCtx.Done():
		t.Fatal("timed out waiting for relayed RTP")
	}

	if created != 0 {
		restServerCommands()
	}
	requireLive(t, "send !stop", viewer.SendChannelMessage(ctx, "!stop"))
	wait("wait for !stop to remove the relay announcement", 15*time.Second, func() bool {
		_, exists := announcements.Get(relayed.ID)
		return !exists
	})
	wait("wait for the Web API to report idle after !stop", 5*time.Second, func() bool {
		state := webCall(http.MethodGet, "/api/state", "")
		return state.Online && state.Phase == "idle" && state.SourceID == ""
	})
	if _, ok := announcements.Get(pub.ID()); !ok {
		t.Fatal("the source announcement should still exist after !stop")
	}

	if created == 0 {
		t.Log("skipping cross-channel checks because TS6_RELAY_TEST_ADMIN_KEY is unset")
		return
	}
	restServerCommands()
	createdID := channelIDString(created)
	wait("wait for the Web API to list the new test channel", 5*time.Second, func() bool {
		state := webCall(http.MethodGet, "/api/state", "")
		for _, channel := range state.Channels {
			if channel.ID == createdID && channel.Name == channelName {
				return true
			}
		}
		return false
	})
	for _, target := range []teamspeak.ChannelID{created, original} {
		moveRelay(target)
		state := webCall(http.MethodGet, "/api/state", "")
		if !state.Online || state.ChannelID != channelIDString(target) {
			t.Fatalf("Web API state after moving to channel %d: %+v", target, state)
		}
	}
	requireLive(t, "send !come privately from another channel", otherViewer.SendPrivateMessage(ctx, relayed.ClientID, "!come"))
	wait("wait for private !come to move the relay across channels", 8*time.Second, func() bool {
		state := webCall(http.MethodGet, "/api/state", "")
		return state.Online && state.ChannelID == createdID && state.Phase == "idle"
	})
}

func requireLive(t *testing.T, stage string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", stage, err)
	}
}
