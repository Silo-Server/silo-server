package intromarkers

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
)

// packedSuffix marks a stored payload that packPayload made smaller. It
// follows the name of the format the payload has once unpacked, so the row
// says how to read itself, and a binary that predates packing finds a format
// it does not know: it treats the row as a cache miss and never as points.
const packedSuffix = "+packed:v1"

// A packed payload is the CRC-32C of the unpacked payload, uint32
// little-endian, then a body by format:
//
//	chromaprint formats  point count uvarint, silence count uvarint,
//	                     per silence: start minus the previous end, end minus
//	                     start, uvarint each (modulo 2^32),
//	                     points, coded by encodePoints
//	credits-tail:v1      payload length uvarint, then the payload with its
//	                     frames turned into columns of differences, deflated
//
// Chromaprint points look random to a byte compressor: zstd saves nothing on
// them, and about 40% on the differences between neighbors. Their bits are
// predictable one at a time, though. A point holds sixteen 2-bit classifier
// values, and each barely changes from one eighth of a second to the next, so
// modeling every bit on its own recent past more than halves them.
const packedHeaderBytes = 4

var packedChecksum = crc32.MakeTable(crc32.Castagnoli)

var errPackedPayload = errors.New("packed payload is damaged")

// packArtifact returns artifact with its payload packed, when that is a
// format packing knows and the result is smaller.
func packArtifact(artifact mediaartifact.Artifact) mediaartifact.Artifact {
	if format, payload, ok := packPayload(artifact.PayloadFormat, artifact.Payload); ok {
		artifact.PayloadFormat, artifact.Payload = format, payload
	}
	return artifact
}

// unpackArtifact returns artifact as it was before packArtifact. A payload
// that cannot be unpacked keeps its packed format, which every reader treats
// as a cache miss.
func unpackArtifact(artifact mediaartifact.Artifact) mediaartifact.Artifact {
	format, packed := strings.CutSuffix(artifact.PayloadFormat, packedSuffix)
	if !packed {
		return artifact
	}
	if payload, err := unpackPayload(format, artifact.Payload); err == nil {
		artifact.PayloadFormat, artifact.Payload = format, payload
	}
	return artifact
}

// packPayload packs a payload stored as format. It reports false, and the
// payload is stored as it is, for a format it does not know, a payload that
// does not have its format's shape, and one that would not shrink. It unpacks
// every result to compare before returning it: a fingerprint takes a media
// read to get back.
func packPayload(format string, payload []byte) (string, []byte, bool) {
	packed := binary.LittleEndian.AppendUint32(nil, crc32.Checksum(payload, packedChecksum))
	var ok bool
	switch format {
	case ChromaprintFormat:
		if len(payload)%4 == 0 {
			packed, ok = packPoints(packed, payload, nil), true
		}
	case chromaprintSilenceFormat:
		if points, silences, valid := splitSilencePayload(payload); valid {
			packed, ok = packPoints(packed, points, silences), true
		}
	case creditsTailFormat:
		packed, ok = packTail(packed, payload)
	}
	if !ok || len(packed) >= len(payload) {
		return "", nil, false
	}
	if unpacked, err := unpackPayload(format, packed); err != nil || !bytes.Equal(unpacked, payload) {
		return "", nil, false
	}
	return format + packedSuffix, packed, true
}

func unpackPayload(format string, packed []byte) ([]byte, error) {
	if len(packed) < packedHeaderBytes {
		return nil, errPackedPayload
	}
	body := packed[packedHeaderBytes:]
	var payload []byte
	var err error
	switch format {
	case ChromaprintFormat, chromaprintSilenceFormat:
		payload, err = unpackPoints(body, format == chromaprintSilenceFormat)
	case creditsTailFormat:
		payload, err = unpackTail(body)
	default:
		return nil, fmt.Errorf("packed payload has unknown format %q", format)
	}
	if err != nil {
		return nil, err
	}
	if crc32.Checksum(payload, packedChecksum) != binary.LittleEndian.Uint32(packed) {
		return nil, errPackedPayload
	}
	return payload, nil
}

