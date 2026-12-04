package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func buildTestOggPage(serial uint32, seq uint32, headerType byte, granule uint64, packets ...[]byte) []byte {
	var segs []byte
	var body []byte
	for _, pkt := range packets {
		rem := len(pkt)
		for rem >= 255 {
			segs = append(segs, 255)
			rem -= 255
		}
		segs = append(segs, byte(rem))
		body = append(body, pkt...)
	}
	hdr := make([]byte, oggPageHeaderSize)
	copy(hdr[0:4], "OggS")
	hdr[4] = 0
	hdr[5] = headerType
	binary.LittleEndian.PutUint64(hdr[6:14], granule)
	binary.LittleEndian.PutUint32(hdr[14:18], serial)
	binary.LittleEndian.PutUint32(hdr[18:22], seq)
	hdr[26] = byte(len(segs))

	out := make([]byte, 0, len(hdr)+len(segs)+len(body))
	out = append(out, hdr...)
	out = append(out, segs...)
	out = append(out, body...)
	return out
}

func buildTestOpusHead(preSkip uint16) []byte {
	head := make([]byte, 19)
	copy(head[0:8], "OpusHead")
	head[8] = 1 // version
	head[9] = 1 // mono
	binary.LittleEndian.PutUint16(head[10:12], preSkip)
	binary.LittleEndian.PutUint32(head[12:16], 48000)
	return head
}

func buildTestOpusCode3VBRPacket(frameLens []int) []byte {
	var pkt []byte
	pkt = append(pkt, 0x7B) // TOC: code 3
	pkt = append(pkt, byte(0x80|len(frameLens)))
	for _, fl := range frameLens[:len(frameLens)-1] {
		if fl < 252 {
			pkt = append(pkt, byte(fl))
		} else {
			b0 := 252 + (fl-252)%4
			b1 := (fl - b0) / 4
			pkt = append(pkt, byte(b0), byte(b1))
		}
	}
	total := 0
	for _, fl := range frameLens {
		total += fl
	}
	pkt = append(pkt, make([]byte, total)...)
	return pkt
}

func buildSyntheticWhatsAppVoiceNote(packetCount int) []byte {
	const (
		serial  = 0x12345678
		preSkip = 312
	)
	var stream []byte
	stream = append(stream, buildTestOggPage(serial, 0, oggFlagBOS, 0, buildTestOpusHead(preSkip))...)
	stream = append(stream, buildTestOggPage(serial, 1, 0, 0, append([]byte("OpusTags"), make([]byte, 12)...))...)

	granule := uint64(preSkip)
	seq := uint32(2)
	const packetsPerPage = 4
	for base := 0; base < packetCount; base += packetsPerPage {
		end := min(packetCount, base+packetsPerPage)
		pkts := make([][]byte, 0, end-base)
		for p := base; p < end; p++ {
			// Alternate quiet pauses and loud speech bursts across the clip.
			frameLen := 10
			if (p/5)%2 == 0 {
				frameLen = 58
			} else if p%3 == 0 {
				frameLen = 32
			}
			pkts = append(pkts, buildTestOpusCode3VBRPacket([]int{
				frameLen, frameLen + 2, frameLen, frameLen + 1, frameLen - 1, frameLen,
			}))
			granule += 5760 // 120ms (6x20ms) at 48 kHz
		}
		var flags byte
		if end == packetCount {
			flags = 0x04 // EOS
		}
		stream = append(stream, buildTestOggPage(serial, seq, flags, granule, pkts...)...)
		seq++
	}
	return stream
}

func TestProbeOggOpusMetadataCode3VBR(t *testing.T) {
	// 590 x 120ms = 70.8s -> Ceil = 71s (matches real WhatsApp voice note shape)
	data := buildSyntheticWhatsAppVoiceNote(590)

	meta := probeOggOpusMetadata(data)
	if meta.seconds != 71 {
		t.Fatalf("seconds = %d, want 71", meta.seconds)
	}
	if len(meta.waveform) != voiceWaveformSamples {
		t.Fatalf("waveform length = %d, want %d", len(meta.waveform), voiceWaveformSamples)
	}
	minBar, maxBar := byte(voiceWaveformMax), byte(0)
	for _, b := range meta.waveform {
		if b > voiceWaveformMax {
			t.Fatalf("waveform sample %d exceeds %d", b, voiceWaveformMax)
		}
		if b < minBar {
			minBar = b
		}
		if b > maxBar {
			maxBar = b
		}
	}
	if minBar > 20 || maxBar < 90 {
		t.Fatalf("waveform range [%d, %d] looks flat: %v", minBar, maxBar, meta.waveform)
	}
}

