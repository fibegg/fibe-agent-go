package terminal

import (
	"strings"
	"unicode/utf8"
)

// SplitValidUTF8 splits raw PTY output bytes into a valid UTF-8 chunk ready for a
// WebSocket TextMessage frame and any trailing 1..3 bytes of an incomplete multi-byte
// UTF-8 rune to hold until the next read.
//
// Fast path: when buf is already valid UTF-8, it returns (buf, nil) with zero allocations.
// When eof is true, any trailing incomplete or invalid bytes are flushed with U+FFFD replacement.
func SplitValidUTF8(buf []byte, eof bool) (flush []byte, carry []byte) {
	if len(buf) == 0 {
		return nil, nil
	}
	if utf8.Valid(buf) {
		return buf, nil
	}

	cut := len(buf)
	if !eof {
		cut = findTrailingIncompleteUTF8(buf)
	}

	head := buf[:cut]
	if cut < len(buf) {
		carry = buf[cut:]
	}

	if len(head) == 0 {
		return nil, carry
	}
	if utf8.Valid(head) {
		return head, carry
	}
	// Sanitize genuinely invalid embedded UTF-8 bytes so RFC 6455 text frames never trigger close 1007.
	return []byte(strings.ToValidUTF8(string(head), "\uFFFD")), carry
}

// findTrailingIncompleteUTF8 inspects up to the last 3 bytes of buf. If buf ends in
// a valid UTF-8 leading byte followed by fewer continuation bytes than required, it returns
// the index of that leading byte; otherwise it returns len(buf).
func findTrailingIncompleteUTF8(buf []byte) int {
	n := len(buf)
	maxScan := 3
	if n < maxScan {
		maxScan = n
	}

	for back := 1; back <= maxScan; back++ {
		idx := n - back
		b := buf[idx]
		if b < utf8.RuneSelf {
			// Plain ASCII byte; no incomplete multi-byte rune can span across it.
			return n
		}
		if b&0xC0 == 0x80 {
			// Continuation byte; keep scanning backward to find the lead byte.
			continue
		}

		// Lead byte candidate.
		var expected int
		switch {
		case b >= 0xC2 && b <= 0xDF:
			expected = 2
		case b >= 0xE0 && b <= 0xEF:
			expected = 3
		case b >= 0xF0 && b <= 0xF4:
			expected = 4
		default:
			// Overlong 0xC0/0xC1 or >U+10FFFF (0xF5..0xFF) can never form valid UTF-8.
			return n
		}

		// If we have fewer bytes than expected and all bytes after idx are continuation bytes
		// (already verified by the loop above), validate the first continuation byte if present
		// so illegal prefixes like E0 80 or F4 90 aren't held unnecessarily.
		if back < expected {
			if back >= 2 && !validFirstContinuation(b, buf[idx+1]) {
				return n
			}
			return idx
		}
		return n
	}
	return n
}

func validFirstContinuation(lead, next byte) bool {
	switch lead {
	case 0xE0:
		return next >= 0xA0 && next <= 0xBF
	case 0xED:
		return next >= 0x80 && next <= 0x9F
	case 0xF0:
		return next >= 0x90 && next <= 0xBF
	case 0xF4:
		return next >= 0x80 && next <= 0x8F
	default:
		return next >= 0x80 && next <= 0xBF
	}
}
