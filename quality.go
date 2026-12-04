package main

import (
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"sync"
	"time"
)

type qualityPreset struct {
	label           string
	bitrateKbps     int
	minSourceHeight int
}

const (
	minBitrateKbps = 300
	maxBitrateKbps = 20000
)

var qualityPresets = map[string]qualityPreset{
	"original": {"原画（不限）", 0, 0},
	"1080p":    {"超清 1080p", 6000, 1080},
	"720p":     {"高清 720p", 3000, 720},
	"540p":     {"标清 540p", 1500, 540},
	"480p":     {"省流 480p", 800, 0},
	"custom":   {"自定义", 0, 0},
}

func maxBitrateForSource(_ int, height, observedSourceKbps int) int {
	base := 8000
	switch {
	case height >= 2160:
		base = 16000
	case height >= 1440:
		base = 10000
	case height >= 1080:
		base = 8000
	case height >= 720:
		base = 4500
	case height >= 540:
		base = 2500
	case height > 0:
		base = 1500
	}
	if observedSourceKbps >= maxBitrateKbps {
		return maxBitrateKbps
	}
	rounded := (max(base, observedSourceKbps) + 499) / 500 * 500
	return max(800, rounded)
}

func probeVideoResolution(mime string, payload []byte) (width, height int, ok bool) {
	switch {
	case strings.EqualFold(mime, "video/VP8"):
		return probeVP8Resolution(payload)
	case strings.EqualFold(mime, "video/H264"):
		return probeH264Resolution(payload)
	default:
		return 0, 0, false
	}
}

func probeVP8Resolution(payload []byte) (int, int, bool) {
	if len(payload) == 0 || payload[0]&0x17 != 0x10 {
		return 0, 0, false
	}
	offset := 1
	if payload[0]&0x80 != 0 {
		if len(payload) <= offset {
			return 0, 0, false
		}
		extension := payload[offset]
		offset++
		if extension&0x80 != 0 {
			if len(payload) <= offset {
				return 0, 0, false
			}
			if payload[offset]&0x80 != 0 {
				offset++
			}
			offset++
		}
		if extension&0x40 != 0 {
			offset++
		}
		if extension&0x30 != 0 {
			offset++
		}
	}
	if len(payload) < offset+10 {
		return 0, 0, false
	}
	frame := payload[offset:]
	if frame[0]&1 != 0 || frame[3] != 0x9d || frame[4] != 0x01 || frame[5] != 0x2a {
		return 0, 0, false
	}
	width := int(binary.LittleEndian.Uint16(frame[6:8]) & 0x3fff)
	height := int(binary.LittleEndian.Uint16(frame[8:10]) & 0x3fff)
	return width, height, width > 0 && height > 0
}

func probeH264Resolution(payload []byte) (int, int, bool) {
	if len(payload) == 0 || payload[0]&0x80 != 0 {
		return 0, 0, false
	}
	switch payload[0] & 0x1f {
	case 7:
		return parseH264SPS(payload[1:])
	case 24:
		var width, height int
		var found bool
		for rest := payload[1:]; len(rest) > 0; {
			if len(rest) < 2 {
				return 0, 0, false
			}
			size := int(binary.BigEndian.Uint16(rest))
			rest = rest[2:]
			if size == 0 || size > len(rest) {
				return 0, 0, false
			}
			if !found && rest[0]&0x9f == 7 {
				width, height, found = parseH264SPS(rest[1:size])
			}
			rest = rest[size:]
		}
		return width, height, found
	default:
		return 0, 0, false
	}
}

type spsBits struct {
	data []byte
	pos  int
	bad  bool
}

func (r *spsBits) read(count int) uint32 {
	if r.bad || len(r.data)*8-r.pos < count {
		r.bad = true
		return 0
	}
	var result uint32
	for range count {
		result = result<<1 | uint32((r.data[r.pos/8]>>(7-r.pos%8))&1)
		r.pos++
	}
	return result
}

func (r *spsBits) ue(maximum uint32) uint32 {
	zeros := 0
	for r.read(1) == 0 {
		if r.bad || zeros == 31 {
			r.bad = true
			return 0
		}
		zeros++
	}
	value := uint32(1)<<zeros - 1 + r.read(zeros)
	if value > maximum {
		r.bad = true
		return 0
	}
	return value
}

func (r *spsBits) se() int {
	value := r.ue(math.MaxInt32)
	if value&1 != 0 {
		return int(value/2) + 1
	}
	return -int(value / 2)
}

func (r *spsBits) scalingList(size int) {
	last, next := 8, 8
	for i := 0; i < size && !r.bad; i++ {
		if next != 0 {
			next = (last + r.se()) & 255
		}
		if next != 0 {
			last = next
		}
	}
}

