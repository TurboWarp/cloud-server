package cloud

import (
	"bytes"
	"strconv"
	"unicode/utf8"
	"unsafe"
)

type valueKind uint8

const (
	kindAbsent valueKind = iota
	kindString
	kindNumber
	kindTrue
	kindFalse
	kindNull
	kindObject
	kindArray
)

type field struct {
	kind    valueKind
	escaped bool
	raw     []byte
}

// Fields alias the input buffer.
type message struct {
	method    field
	projectID field
	user      field
	name      field
	value     field
}

const maxJSONDepth = 64

type jsonParser struct {
	b []byte
	i int
}

func isJSONSpace(c byte) bool {
	return c == ' ' || c == '\n' || c == '\r' || c == '\t'
}

func (p *jsonParser) skipSpace() {
	for p.i < len(p.b) && isJSONSpace(p.b[p.i]) {
		p.i++
	}
}

// Must reject everything JavaScript's JSON.parse rejects.
func parseMessage(b []byte) (m message, ok bool) {
	p := jsonParser{b: b}
	p.skipSpace()
	if p.i >= len(b) || b[p.i] != '{' {
		return m, false
	}
	p.i++
	p.skipSpace()
	if p.i < len(b) && b[p.i] == '}' {
		p.i++
	} else {
		for {
			p.skipSpace()
			if p.i >= len(b) || b[p.i] != '"' {
				return m, false
			}
			key, ok := p.scanValue(0)
			if !ok {
				return m, false
			}
			p.skipSpace()
			if p.i >= len(b) || b[p.i] != ':' {
				return m, false
			}
			p.i++
			p.skipSpace()
			val, ok := p.scanValue(1)
			if !ok {
				return m, false
			}

			// Like JSON.parse, the last duplicate of a key wins.
			switch viewJSONString(key) {
			case "method":
				m.method = val
			case "project_id":
				m.projectID = val
			case "user":
				m.user = val
			case "name":
				m.name = val
			case "value":
				m.value = val
			}

			p.skipSpace()
			if p.i >= len(b) {
				return m, false
			}
			if b[p.i] == ',' {
				p.i++
				continue
			}
			if b[p.i] == '}' {
				p.i++
				break
			}
			return m, false
		}
	}
	p.skipSpace()
	if p.i != len(b) {
		return m, false
	}
	return m, true
}

func (p *jsonParser) scanValue(depth int) (f field, ok bool) {
	b := p.b
	start := p.i
	if start >= len(b) {
		return f, false
	}
	switch c := b[start]; {
	case c == '"':
		i := start + 1
		for {
			if i >= len(b) {
				return f, false
			}
			c := b[i]
			if c == '"' {
				i++
				break
			}
			if c < 0x20 {
				return f, false
			}
			if c != '\\' {
				i++
				continue
			}
			f.escaped = true
			if i+1 >= len(b) {
				return f, false
			}
			switch b[i+1] {
			case '"', '\\', '/', 'b', 'f', 'n', 'r', 't':
				i += 2
			case 'u':
				if i+6 > len(b) {
					return f, false
				}
				for _, h := range b[i+2 : i+6] {
					if !(h >= '0' && h <= '9' || h >= 'a' && h <= 'f' || h >= 'A' && h <= 'F') {
						return f, false
					}
				}
				i += 6
			default:
				return f, false
			}
		}
		p.i = i
		f.kind = kindString
		f.raw = b[start:i]
		return f, true

	case c == '-' || c >= '0' && c <= '9':
		i := start
		if b[i] == '-' {
			i++
		}
		if i >= len(b) {
			return f, false
		}
		if b[i] == '0' {
			i++
		} else if b[i] >= '1' && b[i] <= '9' {
			for i < len(b) && b[i] >= '0' && b[i] <= '9' {
				i++
			}
		} else {
			return f, false
		}
		if i < len(b) && b[i] == '.' {
			i++
			n := i
			for i < len(b) && b[i] >= '0' && b[i] <= '9' {
				i++
			}
			if i == n {
				return f, false
			}
		}
		if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
			i++
			if i < len(b) && (b[i] == '+' || b[i] == '-') {
				i++
			}
			n := i
			for i < len(b) && b[i] >= '0' && b[i] <= '9' {
				i++
			}
			if i == n {
				return f, false
			}
		}
		p.i = i
		f.kind = kindNumber
		f.raw = b[start:i]
		return f, true

	case c == 't':
		if !bytes.HasPrefix(b[start:], []byte("true")) {
			return f, false
		}
		p.i = start + 4
		f.kind = kindTrue
		f.raw = b[start:p.i]
		return f, true

	case c == 'f':
		if !bytes.HasPrefix(b[start:], []byte("false")) {
			return f, false
		}
		p.i = start + 5
		f.kind = kindFalse
		f.raw = b[start:p.i]
		return f, true

	case c == 'n':
		if !bytes.HasPrefix(b[start:], []byte("null")) {
			return f, false
		}
		p.i = start + 4
		f.kind = kindNull
		f.raw = b[start:p.i]
		return f, true

	case c == '{':
		if depth >= maxJSONDepth {
			return f, false
		}
		p.i++
		p.skipSpace()
		if p.i < len(b) && b[p.i] == '}' {
			p.i++
		} else {
			for {
				p.skipSpace()
				if p.i >= len(b) || b[p.i] != '"' {
					return f, false
				}
				if _, ok := p.scanValue(depth + 1); !ok {
					return f, false
				}
				p.skipSpace()
				if p.i >= len(b) || b[p.i] != ':' {
					return f, false
				}
				p.i++
				p.skipSpace()
				if _, ok := p.scanValue(depth + 1); !ok {
					return f, false
				}
				p.skipSpace()
				if p.i >= len(b) {
					return f, false
				}
				if b[p.i] == ',' {
					p.i++
					continue
				}
				if b[p.i] == '}' {
					p.i++
					break
				}
				return f, false
			}
		}
		f.kind = kindObject
		f.raw = b[start:p.i]
		return f, true

	case c == '[':
		if depth >= maxJSONDepth {
			return f, false
		}
		p.i++
		p.skipSpace()
		if p.i < len(b) && b[p.i] == ']' {
			p.i++
		} else {
			for {
				p.skipSpace()
				if _, ok := p.scanValue(depth + 1); !ok {
					return f, false
				}
				p.skipSpace()
				if p.i >= len(b) {
					return f, false
				}
				if b[p.i] == ',' {
					p.i++
					continue
				}
				if b[p.i] == ']' {
					p.i++
					break
				}
				return f, false
			}
		}
		f.kind = kindArray
		f.raw = b[start:p.i]
		return f, true
	}
	return f, false
}

