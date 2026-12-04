package main

import (
	"bytes"
	"encoding/binary"
	"math"
)

const (
	opusSampleRate    = 48000
	oggPageHeaderSize = 27
	oggMaxPageSize    = 65307 // RFC 3533: 27 + 255 + 255*255
	oggFlagContinued  = 0x01
	oggFlagBOS        = 0x02
	opusHeadMinSize   = 19
	oggNoGranule      = ^uint64(0)
)

// probeOggOpusMetadata extracts voice-note duration and a 64-bar waveform
// directly from an OGG/Opus byte stream in O(1) memory with zero-copy page
// parsing so scratch images without ffprobe or ffmpeg still send native
// WhatsApp voice notes.
func probeOggOpusMetadata(data []byte) voiceNoteMetadata {
	opusSerial, preSkip, afterBOS, ok := findOpusHead(data)
	if !ok {
		return voiceNoteMetadata{}
	}

	endGranule := findLastOggGranule(data, opusSerial)
	hasEndGranule := endGranule > uint64(preSkip)
	var totalGranule uint64
	if hasEndGranule {
		totalGranule = endGranule - uint64(preSkip)
	}

	var (
		foundOpusTags bool
		packetIndex   = 1
		maxGranule    uint64
		prevGranule   = uint64(preSkip)
		curPacket     []byte
		pageFramesBuf [256]int
		pageFrames    = pageFramesBuf[:0]
		bucketSum     [voiceWaveformSamples]float64
		bucketCount   [voiceWaveformSamples]int
		hasAudio      bool
	)

	pos := afterBOS
	for pos+oggPageHeaderSize <= len(data) {
		if !isOggPageMagic(data, pos) {
			break
		}
		headerType := data[pos+5]
		granule := binary.LittleEndian.Uint64(data[pos+6 : pos+14])
		serial := binary.LittleEndian.Uint32(data[pos+14 : pos+18])
		nSeg := int(data[pos+26])

		segEnd := pos + oggPageHeaderSize + nSeg
		if segEnd > len(data) {
			break
		}
		segs := data[pos+oggPageHeaderSize : segEnd]
		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		bodyEnd := segEnd + bodyLen
		if bodyEnd > len(data) {
			break
		}

		if serial != opusSerial {
			pos = bodyEnd
			continue
		}
		if headerType&oggFlagContinued == 0 && len(curPacket) > 0 {
			curPacket = curPacket[:0]
		}

		off := segEnd
		pktStart := off
		for _, s := range segs {
			n := int(s)
			off += n
			if s == 255 {
				continue
			}
			var pkt []byte
			if len(curPacket) > 0 {
				curPacket = append(curPacket, data[pktStart:off]...)
				pkt = curPacket
			} else {
				pkt = data[pktStart:off]
			}
			if packetIndex == 1 {
				if !bytes.HasPrefix(pkt, []byte("OpusTags")) {
					return voiceNoteMetadata{}
				}
				foundOpusTags = true
			} else if packetIndex >= 2 {
				hasAudio = true
				if hasEndGranule {
					pageFrames = appendOpusFrameSizes(pageFrames, pkt)
				}
			}
			packetIndex++
			curPacket = curPacket[:0]
			pktStart = off
		}
		// Only copy when a packet genuinely spans into the next page.
		if pktStart < off {
			curPacket = append(curPacket, data[pktStart:off]...)
		}

		if foundOpusTags && packetIndex > 2 && granule != oggNoGranule {
			if granule > maxGranule {
				maxGranule = granule
			}
			if hasEndGranule && len(pageFrames) > 0 {
				spanStart := prevGranule
				if spanStart < uint64(preSkip) {
					spanStart = uint64(preSkip)
				}
				spanEnd := granule
				if spanEnd < spanStart {
					spanEnd = spanStart
				}
				span := spanEnd - spanStart
				nf := uint64(len(pageFrames))
				for k, fsz := range pageFrames {
					g := spanStart + (span*uint64(2*k+1))/(2*nf)
					if g > endGranule {
						g = endGranule
					}
					b := int(((g - uint64(preSkip)) * voiceWaveformSamples) / totalGranule)
					if b >= voiceWaveformSamples {
						b = voiceWaveformSamples - 1
					}
					bucketSum[b] += float64(fsz)
					bucketCount[b]++
				}
				prevGranule = granule
				pageFrames = pageFrames[:0]
			}
		}
		pos = bodyEnd
	}

	if !foundOpusTags || !hasAudio {
		return voiceNoteMetadata{}
	}

	if endGranule > maxGranule {
		maxGranule = endGranule
	}
	var seconds uint32
	if maxGranule > uint64(preSkip) {
		dur := float64(maxGranule-uint64(preSkip)) / opusSampleRate
		seconds = uint32(math.Ceil(dur))
	}
	return voiceNoteMetadata{
		seconds:  seconds,
		waveform: finalizeOpusWaveform(&bucketSum, &bucketCount),
	}
}

