package gundb

import (
	"encoding/json"
	"strconv"
	"sync"
	"unsafe"
)

// fastIdxPool pools scratch field-name maps used only when fast-decoding
// nodes with more than wnodeMapThreshold fields.
var fastIdxPool = sync.Pool{New: func() any { return make(map[string]int, 64) }}

// fastReadFrameInto decodes well-formed ASCII GUN wire frames directly from
// data without jsontext.Decoder overhead. It returns ok=false on any syntax
// error, escape sequence, non-ASCII string, duplicate key, or unusual edge
// case so the caller falls back to the general jsontext decoder.
func fastReadFrameInto(dst []message, data []byte) ([]message, bool) {
	s := fastScanner{b: data}
	s.skipWS()
	if s.pos >= len(s.b) {
		return dst[:0], true
	}
	switch s.b[s.pos] {
	case '{':
		var msgs []message
		if cap(dst) >= 1 {
			msgs = dst[:1]
			msgs[0] = message{}
		} else {
			msgs = make([]message, 1)
		}
		if !s.readMessage(&msgs[0]) {
			return nil, false
		}
		s.skipWS()
		if s.pos != len(s.b) {
			return nil, false
		}
		return msgs, true
	case '[':
		s.pos++
		s.skipWS()
		if s.pos >= len(s.b) {
			return nil, false
		}
		if s.b[s.pos] == ']' {
			s.pos++
			s.skipWS()
			if s.pos != len(s.b) {
				return nil, false
			}
			return dst[:0], true
		}
		msgs := dst[:0]
		if cap(msgs) == 0 {
			est := len(s.b) / 48
			if est < 2 {
				est = 2
			} else if est > 64 {
				est = 64
			}
			msgs = make([]message, 0, est)
		}
		for {
			var m message
			if !s.readMessage(&m) {
				return nil, false
			}
			msgs = append(msgs, m)
			s.skipWS()
			if s.pos >= len(s.b) {
				return nil, false
			}
			if s.b[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if s.b[s.pos] == ']' {
				s.pos++
				s.skipWS()
				if s.pos != len(s.b) {
					return nil, false
				}
				return msgs, true
			}
			return nil, false
		}
	default:
		return nil, false
	}
}

type fastScanner struct {
	b   []byte
	pos int
}

func (s *fastScanner) skipWS() {
	b := s.b
	i := s.pos
	for i < len(b) {
		c := b[i]
		if c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			break
		}
		i++
	}
	s.pos = i
}

func (s *fastScanner) expectColon() bool {
	s.skipWS()
	if s.pos >= len(s.b) || s.b[s.pos] != ':' {
		return false
	}
	s.pos++
	s.skipWS()
	return s.pos < len(s.b)
}

// readPlainString scans a double-quoted ASCII string containing no backslash
// escapes or control characters and returns its interior slice.
func (s *fastScanner) readPlainString() ([]byte, bool) {
	b := s.b
	i := s.pos
	if i >= len(b) || b[i] != '"' {
		return nil, false
	}
	i++
	start := i
	for i < len(b) {
		c := b[i]
		if c == '"' {
			s.pos = i + 1
			return b[start:i], true
		}
		if c < 0x20 || c == '\\' || c >= 0x80 {
			return nil, false
		}
		i++
	}
	return nil, false
}