// splitSilencePayload splits a chromaprint+silence:v1 payload into the bytes
// of its points and of its silences, and reports whether it has that shape.
func splitSilencePayload(payload []byte) (points, silences []byte, ok bool) {
	if len(payload) < 8 {
		return nil, nil, false
	}
	pointBytes := 4 * uint64(binary.LittleEndian.Uint32(payload))
	silenceBytes := 8 * uint64(binary.LittleEndian.Uint32(payload[4:]))
	body := payload[8:]
	if uint64(len(body)) != pointBytes+silenceBytes {
		return nil, nil, false
	}
	return body[:pointBytes], body[pointBytes:], true
}

func packPoints(out, points, silences []byte) []byte {
	out = binary.AppendUvarint(out, uint64(len(points)/4))
	out = binary.AppendUvarint(out, uint64(len(silences)/8))
	var previous uint32
	for ; len(silences) > 0; silences = silences[8:] {
		start, end := binary.LittleEndian.Uint32(silences), binary.LittleEndian.Uint32(silences[4:])
		out = binary.AppendUvarint(out, uint64(start-previous))
		out = binary.AppendUvarint(out, uint64(end-start))
		previous = end
	}
	return encodePoints(out, points)
}

// maxPointsPerPackedByte bounds how many points one coded byte can hold. A
// perfectly predicted bit still costs 1/177 of a bit (bitModelFloor), so a
// byte holds at most 45 points. It keeps a damaged count from allocating.
const maxPointsPerPackedByte = 64

func unpackPoints(body []byte, withSilences bool) ([]byte, error) {
	points, body, err := cutUvarint(body)
	if err != nil {
		return nil, err
	}
	silences, body, err := cutUvarint(body)
	if err != nil {
		return nil, err
	}
	if points > maxPointsPerPackedByte*uint64(len(body)+1) || silences > uint64(len(body)) || !withSilences && silences > 0 {
		return nil, errPackedPayload
	}
	size := 4 * points
	if withSilences {
		size += 8 + 8*silences
	}
	silenceBytes := make([]byte, 0, 8*silences)
	var previous uint32
	for range silences {
		var gap, length uint64
		if gap, body, err = cutUvarint(body); err != nil {
			return nil, err
		}
		if length, body, err = cutUvarint(body); err != nil {
			return nil, err
		}
		start := previous + uint32(gap)   //nolint:gosec // Differences are modulo 2^32; the checksum covers the result.
		previous = start + uint32(length) //nolint:gosec // As above.
		silenceBytes = binary.LittleEndian.AppendUint32(silenceBytes, start)
		silenceBytes = binary.LittleEndian.AppendUint32(silenceBytes, previous)
	}
	payload := make([]byte, 0, size)
	if withSilences {
		payload = binary.LittleEndian.AppendUint32(payload, uint32(points))   //nolint:gosec // Bounded by the body's length.
		payload = binary.LittleEndian.AppendUint32(payload, uint32(silences)) //nolint:gosec // Bounded by the body's length.
	}
	return append(decodePoints(payload, body, points), silenceBytes...), nil
}

func cutUvarint(body []byte) (uint64, []byte, error) {
	value, n := binary.Uvarint(body)
	if n <= 0 {
		return 0, nil, errPackedPayload
	}
	return value, body[n:], nil
}

// pointHistory gives the bits of a Chromaprint point their contexts. Points
// are coded one bit at a time, lowest bit first. A bit's context is the same
// bit one and two points back, the other bit of its 2-bit classifier value one
// and two points back, and one more: for the upper bit of a value the lower
// bit just coded, for the lower bit its own value three points back.
type pointHistory struct {
	last, last2, last3 uint32
	sibling, sibling2  uint32 // last and last2 with each value's bits swapped.
}

const (
	pointContexts = 1 << 5
	pointModels   = 32 * pointContexts
)

// model is the index of bit's model, given the point's bits below it.
func (h *pointHistory) model(bit uint, below uint32) uint {
	extra := h.last3
	if bit&1 == 1 {
		extra = below << 1
	}
	context := h.last>>bit&1 | h.last2>>bit&1<<1 | h.sibling>>bit&1<<2 | h.sibling2>>bit&1<<3 | extra>>bit&1<<4
	return bit*pointContexts + uint(context)
}

func (h *pointHistory) push(point uint32) {
	h.last, h.last2, h.last3 = point, h.last, h.last2
	h.sibling, h.sibling2 = point>>1&0x55555555|point<<1&0xaaaaaaaa, h.sibling
}