func isOggPageMagic(data []byte, pos int) bool {
	return data[pos] == 'O' && data[pos+1] == 'g' && data[pos+2] == 'g' && data[pos+3] == 'S' && data[pos+4] == 0
}

func findOpusHead(data []byte) (serial uint32, preSkip uint16, nextPos int, ok bool) {
	pos := 0
	for pos+oggPageHeaderSize <= len(data) {
		if !isOggPageMagic(data, pos) {
			return 0, 0, 0, false
		}
		headerType := data[pos+5]
		if headerType&oggFlagBOS == 0 {
			return 0, 0, 0, false
		}
		pageSerial := binary.LittleEndian.Uint32(data[pos+14 : pos+18])
		nSeg := int(data[pos+26])
		segEnd := pos + oggPageHeaderSize + nSeg
		if segEnd > len(data) {
			return 0, 0, 0, false
		}
		segs := data[pos+oggPageHeaderSize : segEnd]
		bodyLen := 0
		for _, s := range segs {
			bodyLen += int(s)
		}
		bodyEnd := segEnd + bodyLen
		if bodyEnd > len(data) {
			return 0, 0, 0, false
		}

		// OpusHead is always the first packet on its BOS page (RFC 7845 §3).
		pktLen := 0
		complete := false
		for _, s := range segs {
			pktLen += int(s)
			if s < 255 {
				complete = true
				break
			}
		}
		if complete && pktLen >= opusHeadMinSize && bytes.Equal(data[segEnd:segEnd+8], []byte("OpusHead")) {
			return pageSerial, binary.LittleEndian.Uint16(data[segEnd+10 : segEnd+12]), bodyEnd, true
		}
		pos = bodyEnd
	}
	return 0, 0, 0, false
}

// findLastOggGranule locates the final valid granule position for opusSerial
// by scanning backward over the tail of the stream in O(1) bounded work.
func findLastOggGranule(data []byte, opusSerial uint32) uint64 {
	start := 0
	if len(data) > oggMaxPageSize*2 {
		start = len(data) - oggMaxPageSize*2
	}
	for pos := len(data) - oggPageHeaderSize; pos >= start; pos-- {
		if !isOggPageMagic(data, pos) {
			continue
		}
		if binary.LittleEndian.Uint32(data[pos+14:pos+18]) != opusSerial {
			continue
		}
		nSeg := int(data[pos+26])
		segEnd := pos + oggPageHeaderSize + nSeg
		if segEnd > len(data) {
			continue
		}
		bodyLen := 0
		for i := pos + oggPageHeaderSize; i < segEnd; i++ {
			bodyLen += int(data[i])
		}
		bodyEnd := segEnd + bodyLen
		if bodyEnd > len(data) {
			continue
		}
		// Reject false "OggS" matches inside compressed audio by requiring the
		// page to terminate cleanly at EOF or directly before another OggS header.
		if bodyEnd != len(data) && (bodyEnd+oggPageHeaderSize > len(data) || !isOggPageMagic(data, bodyEnd)) {
			continue
		}
		granule := binary.LittleEndian.Uint64(data[pos+6 : pos+14])
		if granule != oggNoGranule {
			return granule
		}
	}
	return 0
}

