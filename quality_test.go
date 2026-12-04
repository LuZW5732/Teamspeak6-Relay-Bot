package main

import (
	"encoding/binary"
	"errors"
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"
)

func TestMaxBitrateForSource(t *testing.T) {
	for _, tc := range []struct{ height, observed, want int }{
		{2160, 0, 16000},
		{1440, 0, 10000},
		{1080, 7999, 8000},
		{1080, 8001, 8500},
		{720, 0, 4500},
		{540, 0, 2500},
		{480, -50, 1500},
		{0, 0, 8000},
		{720, 19999, 20000},
		{720, math.MaxInt, 20000},
	} {
		if got := maxBitrateForSource(1920, tc.height, tc.observed); got != tc.want {
			t.Errorf("height %d, observed %d: got %d, want %d", tc.height, tc.observed, got, tc.want)
		}
	}
}

func TestProbeVP8Resolution(t *testing.T) {
	frame := []byte{0, 0, 0, 0x9d, 0x01, 0x2a, 0x80, 0xc7, 0x38, 0x44}
	for _, descriptor := range [][]byte{
		{0x10},
		{0x90, 0x00},
		{0x90, 0xf0, 0x80, 0x01, 0x02, 0x03},
		{0x90, 0x90, 0x7f, 0x03},
	} {
		packet := append(append([]byte(nil), descriptor...), frame...)
		width, height, ok := probeVideoResolution("VIDEO/vp8", packet)
		if !ok || width != 1920 || height != 1080 {
			t.Errorf("descriptor %x: got %dx%d, ok=%t", descriptor, width, height, ok)
		}
		for end := range packet {
			if _, _, ok := probeVideoResolution("video/VP8", packet[:end]); ok {
				t.Fatalf("truncated VP8 packet accepted at %d", end)
			}
		}
	}
	for _, malformed := range [][]byte{
		append([]byte{0x11}, frame...),
		append([]byte{0x00}, frame...),
		{0x10, 1, 0, 0, 0x9d, 0x01, 0x2a, 0xff, 0x01, 0xff, 0x01},
		{0x10, 0, 0, 0, 0x9d, 0x00, 0x2a, 0xff, 0x01, 0xff, 0x01},
	} {
		if _, _, ok := probeVideoResolution("video/VP8", malformed); ok {
			t.Errorf("invalid VP8 packet accepted: %x", malformed)
		}
	}
}