func parseH264SPS(escaped []byte) (int, int, bool) {
	rbsp := make([]byte, 0, len(escaped))
	zeros := 0
	for i, b := range escaped {
		if zeros == 2 && b == 3 {
			if i+1 == len(escaped) || escaped[i+1] > 3 {
				return 0, 0, false
			}
			zeros = 0
			continue
		}
		rbsp = append(rbsp, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	r := spsBits{data: rbsp}
	profile := r.read(8)
	r.read(16) // Constraint flags and level.
	r.ue(31)   // SPS ID.
	chroma := uint32(1)
	switch profile {
	case 44, 83, 86, 100, 110, 118, 122, 128, 134, 135, 138, 139, 144, 244:
		chroma = r.ue(3)
		separateColourPlane := chroma == 3 && r.read(1) == 1
		r.ue(6) // Luma bit depth minus 8.
		r.ue(6) // Chroma bit depth minus 8.
		r.read(1)
		if r.read(1) == 1 {
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := 0; i < lists && !r.bad; i++ {
				if r.read(1) == 1 {
					size := 16
					if i >= 6 {
						size = 64
					}
					r.scalingList(size)
				}
			}
		}
		if separateColourPlane {
			chroma = 0
		}
	}
	r.ue(12) // log2_max_frame_num_minus4
	switch r.ue(2) {
	case 0:
		r.ue(12) // log2_max_pic_order_cnt_lsb_minus4
	case 1:
		r.read(1)
		r.se()
		r.se()
		for count := r.ue(255); count > 0 && !r.bad; count-- {
			r.se()
		}
	}
	r.ue(math.MaxInt32) // max_num_ref_frames
	r.read(1)           // gaps_in_frame_num_value_allowed_flag
	width := (int(r.ue(65535)) + 1) * 16
	height := (int(r.ue(65535)) + 1) * 16
	frameFactor := 2 - int(r.read(1))
	height *= frameFactor
	if frameFactor == 2 {
		r.read(1) // mb_adaptive_frame_field_flag
	}
	r.read(1) // direct_8x8_inference_flag
	if r.read(1) == 1 {
		cropX, cropY := 1, frameFactor
		if chroma == 1 || chroma == 2 {
			cropX = 2
		}
		if chroma == 1 {
			cropY *= 2
		}
		left, right := int(r.ue(1<<21)), int(r.ue(1<<21))
		top, bottom := int(r.ue(1<<21)), int(r.ue(1<<21))
		width -= (left + right) * cropX
		height -= (top + bottom) * cropY
	}
	r.read(1) // vui_parameters_present_flag. VUI is unnecessary for dimensions.
	if r.bad || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	return width, height, true
}

const bitrateWindow = 2 * time.Second

type bitrateSample struct {
	at    time.Time
	bytes uint64
}

// bitrateMeter keeps samples in timestamp order so reads and normal appends
// only visit samples at the edges of the interval. The rate always uses the
// full two-second denominator. time.Time preserves monotonic data from Now.
type bitrateMeter struct {
	mu      sync.Mutex
	samples []bitrateSample
	head    int
	bytes   uint64
}

func (m *bitrateMeter) add(now time.Time, bytes int) {
	if bytes <= 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	m.expire(now)
	if len(m.samples) == cap(m.samples) && m.head >= len(m.samples)-m.head {
		m.samples = m.samples[:copy(m.samples, m.samples[m.head:])]
		m.head = 0
	}
	sample := bitrateSample{at: now, bytes: uint64(bytes)}
	index := len(m.samples)
	if index > m.head && now.Before(m.samples[index-1].at) {
		offset, _ := slices.BinarySearchFunc(m.samples[m.head:], now, func(sample bitrateSample, at time.Time) int {
			return sample.at.Compare(at)
		})
		index = m.head + offset
	}
	m.samples = slices.Insert(m.samples, index, sample)
	m.bytes += sample.bytes
}

func (m *bitrateMeter) kbps(now time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.expire(now)
	bytes := m.bytes
	for i := len(m.samples) - 1; i >= m.head && m.samples[i].at.After(now); i-- {
		bytes -= m.samples[i].bytes
	}
	const bytesPerKbps = uint64(bitrateWindow/time.Second) * 1000 / 8
	return int(min(bytes/bytesPerKbps, math.MaxInt))
}

func (m *bitrateMeter) expire(now time.Time) {
	for m.head < len(m.samples) && now.Sub(m.samples[m.head].at) >= bitrateWindow {
		m.bytes -= m.samples[m.head].bytes
		m.head++
	}
	if m.head == len(m.samples) {
		m.samples = m.samples[:0]
		m.head = 0
	}
}