// readNumber parses a JSON number (integer or decimal, optional leading '-')
// without allocating. Exponents or unusual forms bail to the slow decoder.
func (s *fastScanner) readNumber() (float64, bool) {
	b := s.b
	i := s.pos
	if i >= len(b) {
		return 0, false
	}
	start := i
	neg := false
	if b[i] == '-' {
		neg = true
		i++
		if i >= len(b) {
			return 0, false
		}
	}
	c := b[i]
	if c == '0' {
		i++
		if i < len(b) {
			next := b[i]
			if next >= '0' && next <= '9' {
				return 0, false // leading zero is invalid JSON
			}
			if next == '.' || next == 'e' || next == 'E' {
				return s.readDecimalNumber(start, i)
			}
		}
		s.pos = i
		if neg {
			return -0.0, true
		}
		return 0, true
	}
	if c < '1' || c > '9' {
		return 0, false
	}
	var v uint64
	digits := 0
	for i < len(b) {
		d := b[i]
		if d < '0' || d > '9' {
			break
		}
		if digits < 15 {
			v = v*10 + uint64(d-'0')
		}
		digits++
		i++
	}
	if i < len(b) && (b[i] == '.' || b[i] == 'e' || b[i] == 'E') {
		return s.readDecimalNumber(start, i)
	}
	if digits > 15 {
		f, err := strconv.ParseFloat(unsafe.String(&b[start], i-start), 64)
		if err != nil {
			return 0, false
		}
		s.pos = i
		return f, true
	}
	s.pos = i
	if neg {
		return -float64(v), true
	}
	return float64(v), true
}

func (s *fastScanner) readDecimalNumber(start, i int) (float64, bool) {
	b := s.b
	if i >= len(b) || b[i] != '.' {
		return 0, false // bail on exponents
	}
	i++
	fracStart := i
	for i < len(b) && b[i] >= '0' && b[i] <= '9' {
		i++
	}
	if i == fracStart {
		return 0, false // trailing dot with no digits
	}
	if i < len(b) && (b[i] == 'e' || b[i] == 'E') {
		return 0, false
	}
	f, err := strconv.ParseFloat(unsafe.String(&b[start], i-start), 64)
	if err != nil {
		return 0, false
	}
	s.pos = i
	return f, true
}