// Lone surrogates, legal in JavaScript strings, are kept as their 3-byte
// WTF-8 form, which valid UTF-8 never contains, so they survive a round trip.
func decodeJSONString(f field) string {
	raw := f.raw[1 : len(f.raw)-1]
	if !f.escaped {
		return string(raw)
	}
	// Escapes are known to be well formed here.
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); {
		c := raw[i]
		if c != '\\' {
			out = append(out, c)
			i++
			continue
		}
		c = raw[i+1]
		i += 2
		switch c {
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'u':
			r := hex4(raw[i:])
			i += 4
			if r >= 0xd800 && r < 0xdc00 && i+6 <= len(raw) && raw[i] == '\\' && raw[i+1] == 'u' {
				if low := hex4(raw[i+2:]); low >= 0xdc00 && low < 0xe000 {
					r = 0x10000 + (r-0xd800)<<10 + (low - 0xdc00)
					i += 6
				}
			}
			if r >= 0xd800 && r < 0xe000 {
				out = append(out, 0xe0|byte(r>>12), 0x80|byte(r>>6)&0x3f, 0x80|byte(r)&0x3f)
			} else {
				out = utf8.AppendRune(out, r)
			}
		default:
			out = append(out, c)
		}
	}
	return string(out)
}

func hex4(b []byte) rune {
	var r rune
	for _, c := range b[:4] {
		r <<= 4
		switch {
		case c <= '9':
			r |= rune(c - '0')
		case c <= 'F':
			r |= rune(c - 'A' + 10)
		default:
			r |= rune(c - 'a' + 10)
		}
	}
	return r
}

// The result may alias the input and must not outlive it.
func viewJSONString(f field) string {
	if !f.escaped {
		inner := f.raw[1 : len(f.raw)-1]
		return unsafe.String(unsafe.SliceData(inner), len(inner))
	}
	return decodeJSONString(f)
}

func (f field) stringEquals(s string) bool {
	return f.kind == kindString && viewJSONString(f) == s
}

func roomIDFromField(f field) (string, bool) {
	switch f.kind {
	case kindString:
		return decodeJSONString(f), true
	case kindNumber:
		v, err := strconv.ParseFloat(string(f.raw), 64)
		if err != nil {
			return "", false
		}
		return string(appendJSNumber(nil, v)), true
	}
	return "", false
}

// The result may alias the input.
func valueJSON(scratch []byte, f field) ([]byte, bool) {
	switch f.kind {
	case kindString:
		if !f.escaped {
			if !isValidValueString(f.raw[1 : len(f.raw)-1]) {
				return nil, false
			}
			// Valid values need no escaping, so the literal is canonical.
			return f.raw, true
		}
		s := decodeJSONString(f)
		if !isValidValueString([]byte(s)) {
			return nil, false
		}
		scratch = append(scratch, '"')
		scratch = append(scratch, s...)
		return append(scratch, '"'), true
	case kindNumber:
		v, err := strconv.ParseFloat(unsafe.String(unsafe.SliceData(f.raw), len(f.raw)), 64)
		if err != nil {
			// Out of range: JavaScript would read it as Infinity.
			return nil, false
		}
		return appendJSNumber(scratch, v), true
	}
	return nil, false
}
