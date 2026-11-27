// Package js reproduces the JavaScript behaviour GUN's wire format depends
// on: JSON.stringify's number and string formatting, and string order.
package js

import (
	"cmp"
	"encoding/binary"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"
)

// Number renders f the way JSON.stringify does (ECMAScript
// Number::toString): fixed-point for 1e-6 <= |f| < 1e21, otherwise
// exponent form with no leading zeros ("1e-7", "1.5e+22").
func Number(f float64) string {
	if f == 0 {
		return "0"
	}
	if abs := math.Abs(f); abs < 1e-6 || abs >= 1e21 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		sign := exp[0]
		exp = strings.TrimLeft(exp[1:], "0")
		if exp == "" {
			exp = "0"
		}
		return mant + "e" + string(sign) + exp
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// AppendNumber appends Number(f) to dst.
func AppendNumber(dst []byte, f float64) []byte {
	if f == 0 {
		return append(dst, '0')
	}
	abs := math.Abs(f)
	if abs >= 1 && abs < (1<<53) {
		if i := int64(f); float64(i) == f {
			return strconv.AppendInt(dst, i, 10)
		}
	}
	if abs < 1e-6 || abs >= 1e21 {
		return append(dst, Number(f)...) // exponent form: rare
	}
	return strconv.AppendFloat(dst, f, 'f', -1, 64)
}

// Quote quotes s exactly like JSON.stringify: only ", \ and control
// characters are escaped. (encoding/json additionally escapes <, >, &,
// U+2028 and U+2029, which would break HAM's lexical tie-break.)
func Quote(s string) string {
	if plain(s) {
		return `"` + s + `"`
	}
	return string(AppendQuote(make([]byte, 0, len(s)+8), s))
}

// AppendQuote appends Quote(s) to dst.
func AppendQuote(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	if plain(s) {
		return append(append(dst, s...), '"')
	}
	for _, r := range s {
		switch r {
		case '"':
			dst = append(dst, `\"`...)
		case '\\':
			dst = append(dst, `\\`...)
		case '\b':
			dst = append(dst, `\b`...)
		case '\f':
			dst = append(dst, `\f`...)
		case '\n':
			dst = append(dst, `\n`...)
		case '\r':
			dst = append(dst, `\r`...)
		case '\t':
			dst = append(dst, `\t`...)
		default:
			if r < 0x20 {
				dst = append(dst, `\u00`...)
				dst = append(dst, hex[r>>4], hex[r&0xF])
			} else {
				dst = utf8.AppendRune(dst, r) // invalid UTF-8 becomes U+FFFD
			}
		}
	}
	return append(dst, '"')
}

// plain reports whether s is valid UTF-8 with nothing to escape, so it can
// be quoted as is. It checks eight bytes per step (SWAR): every string on
// the wire goes through it, which made the byte loop a tenth of a relay's
// CPU when answering reads.
func plain(s string) bool {
	if len(s) < 8 {
		return plainBytes(s)
	}
	const (
		lo = 0x0101010101010101
		hi = 0x8080808080808080
	)
	b := unsafe.Slice(unsafe.StringData(s), len(s))
	var high uint64 // every word ORed: its top bits say whether all is ASCII
	for i := 0; i < len(b); i += 8 {
		// The last word overlaps the one before it unless len(s) is a
		// multiple of 8: no byte loop for the tail.
		w := binary.LittleEndian.Uint64(b[min(i, len(b)-8):])
		// The top bit of a byte is set in ctl where the byte is below 0x20,
		// in quote where it is '"' and in back where it is '\\'. A borrow
		// can also set it in a byte above one that matched, never in a word
		// where no byte matched.
		ctl := (w - lo*0x20) &^ w
		q := w ^ (lo * '"')
		quote := (q - lo) &^ q
		bs := w ^ (lo * '\\')
		back := (bs - lo) &^ bs
		if (ctl|quote|back)&hi != 0 {
			return false
		}
		high |= w
	}
	return high&hi == 0 || utf8.ValidString(s)
}

// plainBytes is plain, one byte per step.
func plainBytes(s string) bool {
	ascii := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c == '"' || c == '\\' {
			return false
		}
		ascii = ascii && c < utf8.RuneSelf
	}
	return ascii || utf8.ValidString(s)
}

// Compare compares two strings the way JavaScript's < operator does: by
// UTF-16 code units rather than by UTF-8 bytes. The two orders differ for
// characters above U+FFFF versus U+E000..U+FFFF.
func Compare(a, b string) int {
	// Equal bytes are equal code units: skip the common prefix, backing up
	// to the start of the rune it ends in.
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	for i > 0 && i < len(a) && !utf8.RuneStart(a[i]) {
		i--
	}
	a, b = a[i:], b[i:]
	for len(a) > 0 && len(b) > 0 {
		ra, na := utf8.DecodeRuneInString(a)
		rb, nb := utf8.DecodeRuneInString(b)
		if ra != rb {
			if c := cmp.Compare(utf16Unit(ra, 0), utf16Unit(rb, 0)); c != 0 {
				return c
			}
			return cmp.Compare(utf16Unit(ra, 1), utf16Unit(rb, 1))
		}
		a, b = a[na:], b[nb:]
	}
	return cmp.Compare(len(a), len(b))
}

// utf16Unit returns the i-th (0 or 1) UTF-16 code unit of r.
func utf16Unit(r rune, i int) rune {
	if r < 0x10000 {
		return r
	}
	r -= 0x10000
	if i == 0 {
		return 0xD800 + (r >> 10)
	}
	return 0xDC00 + (r & 0x3FF)
}