// skipRaw skips any valid plain-ASCII JSON value (returning its slice).
func (s *fastScanner) skipRaw(depth int) ([]byte, bool) {
	if depth > 32 || s.pos >= len(s.b) {
		return nil, false
	}
	start := s.pos
	switch s.b[s.pos] {
	case '"':
		if _, ok := s.readPlainString(); !ok {
			return nil, false
		}
		return s.b[start:s.pos], true
	case '{':
		s.pos++
		s.skipWS()
		if s.pos < len(s.b) && s.b[s.pos] == '}' {
			s.pos++
			return s.b[start:s.pos], true
		}
		for {
			if _, ok := s.readPlainString(); !ok {
				return nil, false
			}
			if !s.expectColon() {
				return nil, false
			}
			if _, ok := s.skipRaw(depth + 1); !ok {
				return nil, false
			}
			s.skipWS()
			if s.pos >= len(s.b) {
				return nil, false
			}
			if s.b[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if s.b[s.pos] == '}' {
				s.pos++
				return s.b[start:s.pos], true
			}
			return nil, false
		}
	case '[':
		s.pos++
		s.skipWS()
		if s.pos < len(s.b) && s.b[s.pos] == ']' {
			s.pos++
			return s.b[start:s.pos], true
		}
		for {
			if _, ok := s.skipRaw(depth + 1); !ok {
				return nil, false
			}
			s.skipWS()
			if s.pos >= len(s.b) {
				return nil, false
			}
			if s.b[s.pos] == ',' {
				s.pos++
				s.skipWS()
				continue
			}
			if s.b[s.pos] == ']' {
				s.pos++
				return s.b[start:s.pos], true
			}
			return nil, false
		}
	case 't':
		if len(s.b)-s.pos >= 4 && string(s.b[s.pos:s.pos+4]) == "true" {
			s.pos += 4
			return s.b[start:s.pos], true
		}
		return nil, false
	case 'f':
		if len(s.b)-s.pos >= 5 && string(s.b[s.pos:s.pos+5]) == "false" {
			s.pos += 5
			return s.b[start:s.pos], true
		}
		return nil, false
	case 'n':
		if len(s.b)-s.pos >= 4 && string(s.b[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return s.b[start:s.pos], true
		}
		return nil, false
	default:
		if _, ok := s.readNumber(); !ok {
			return nil, false
		}
		return s.b[start:s.pos], true
	}
}

func (s *fastScanner) readMessage(m *message) bool {
	s.skipWS()
	if s.pos >= len(s.b) || s.b[s.pos] != '{' {
		return false
	}
	start := s.pos
	s.pos++
	s.skipWS()
	if s.pos < len(s.b) && s.b[s.pos] == '}' {
		s.pos++
		m.raw = s.b[start:s.pos]
		return true
	}
	for {
		key, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return false
		}
		switch string(key) {
		case "#":
			v, ok := s.readPlainString()
			if !ok {
				return false
			}
			m.ID = string(v)
		case "@":
			v, ok := s.readPlainString()
			if !ok {
				return false
			}
			m.Ack = string(v)
		case "dam":
			v, ok := s.readPlainString()
			if !ok {
				return false
			}
			switch string(v) {
			case "?":
				m.Dam = "?"
			case "!":
				m.Dam = "!"
			case "hi":
				m.Dam = "hi"
			default:
				m.Dam = string(v)
			}
		case "pid":
			v, ok := s.readPlainString()
			if !ok {
				return false
			}
			m.PID = string(v)
		case "><":
			v, ok := s.readPlainString()
			if !ok {
				return false
			}
			m.Sent = string(v)
		case "put":
			g, hasPut, ok := s.readWGraph()
			if !ok {
				return false
			}
			m.wput = g
			m.hasWPut = hasPut
		case "get":
			q, ok := s.readGet()
			if !ok {
				return false
			}
			m.Get = q
		case "ok":
			raw, ok := s.skipRaw(0)
			if !ok {
				return false
			}
			m.OK = json.RawMessage(raw)
		case "err":
			raw, ok := s.skipRaw(0)
			if !ok {
				return false
			}
			m.Err = json.RawMessage(raw)
		case "##":
			raw, ok := s.skipRaw(0)
			if !ok {
				return false
			}
			m.Hash = json.RawMessage(raw)
		case "%":
			raw, ok := s.skipRaw(0)
			if !ok {
				return false
			}
			m.More = json.RawMessage(raw)
		default:
			if _, ok := s.skipRaw(0); !ok {
				return false
			}
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			m.raw = s.b[start:s.pos]
			return true
		}
		return false
	}
}

func (s *fastScanner) readGet() (*getQuery, bool) {
	if s.pos >= len(s.b) || s.b[s.pos] != '{' {
		return nil, false
	}
	start := s.pos
	s.pos++
	s.skipWS()
	q := &getQuery{}
	if s.pos < len(s.b) && s.b[s.pos] == '}' {
		s.pos++
		q.raw = json.RawMessage(s.b[start:s.pos])
		return q, true
	}
	var seenSoul, seenKey bool
	for {
		key, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return nil, false
		}
		if len(key) == 1 && key[0] == '#' {
			if seenSoul {
				return nil, false
			}
			seenSoul = true
			v, ok := s.readPlainString()
			if !ok {
				return nil, false
			}
			q.Soul = string(v)
		} else if len(key) == 1 && key[0] == '.' {
			if seenKey {
				return nil, false
			}
			seenKey = true
			v, ok := s.readPlainString()
			if !ok {
				return nil, false
			}
			q.Key = string(v)
		} else {
			if _, ok := s.skipRaw(0); !ok {
				return nil, false
			}
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return nil, false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			q.raw = json.RawMessage(s.b[start:s.pos])
			return q, true
		}
		return nil, false
	}
}