// encodePoints appends points, 32-bit little-endian, coded.
func encodePoints(out, points []byte) []byte {
	encoder, models := newBitEncoder(out), newBitModels(pointModels)
	var history pointHistory
	for ; len(points) > 0; points = points[4:] {
		point := binary.LittleEndian.Uint32(points)
		for bit := range uint(32) {
			encoder.encode(&models[history.model(bit, point)], point>>bit&1)
		}
		history.push(point)
	}
	return encoder.finish()
}

// decodePoints appends the count points encodePoints coded into in. It is
// bitEncoder's inverse, with the interval in local variables: every load of a
// cached fingerprint runs it, and that takes a third off its time.
func decodePoints(out, in []byte, count uint64) []byte {
	models := newBitModels(pointModels)
	var history pointHistory
	low, high, code := uint32(0), uint32(1<<32-1), uint32(0)
	at := 0
	next := func() uint32 {
		if at >= len(in) {
			return 0
		}
		at++
		return uint32(in[at-1])
	}
	for range 4 {
		code = code<<8 | next()
	}
	for range count {
		var point uint32
		for bit := range uint(32) {
			model := &models[history.model(bit, point)%pointModels]
			mid := model.split(low, high)
			var value uint32
			if code <= mid {
				value = 1
			}
			one := -value
			high, low = mid&one|high&^one, low&one|(mid+1)&^one
			model.learn(value)
			point |= value << bit
			for (low^high)>>24 == 0 {
				low, high, code = low<<8, high<<8|0xff, code<<8|next()
			}
		}
		history.push(point)
		out = binary.LittleEndian.AppendUint32(out, point)
	}
	return out
}

// tailShape returns the frame count and frame size of a credits-tail:v1
// payload, and whether its length matches its header.
func tailShape(payload []byte) (frames, frameBytes int, ok bool) {
	if len(payload) < tailHeaderBytes || payload[0] != creditsTailVersion {
		return 0, 0, false
	}
	frameBytes = tailFrameBytes(int(payload[1]))
	count, silences := uint64(binary.LittleEndian.Uint32(payload[2:])), uint64(binary.LittleEndian.Uint32(payload[6:]))
	if uint64(len(payload)) != tailHeaderBytes+count*uint64(frameBytes)+silences*tailSilenceBytes { //nolint:gosec // Frame sizes are small and positive.
		return 0, 0, false
	}
	return int(count), frameBytes, true //nolint:gosec // At most the payload's length.
}

func packTail(out, payload []byte) ([]byte, bool) {
	frames, frameBytes, ok := tailShape(payload)
	if !ok {
		return nil, false
	}
	columns := bytes.Clone(payload)
	body := payload[tailHeaderBytes:]
	at := tailHeaderBytes
	for column := range frameBytes {
		var previous byte
		for frame := range frames {
			value := body[frame*frameBytes+column]
			columns[at] = value - previous
			previous = value
			at++
		}
	}
	buf := bytes.NewBuffer(binary.AppendUvarint(out, uint64(len(payload))))
	w, err := flate.NewWriter(buf, flate.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := w.Write(columns); err != nil {
		return nil, false
	}
	if err := w.Close(); err != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

// maxDeflateRatio is above the most deflate can expand its input.
const maxDeflateRatio = 1100

func unpackTail(body []byte) ([]byte, error) {
	size, body, err := cutUvarint(body)
	if err != nil {
		return nil, err
	}
	if size > maxDeflateRatio*uint64(len(body)) {
		return nil, errPackedPayload
	}
	columns := make([]byte, size)
	if _, err := io.ReadFull(flate.NewReader(bytes.NewReader(body)), columns); err != nil {
		return nil, fmt.Errorf("inflating credits tail: %w", err)
	}
	frames, frameBytes, ok := tailShape(columns)
	if !ok {
		return nil, errPackedPayload
	}
	payload := bytes.Clone(columns)
	frameData := payload[tailHeaderBytes:]
	at := tailHeaderBytes
	for column := range frameBytes {
		var previous byte
		for frame := range frames {
			previous += columns[at]
			frameData[frame*frameBytes+column] = previous
			at++
		}
	}
	return payload, nil
}
