package uuidv7

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"sync"
	"time"
)

var (
	mu      sync.Mutex
	lastMS  uint64
	lastSeq uint16
)

// New generates a monotonic RFC 9562 UUIDv7 string using only the Go standard library.
// Monotonicity within the same millisecond ensures strict chronological ordering of
// DAG entries and stable X-ProxyStacks-Session-ID keys.
func New() string {
	var b [16]byte
	_, _ = rand.Read(b[:])

	mu.Lock()
	nowMS := uint64(time.Now().UnixMilli())
	if nowMS <= lastMS {
		nowMS = lastMS
		if lastSeq >= 0x0fff {
			lastMS++
			nowMS = lastMS
			lastSeq = 0
		} else {
			lastSeq++
		}
	} else {
		lastMS = nowMS
		lastSeq = binary.BigEndian.Uint16(b[6:8]) & 0x0fff
	}
	seq := lastSeq
	mu.Unlock()

	// 48-bit big-endian Unix epoch milliseconds
	b[0] = byte(nowMS >> 40)
	b[1] = byte(nowMS >> 32)
	b[2] = byte(nowMS >> 24)
	b[3] = byte(nowMS >> 16)
	b[4] = byte(nowMS >> 8)
	b[5] = byte(nowMS)

	// Version 7 (0111) + 12-bit monotonic sequence
	b[6] = 0x70 | byte((seq>>8)&0x0f)
	b[7] = byte(seq)

	// Variant RFC 4122 (10xx)
	b[8] = (b[8] & 0x3f) | 0x80

	var dst [36]byte
	hex.Encode(dst[0:8], b[0:4])
	dst[8] = '-'
	hex.Encode(dst[9:13], b[4:6])
	dst[13] = '-'
	hex.Encode(dst[14:18], b[6:8])
	dst[18] = '-'
	hex.Encode(dst[19:23], b[8:10])
	dst[23] = '-'
	hex.Encode(dst[24:36], b[10:16])
	return string(dst[:])
}