func (s *fastScanner) readWGraph() (wgraph, bool, bool) {
	if s.pos >= len(s.b) {
		return nil, false, false
	}
	if s.b[s.pos] == 'n' {
		if len(s.b)-s.pos >= 4 && string(s.b[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return nil, false, true
		}
		return nil, false, false
	}
	if s.b[s.pos] != '{' {
		return nil, false, false
	}
	s.pos++
	s.skipWS()
	if s.pos < len(s.b) && s.b[s.pos] == '}' {
		s.pos++
		return nil, true, true
	}
	g := make(wgraph, 0, 1)
	for {
		rawKey, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return nil, false, false
		}
		// Reject duplicate souls on the fast path; slow path handles last-wins.
		for i := range g {
			if g[i].key == string(rawKey) {
				return nil, false, false
			}
		}
		key := string(rawKey)
		wn, ok := s.readWNode(key)
		if !ok {
			return nil, false, false
		}
		g = append(g, wn)
		s.skipWS()
		if s.pos >= len(s.b) {
			return nil, false, false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			return g, true, true
		}
		return nil, false, false
	}
}

func (s *fastScanner) readWNode(key string) (wnode, bool) {
	if s.pos >= len(s.b) || s.b[s.pos] != '{' {
		return wnode{}, false
	}
	s.pos++
	s.skipWS()
	// Fast path expects "_" metadata first.
	firstKey, ok := s.readPlainString()
	if !ok || len(firstKey) != 1 || firstKey[0] != '_' || !s.expectColon() {
		return wnode{}, false
	}
	soul, fields, idx, ok := s.readWMeta(key)
	if !ok || soul == "" {
		if idx != nil {
			putFastIdx(idx)
		}
		return wnode{}, false
	}
	if idx != nil {
		defer putFastIdx(idx)
	}
	s.skipWS()
	if s.pos >= len(s.b) {
		return wnode{}, false
	}
	if s.b[s.pos] == '}' {
		s.pos++
		if len(fields) != 0 {
			// States present without field values: let slow path compact.
			return wnode{}, false
		}
		return wnode{key: key, soul: soul}, true
	}
	if s.b[s.pos] != ',' {
		return wnode{}, false
	}
	s.pos++
	s.skipWS()

	valsRead := 0
	hint := 0
	for {
		rawKey, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return wnode{}, false
		}
		// Match against fields from ">" without allocating a second key string.
		fi := -1
		if hint < len(fields) && fields[hint].key == string(rawKey) {
			fi = hint
			hint++
		} else if idx != nil {
			if j, found := idx[string(rawKey)]; found {
				fi = j
			}
		} else {
			for j := range fields {
				if fields[j].key == string(rawKey) {
					fi = j
					break
				}
			}
		}
		if fi < 0 || fields[fi].val.kind != valNone {
			// Missing state, duplicate field, or repeated "_": slow path handles it.
			return wnode{}, false
		}
		v, ok := s.readWVal(fields[fi].key)
		if !ok {
			return wnode{}, false
		}
		fields[fi].val = v
		valsRead++
		s.skipWS()
		if s.pos >= len(s.b) {
			return wnode{}, false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			if valsRead != len(fields) {
				return wnode{}, false
			}
			return wnode{key: key, soul: soul, fields: fields}, true
		}
		return wnode{}, false
	}
}

func putFastIdx(m map[string]int) {
	if len(m) <= 4096 {
		clear(m)
		fastIdxPool.Put(m)
	}
}

func (s *fastScanner) readWMeta(nodeKey string) (soul string, fields []wfield, idx map[string]int, ok bool) {
	if s.pos >= len(s.b) || s.b[s.pos] != '{' {
		return "", nil, nil, false
	}
	s.pos++
	s.skipWS()
	if s.pos < len(s.b) && s.b[s.pos] == '}' {
		s.pos++
		return "", nil, nil, false
	}
	var seenStates bool
	for {
		key, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return "", nil, idx, false
		}
		if len(key) == 1 && key[0] == '#' {
			rawSoul, ok := s.readPlainString()
			if !ok {
				return "", nil, idx, false
			}
			if string(rawSoul) == nodeKey {
				soul = nodeKey
			} else {
				soul = string(rawSoul)
			}
		} else if len(key) == 1 && key[0] == '>' {
			if seenStates {
				return "", nil, idx, false
			}
			seenStates = true
			var sok bool
			fields, idx, sok = s.readWStates()
			if !sok {
				return "", nil, idx, false
			}
		} else {
			if _, ok := s.skipRaw(0); !ok {
				return "", nil, idx, false
			}
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return "", nil, idx, false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			return soul, fields, idx, true
		}
		return "", nil, idx, false
	}
}