func TestProbeOggOpusMetadataCodes012AndShort(t *testing.T) {
	const serial = 0xCAFEBABE
	var stream []byte
	stream = append(stream, buildTestOggPage(serial, 0, oggFlagBOS, 0, buildTestOpusHead(312))...)
	stream = append(stream, buildTestOggPage(serial, 1, 0, 0, []byte("OpusTags\x00\x00\x00\x00\x00\x00\x00\x00"))...)

	// Code 0 (single 12-byte frame), Code 1 (two equal 30-byte frames),
	// Code 2 (10-byte + 50-byte frames), Code 3 CBR (3 x 20-byte frames).
	pkt0 := append([]byte{0x78}, make([]byte, 12)...)
	pkt1 := append([]byte{0x79}, make([]byte, 60)...)
	pkt2 := append([]byte{0x7A, 10}, make([]byte, 60)...)
	pkt3CBR := append([]byte{0x7B, 0x03}, make([]byte, 60)...)
	stream = append(stream, buildTestOggPage(serial, 2, 0x04, 312+48000, pkt0, pkt1, pkt2, pkt3CBR)...)

	meta := probeOggOpusMetadata(stream)
	if meta.seconds != 1 {
		t.Fatalf("seconds = %d, want 1", meta.seconds)
	}
	if len(meta.waveform) != voiceWaveformSamples {
		t.Fatalf("waveform length = %d, want %d", len(meta.waveform), voiceWaveformSamples)
	}
	for i, b := range meta.waveform {
		if b == 0 {
			t.Fatalf("short clip left zero gap at bucket %d: %v", i, meta.waveform)
		}
	}
}

func TestProbeOggOpusMetadataMultiPagePacket(t *testing.T) {
	const serial = 0xAABBCCDD
	pkt := buildTestOpusCode3VBRPacket([]int{60, 60, 60, 60, 60, 60}) // >255 bytes
	part1, part2 := pkt[:255], pkt[255:]

	// Page 2 ends with a 255 lacing byte (packet continues on page 3).
	hdr2 := make([]byte, oggPageHeaderSize)
	copy(hdr2[0:4], "OggS")
	binary.LittleEndian.PutUint64(hdr2[6:14], oggNoGranule)
	binary.LittleEndian.PutUint32(hdr2[14:18], serial)
	binary.LittleEndian.PutUint32(hdr2[18:22], 2)
	hdr2[26] = 1
	page2 := append(append(hdr2, 255), part1...)

	// Page 3 continues the packet and finishes it.
	page3 := buildTestOggPage(serial, 3, oggFlagContinued|0x04, 312+96000, part2)

	var stream []byte
	stream = append(stream, buildTestOggPage(serial, 0, oggFlagBOS, 0, buildTestOpusHead(312))...)
	stream = append(stream, buildTestOggPage(serial, 1, 0, 0, []byte("OpusTags\x00\x00\x00\x00\x00\x00\x00\x00"))...)
	stream = append(stream, page2...)
	stream = append(stream, page3...)

	meta := probeOggOpusMetadata(stream)
	if meta.seconds != 2 {
		t.Fatalf("seconds = %d, want 2", meta.seconds)
	}
	if len(meta.waveform) != voiceWaveformSamples {
		t.Fatalf("waveform length = %d, want %d", len(meta.waveform), voiceWaveformSamples)
	}
}

func TestProbeOggOpusMetadataRejectsInvalid(t *testing.T) {
	for _, input := range [][]byte{
		nil,
		[]byte("not an ogg file"),
		[]byte("OggS\x00truncated"),
		buildTestOggPage(1, 0, oggFlagBOS, 0, []byte("vorbis-not-opus-head")),
	} {
		meta := probeOggOpusMetadata(input)
		if meta.seconds != 0 || meta.waveform != nil {
			t.Fatalf("expected empty metadata for invalid input %q, got %+v", input, meta)
		}
	}
}

func TestLoadVoiceNoteMetadataFallsBackWithoutFFmpeg(t *testing.T) {
	t.Setenv("PATH", "")

	data := buildSyntheticWhatsAppVoiceNote(50) // 6.0s
	path := filepath.Join(t.TempDir(), "voice.ogg")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	meta := loadVoiceNoteMetadata(context.Background(), path, data)
	if meta.seconds != 6 {
		t.Fatalf("seconds = %d, want 6", meta.seconds)
	}
	if len(meta.waveform) != voiceWaveformSamples {
		t.Fatalf("waveform length = %d, want %d", len(meta.waveform), voiceWaveformSamples)
	}
	if bytes.Equal(meta.waveform, make([]byte, voiceWaveformSamples)) {
		t.Fatalf("waveform is all zero")
	}
}

func TestProbeOggOpusMetadataRealFFmpegFixture(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	path := filepath.Join(t.TempDir(), "voice.ogg")
	err := exec.Command("ffmpeg",
		"-hide_banner",
		"-loglevel", "error",
		"-f", "lavfi",
		"-i", "sine=frequency=440:duration=1.7",
		"-c:a", "libopus",
		path,
	).Run()
	if err != nil {
		t.Skipf("ffmpeg could not generate Opus fixture: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	meta := probeOggOpusMetadata(data)
	if meta.seconds != 2 {
		t.Fatalf("seconds = %d, want 2", meta.seconds)
	}
	if len(meta.waveform) != voiceWaveformSamples {
		t.Fatalf("waveform length = %d, want %d", len(meta.waveform), voiceWaveformSamples)
	}
}

func BenchmarkProbeOggOpusMetadata(b *testing.B) {
	data := buildSyntheticWhatsAppVoiceNote(590)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		meta := probeOggOpusMetadata(data)
		if meta.seconds != 71 || len(meta.waveform) != voiceWaveformSamples {
			b.Fatalf("unexpected metadata: seconds=%d len=%d", meta.seconds, len(meta.waveform))
		}
	}
}
