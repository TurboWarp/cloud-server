package cloud

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxPayload            = 1024 * 1024
	MaxRooms              = 16384
	MaxClientsPerRoom     = 256
	MaxVariablesPerRoom   = 128
	MaxVariableNameLength = 1024
	MaxValueLength        = 100000
	MaxRoomIDLength       = 1000
	MinUsernameLength     = 1
	MaxUsernameLength     = 20
)

const (
	CloseError              = 4000
	CloseUsername           = 4002
	CloseOverloaded         = 4003
	CloseProjectUnavailable = 4004
	CloseSecurity           = 4005
	CloseIdentify           = 4006
)

var cloudPrefixes = [...]string{"☁ ", ":cloud: "}

func utf16Len(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++
			n++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			// A lone surrogate, stored as 3 bytes, is one UTF-16 unit.
			size = 3
		}
		i += size
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

func isValidRoomID(id string) bool {
	if id == "" {
		return false
	}
	// Cheap bounds first: every UTF-16 unit is 1 to 3 bytes of UTF-8.
	if len(id) < MaxRoomIDLength {
		return true
	}
	if len(id) >= MaxRoomIDLength*3 {
		return false
	}
	return utf16Len(id) < MaxRoomIDLength
}

func isValidVariableName(name string) bool {
	if len(name) > MaxVariableNameLength*3 {
		return false
	}
	if len(name) > MaxVariableNameLength && utf16Len(name) > MaxVariableNameLength {
		return false
	}
	for _, prefix := range cloudPrefixes {
		if name == prefix {
			return false
		}
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func isValidValueString(v []byte) bool {
	if len(v) > MaxValueLength {
		return false
	}
	if len(v) == 0 {
		return true
	}
	i := 0
	if v[0] == '-' {
		i = 1
	}
	seenDecimal, seenDigit := false, false
	for ; i < len(v); i++ {
		c := v[i]
		if c == '.' {
			if seenDecimal {
				return false
			}
			seenDecimal = true
		} else if c >= '0' && c <= '9' {
			seenDigit = true
		} else {
			return false
		}
	}
	return seenDigit
}

func isValidUsernameSyntax(name string) bool {
	if len(name) < MinUsernameLength || len(name) > MaxUsernameLength {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// f must be finite.
func appendJSNumber(dst []byte, f float64) []byte {
	if f == 0 {
		// Also covers -0, which JSON.stringify writes as 0.
		return append(dst, '0')
	}
	if f < 0 {
		dst = append(dst, '-')
		f = -f
	}
	var tmp [32]byte
	e := strconv.AppendFloat(tmp[:0], f, 'e', -1, 64)
	var digits [24]byte
	k := 0
	i := 0
	for ; i < len(e) && e[i] != 'e'; i++ {
		if e[i] != '.' {
			digits[k] = e[i]
			k++
		}
	}
	exp, _ := strconv.Atoi(string(e[i+1:]))
	n := exp + 1

	switch {
	case k <= n && n <= 21:
		dst = append(dst, digits[:k]...)
		for j := k; j < n; j++ {
			dst = append(dst, '0')
		}
	case 0 < n && n <= 21:
		dst = append(dst, digits[:n]...)
		dst = append(dst, '.')
		dst = append(dst, digits[n:k]...)
	case -6 < n && n <= 0:
		dst = append(dst, '0', '.')
		for j := n; j < 0; j++ {
			dst = append(dst, '0')
		}
		dst = append(dst, digits[:k]...)
	default:
		dst = append(dst, digits[0])
		if k > 1 {
			dst = append(dst, '.')
			dst = append(dst, digits[1:k]...)
		}
		dst = append(dst, 'e')
		x := n - 1
		if x < 0 {
			dst = append(dst, '-')
			x = -x
		} else {
			dst = append(dst, '+')
		}
		dst = strconv.AppendInt(dst, int64(x), 10)
	}
	return dst
}

const hexDigits = "0123456789abcdef"

// Must escape exactly what JavaScript's JSON.stringify escapes.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0xed && i+2 < len(s) && s[i+1] >= 0xa0 {
			// A lone surrogate stored as 3 bytes goes back out as an escape.
			dst = append(dst, s[start:i]...)
			unit := 0xd000 | uint(s[i+1]&0x3f)<<6 | uint(s[i+2]&0x3f)
			dst = append(dst, '\\', 'u', hexDigits[unit>>12], hexDigits[unit>>8&0xf], hexDigits[unit>>4&0xf], hexDigits[unit&0xf])
			i += 2
			start = i + 1
			continue
		}
		if c >= 0x20 && c != '"' && c != '\\' {
			continue
		}
		dst = append(dst, s[start:i]...)
		start = i + 1
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\b':
			dst = append(dst, '\\', 'b')
		case '\f':
			dst = append(dst, '\\', 'f')
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			dst = append(dst, '\\', 'u', '0', '0', hexDigits[c>>4], hexDigits[c&0xf])
		}
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}