func (s *fastScanner) readWStates() (fields []wfield, idx map[string]int, ok bool) {
	if s.pos >= len(s.b) || s.b[s.pos] != '{' {
		return nil, nil, false
	}
	s.pos++
	s.skipWS()
	if s.pos < len(s.b) && s.b[s.pos] == '}' {
		s.pos++
		return nil, nil, true
	}
	fields = make([]wfield, 0, 4)
	for {
		rawKey, ok := s.readPlainString()
		if !ok || !s.expectColon() {
			return nil, idx, false
		}
		f, ok := s.readNumber()
		if !ok {
			return nil, idx, false
		}
		if idx != nil {
			if _, dup := idx[string(rawKey)]; dup {
				return nil, idx, false
			}
			k := string(rawKey)
			idx[k] = len(fields)
			fields = append(fields, wfield{key: k, state: f})
		} else {
			for i := range fields {
				if fields[i].key == string(rawKey) {
					return nil, idx, false
				}
			}
			k := string(rawKey)
			fields = append(fields, wfield{key: k, state: f})
			if len(fields) > wnodeMapThreshold {
				idx = fastIdxPool.Get().(map[string]int)
				for i := range fields {
					idx[fields[i].key] = i
				}
			}
		}
		s.skipWS()
		if s.pos >= len(s.b) {
			return nil, idx, false
		}
		if s.b[s.pos] == ',' {
			s.pos++
			s.skipWS()
			continue
		}
		if s.b[s.pos] == '}' {
			s.pos++
			return fields, idx, true
		}
		return nil, idx, false
	}
}

func (s *fastScanner) readWVal(fieldKey string) (val, bool) {
	if s.pos >= len(s.b) {
		return val{}, false
	}
	switch s.b[s.pos] {
	case '"':
		raw, ok := s.readPlainString()
		if !ok {
			return val{}, false
		}
		if string(raw) == fieldKey {
			return val{kind: valString, str: fieldKey}, true
		}
		return val{kind: valString, str: string(raw)}, true
	case '{':
		// Link: {"#":"soul"}
		s.pos++
		s.skipWS()
		k, ok := s.readPlainString()
		if !ok || len(k) != 1 || k[0] != '#' || !s.expectColon() {
			return val{}, false
		}
		rawSoul, ok := s.readPlainString()
		if !ok || len(rawSoul) == 0 {
			return val{}, false
		}
		s.skipWS()
		if s.pos >= len(s.b) || s.b[s.pos] != '}' {
			return val{}, false
		}
		s.pos++
		if string(rawSoul) == fieldKey {
			return val{kind: valLink, str: fieldKey}, true
		}
		return val{kind: valLink, str: string(rawSoul)}, true
	case 't':
		if len(s.b)-s.pos >= 4 && string(s.b[s.pos:s.pos+4]) == "true" {
			s.pos += 4
			return val{kind: valTrue}, true
		}
		return val{}, false
	case 'f':
		if len(s.b)-s.pos >= 5 && string(s.b[s.pos:s.pos+5]) == "false" {
			s.pos += 5
			return val{kind: valFalse}, true
		}
		return val{}, false
	case 'n':
		if len(s.b)-s.pos >= 4 && string(s.b[s.pos:s.pos+4]) == "null" {
			s.pos += 4
			return val{kind: valNull}, true
		}
		return val{}, false
	default:
		f, ok := s.readNumber()
		if !ok {
			return val{}, false
		}
		return val{kind: valNumber, num: f}, true
	}
}