// spsFixture builds the SPS fields through VUI presence. The high-profile
// fixtures exercise a scaling list and signed picture-order fields.
func spsFixture(chroma int, separate, interlaced bool, cropBottom int) []byte {
	var bits []byte
	write := func(value, count int) {
		for i := count - 1; i >= 0; i-- {
			bits = append(bits, byte(value>>i&1))
		}
	}
	ue := func(number int) {
		count := 0
		for value := number + 1; value > 0; value >>= 1 {
			count++
		}
		write(0, count-1)
		write(number+1, count)
	}
	if chroma >= 0 {
		write(100, 8)
	} else {
		write(66, 8)
	}
	write(40, 16)
	ue(0)
	if chroma >= 0 {
		ue(chroma)
		if chroma == 3 {
			write(0, 1)
			if separate {
				bits[len(bits)-1] = 1
			}
		}
		ue(0)
		ue(0)
		write(0, 1)
		write(1, 1)
		write(1, 1)
		ue(16) // Signed delta -8 stops updates for the first scaling list.
		write(0, 7)
		if chroma == 3 {
			write(0, 4)
		}
	}
	ue(0)
	ue(1)
	write(0, 1)
	ue(1)
	ue(2)
	ue(2)
	ue(0)
	ue(1)
	ue(1)
	write(0, 1)
	ue(119)
	if interlaced {
		ue(33)
		write(0, 2)
	} else {
		ue(67)
		write(1, 1)
	}
	write(3, 2)
	ue(0)
	ue(0)
	ue(0)
	ue(cropBottom)
	write(1, 2)
	for len(bits)%8 != 0 {
		write(0, 1)
	}
	packet := []byte{0x67}
	zeros := 0
	for i := 0; i < len(bits); i += 8 {
		var value byte
		for _, bit := range bits[i : i+8] {
			value = value<<1 | bit
		}
		if zeros == 2 && value <= 3 {
			packet = append(packet, 3)
			zeros = 0
		}
		packet = append(packet, value)
		if value == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return packet
}

func TestProbeH264Resolution(t *testing.T) {
	for _, tc := range []struct {
		chroma     int
		separate   bool
		interlaced bool
		cropBottom int
	}{
		{-1, false, false, 4},
		{1, false, true, 2},
		{2, false, true, 4},
		{3, false, false, 8},
		{3, true, true, 4},
	} {
		sps := spsFixture(tc.chroma, tc.separate, tc.interlaced, tc.cropBottom)
		stap := binary.BigEndian.AppendUint16([]byte{0x78, 0x00, 0x01, 0x09}, uint16(len(sps)))
		stap = append(stap, sps...)
		for _, packet := range [][]byte{sps, stap} {
			w, h, ok := probeVideoResolution("video/H264", packet)
			if !ok || w != 1920 || h != 1080 {
				t.Errorf("SPS fixture %+v, payload %x: got %dx%d, ok=%t", tc, packet, w, h, ok)
			}
		}
		for end := range sps {
			if _, _, ok := probeVideoResolution("video/H264", sps[:end]); ok {
				t.Fatalf("truncated SPS accepted at %d", end)
			}
		}
		if _, _, ok := probeVideoResolution("video/H264", append(stap, 0)); ok {
			t.Error("STAP-A with truncated length accepted")
		}
	}
	for _, malformed := range [][]byte{
		{0x78, 0, 0},
		{0x78, 0, 2, 0x67},
		{0x67, 0, 0, 3},
		{0x67, 0, 0, 3, 4},
		{0x67, 0x64, 0, 40, 0, 0, 0, 0, 0},
		spsFixture(1, false, false, 600),
	} {
		if _, _, ok := probeVideoResolution("video/H264", malformed); ok {
			t.Errorf("invalid H264 packet accepted: %x", malformed)
		}
	}
}

func TestBitrateMeter(t *testing.T) {
	var meter bitrateMeter
	start := time.Now()
	first := start.Add(37 * time.Millisecond)
	second := start.Add(237 * time.Millisecond)
	meter.add(second, 125000)
	meter.add(first, 250000)
	meter.add(second.Add(time.Millisecond), -123)
	for _, tc := range []struct {
		offset time.Duration
		want   int
	}{
		{37*time.Millisecond - time.Nanosecond, 0},
		{37 * time.Millisecond, 1000},
		{237 * time.Millisecond, 1500},
		{2037*time.Millisecond - time.Nanosecond, 1500},
		{2037 * time.Millisecond, 500},
		{2237*time.Millisecond - time.Nanosecond, 500},
		{2237 * time.Millisecond, 0},
		{time.Hour, 0},
	} {
		if rate := meter.kbps(start.Add(tc.offset)); rate != tc.want {
			t.Errorf("at %v: got %d kbps, want %d", tc.offset, rate, tc.want)
		}
	}

	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			meter.add(start.Add(time.Hour), 250)
			meter.kbps(start.Add(time.Hour))
		})
	}
	wg.Wait()
	if rate := meter.kbps(start.Add(time.Hour)); rate != 10 {
		t.Errorf("after concurrent adds: got %d kbps, want 10", rate)
	}
}

func TestBitrateMeterSustainedInput(t *testing.T) {
	var meter bitrateMeter
	start := time.Unix(0, 0)
	const spacing = 250 * time.Microsecond
	const samples = int(bitrateWindow / spacing)
	for i := range 5 * samples {
		now := start.Add(time.Duration(i) * spacing)
		meter.add(now, 1000)
		if got, want := meter.kbps(now), min(i+1, samples)*4; got != want {
			t.Fatalf("sample %d: rate = %d kbps, want %d", i, got, want)
		}
	}
	if rate := meter.kbps(start.Add(6 * bitrateWindow)); rate != 0 {
		t.Fatalf("after input stopped: rate = %d kbps", rate)
	}
}