func appendOpusFrameSizes(dst []int, pkt []byte) []int {
	if len(pkt) == 0 {
		return dst
	}
	switch pkt[0] & 0x03 {
	case 0:
		return append(dst, len(pkt)-1)
	case 1:
		each := (len(pkt) - 1) / 2
		return append(dst, each, each)
	case 2:
		fl, idx, ok := readOpusFrameLen(pkt, 1)
		if !ok || idx+fl > len(pkt) {
			return append(dst, len(pkt)-1)
		}
		return append(dst, fl, len(pkt)-idx-fl)
	case 3:
		if len(pkt) < 2 {
			return append(dst, 0)
		}
		fc := pkt[1]
		vbr := fc&0x80 != 0
		hasPad := fc&0x40 != 0
		m := int(fc & 0x3F)
		if m == 0 {
			return dst
		}
		idx := 2
		padBytes := 0
		if hasPad {
			for idx < len(pkt) {
				v := int(pkt[idx])
				idx++
				if v == 255 {
					padBytes += 254
				} else {
					padBytes += v
					break
				}
			}
		}
		if !vbr {
			payload := len(pkt) - idx - padBytes
			if payload < 0 {
				return append(dst, len(pkt)-1)
			}
			each := payload / m
			for range m {
				dst = append(dst, each)
			}
			return dst
		}
		var lens [64]int
		sum := 0
		for i := range m - 1 {
			fl, next, ok := readOpusFrameLen(pkt, idx)
			if !ok {
				return append(dst, len(pkt)-1)
			}
			idx = next
			sum += fl
			lens[i] = fl
		}
		last := len(pkt) - idx - padBytes - sum
		if last < 0 {
			return append(dst, len(pkt)-1)
		}
		lens[m-1] = last
		return append(dst, lens[:m]...)
	}
	return dst
}

func readOpusFrameLen(pkt []byte, idx int) (int, int, bool) {
	if idx >= len(pkt) {
		return 0, idx, false
	}
	b0 := int(pkt[idx])
	idx++
	if b0 < 252 {
		return b0, idx, true
	}
	if idx >= len(pkt) {
		return 0, idx, false
	}
	b1 := int(pkt[idx])
	idx++
	return 4*b1 + b0, idx, true
}

func finalizeOpusWaveform(bucketSum *[voiceWaveformSamples]float64, bucketCount *[voiceWaveformSamples]int) []byte {
	var levels [voiceWaveformSamples]float64
	populated := 0
	for i := range voiceWaveformSamples {
		if bucketCount[i] > 0 {
			levels[i] = bucketSum[i] / float64(bucketCount[i])
			populated++
		}
	}
	if populated == 0 {
		return nil
	}
	// Short voice notes (<64 frames) leave sparse buckets; fill each gap from
	// its nearest populated neighbor so the bar stays continuous.
	if populated < voiceWaveformSamples {
		for i := range voiceWaveformSamples {
			if bucketCount[i] > 0 {
				continue
			}
			for dist := 1; dist < voiceWaveformSamples; dist++ {
				if i-dist >= 0 && bucketCount[i-dist] > 0 {
					levels[i] = levels[i-dist]
					break
				}
				if i+dist < voiceWaveformSamples && bucketCount[i+dist] > 0 {
					levels[i] = levels[i+dist]
					break
				}
			}
		}
	}

	minLevel := levels[0]
	maxLevel := levels[0]
	for i := 1; i < voiceWaveformSamples; i++ {
		if levels[i] < minLevel {
			minLevel = levels[i]
		}
		if levels[i] > maxLevel {
			maxLevel = levels[i]
		}
	}
	if maxLevel == 0 {
		return nil
	}

	waveform := make([]byte, voiceWaveformSamples)
	if maxLevel <= minLevel {
		for i := range waveform {
			waveform[i] = voiceWaveformMax / 2
		}
		return waveform
	}

	const floorBar = 8.0
	span := maxLevel - minLevel
	for i, lv := range levels {
		norm := (lv - minLevel) / span
		scaled := math.Round(floorBar + (voiceWaveformMax-floorBar)*math.Pow(norm, 1.15))
		if scaled < 0 {
			scaled = 0
		}
		if scaled > voiceWaveformMax {
			scaled = voiceWaveformMax
		}
		waveform[i] = byte(scaled)
	}
	return waveform
}