func TestVideoQualityTracksSource(t *testing.T) {
	newRun := func() *relayRun {
		return &relayRun{qualityWake: make(chan struct{}, 1)}
	}
	run := newRun()
	b := bot{qualityRun: run}
	start := time.Now()
	packet := func(width, height, size int) *rtp.Packet {
		payload := make([]byte, size)
		copy(payload, []byte{0x10, 0, 0, 0, 0x9d, 0x01, 0x2a})
		binary.LittleEndian.PutUint16(payload[7:9], uint16(width))
		binary.LittleEndian.PutUint16(payload[9:11], uint16(height))
		return &rtp.Packet{Payload: payload}
	}
	checkRejection := func(preset string, rate int) {
		t.Helper()
		var controlErr *controlError
		if err := b.applyQuality(preset, rate); !errors.As(err, &controlErr) || controlErr.Status != http.StatusBadRequest {
			t.Fatalf("applyQuality(%q, %d) = %v, want HTTP 400", preset, rate, err)
		}
	}
	checkTarget := func(preset string, rate int) {
		t.Helper()
		if b.QualityPreset != preset || b.TargetBitrateKbps != rate || run.qualityTarget.Load() != int32(rate) {
			t.Fatalf("preset = %q, target = %d, relay target = %d; want %q and %d", b.QualityPreset,
				b.TargetBitrateKbps, run.qualityTarget.Load(), preset, rate)
		}
		select {
		case <-run.qualityWake:
		default:
			t.Fatal("missing quality wake")
		}
	}

	b.observeVideo(run, start, "video/VP8", packet(1280, 720, 1000))
	checkRejection("1080p", 0)
	checkRejection("custom", minBitrateKbps-1)
	checkRejection("custom", 4501)
	if err := b.applyQuality("custom", 4500); err != nil {
		t.Fatal(err)
	}
	checkTarget("custom", 4500)
	if err := b.applyQuality("720p", 0); err != nil {
		t.Fatal(err)
	}
	checkTarget("720p", 3000)

	b.observeVideo(run, start.Add(time.Second), "video/VP8", packet(960, 540, 1100))
	checkTarget("custom", 2500)
	if run.sourceWidth != 960 || run.sourceHeight != 540 {
		t.Fatalf("source resolution = %dx%d", run.sourceWidth, run.sourceHeight)
	}
	peak := run.sourceBitrateKbps
	if peak <= 0 {
		t.Fatal("source bitrate peak was never set")
	}
	b.observeVideo(run, start.Add(5*time.Second), "video/VP8", packet(960, 540, 50))
	if current := run.bitrate.kbps(start.Add(5 * time.Second)); current >= peak || run.sourceBitrateKbps != peak {
		t.Fatalf("current rate = %d, source peak = %d; want peak %d to survive the lower current rate",
			current, run.sourceBitrateKbps, peak)
	}

	oldRun := run
	run = newRun()
	b.qualityRun = run
	run.qualityTarget.Store(int32(b.TargetBitrateKbps))
	b.observeVideo(oldRun, start.Add(6*time.Second), "video/VP8", packet(1920, 1080, 1000))
	if oldRun.sourceWidth != 960 || oldRun.sourceHeight != 540 {
		t.Fatal("stale relay observation modified its source resolution")
	}
	b.observeVideo(run, start.Add(6*time.Second), "video/VP8", packet(854, 480, 12))
	checkTarget("custom", 1500)
	if run.sourceWidth != 854 || run.sourceHeight != 480 || run.sourceBitrateKbps != 0 {
		t.Fatalf("new source resolution = %dx%d, peak = %d", run.sourceWidth, run.sourceHeight, run.sourceBitrateKbps)
	}
}
