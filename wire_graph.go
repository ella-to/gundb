package gundb

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
	"unsafe"

	"ella.to/gundb/internal/js"
)

// wgraph is a decoded wire "put" stored in flat contiguous slices with
// unboxed field values, avoiding per-node map allocations and Value
// interface boxing on the relay hot path.
type wgraph []wnode

type wnode struct {
	key     string   // the key under "put": {key: {...}}
	soul    string   // "_":{"#": soul}
	fields  []wfield // contiguous: key + unboxed val + HAM state
	nilNode bool     // true for {"put": {"x": null}}
}

type wfield struct {
	key   string
	val   val
	state float64
}

const wnodeMapThreshold = 24

// check rejects puts the reference would reject as an invalid graph.
func (g wgraph) check() error {
	for i := range g {
		n := &g[i]
		if n.nilNode {
			return fmt.Errorf("gundb: invalid graph: %q has no node", n.key)
		}
		if n.soul != n.key {
			return fmt.Errorf("gundb: invalid graph: %q soul not same", n.key)
		}
	}
	return nil
}

// toNode converts a flat wnode to the map-based *Node representation.
func (n *wnode) toNode() *Node {
	if n.nilNode {
		return nil
	}
	out := &Node{
		Soul:   n.soul,
		Fields: make(map[string]Value, len(n.fields)),
		States: make(map[string]float64, len(n.fields)),
	}
	for i := range n.fields {
		f := &n.fields[i]
		out.Fields[f.key] = f.val.toValue()
		out.States[f.key] = f.state
	}
	return out
}

// toGraph converts g to the map-based graph representation.
func (g wgraph) toGraph() graph {
	out := make(graph, len(g))
	for i := range g {
		n := &g[i]
		if n.nilNode {
			out[n.key] = nil
		} else {
			out[n.key] = n.toNode()
		}
	}
	return out
}

// hasPut reports whether m carries a "put" field (including an empty "put":{}).
func (m *message) hasPut() bool {
	return m.Put != nil || m.hasWPut
}

// putLen returns the number of nodes in m's put payload.
func (m *message) putLen() int {
	if m.Put != nil {
		return len(m.Put)
	}
	return len(m.wput)
}

// materializePut converts m.wput into m.Put (clearing wput) for callers
// and tests that inspect message.Put directly.
func (m *message) materializePut() graph {
	if m.Put == nil && m.hasWPut {
		m.Put = m.wput.toGraph()
		m.wput = nil
		m.hasWPut = false
	}
	return m.Put
}

// pooledDecoder holds reusable per-frame decode state so readFrame does not
// allocate a bytes.Buffer, a jsontext.Decoder, or scratch buffers per frame.
type pooledDecoder struct {
	dec     *jsontext.Decoder
	buf     bytes.Buffer
	scratch []byte
	idx     map[string]int
}

func (pd *pooledDecoder) resetIdx() {
	if pd.idx != nil {
		if len(pd.idx) > 4096 {
			pd.idx = nil
		} else {
			clear(pd.idx)
		}
	}
}

var decoders = sync.Pool{New: func() any {
	pd := &pooledDecoder{}
	pd.dec = jsontext.NewDecoder(&pd.buf)
	return pd
}}

// isPlainUnescaped reports whether b (the interior of a JSON string literal)
// needs no JSON unescaping or UTF-8 replacement.
func isPlainUnescaped(b []byte) bool {
	hasNonASCII := false
	for _, c := range b {
		if c == '\\' {
			return false
		}
		if c >= 0x80 {
			hasNonASCII = true
		}
	}
	return !hasNonASCII || utf8.Valid(b)
}

// readRawString reads a JSON string value from dec and returns its decoded
// UTF-8 bytes without allocating in the common unescaped case. The returned
// slice is valid until the next dec read or scratch reuse.
func readRawString(dec *jsontext.Decoder, scratch *[]byte) ([]byte, error) {
	raw, err := dec.ReadValue()
	if err != nil {
		return nil, err
	}
	if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
		return nil, errors.New("not a string")
	}
	inner := raw[1 : len(raw)-1]
	if isPlainUnescaped(inner) {
		return inner, nil
	}
	// dec.ReadValue already validated JSON syntax (with AllowInvalidUTF8),
	// so AppendUnquote decodes escapes and replaces invalid UTF-8 with U+FFFD.
	b, _ := jsontext.AppendUnquote((*scratch)[:0], raw)
	*scratch = b
	return b, nil
}

// parseJSONFloat parses a validated JSON number without allocating a string.
func parseJSONFloat(raw []byte) (float64, error) {
	if n := len(raw); n > 0 && n <= 15 && raw[0] >= '0' && raw[0] <= '9' {
		var v uint64
		allDigits := true
		for i := 0; i < n; i++ {
			c := raw[i]
			if c < '0' || c > '9' {
				allDigits = false
				break
			}
			v = v*10 + uint64(c-'0')
		}
		if allDigits {
			return float64(v), nil
		}
	}
	return strconv.ParseFloat(unsafe.String(unsafe.SliceData(raw), len(raw)), 64)
}

// readWGraph reads a put's {soul: node, ...}, or null, into a flat wgraph.
// present is true when the JSON value was an object (even empty {}), false
// for null.
func readWGraph(dec *jsontext.Decoder, pd *pooledDecoder) (wgraph, bool, error) {
	switch dec.PeekKind() {
	case 'n':
		_, err := dec.ReadToken()
		return nil, false, err
	case '{':
	default:
		if err := dec.SkipValue(); err != nil {
			return nil, false, err
		}
		return nil, false, errors.New("gundb: put is not an object")
	}
	if _, err := dec.ReadToken(); err != nil {
		return nil, false, err
	}
	if dec.PeekKind() == '}' {
		_, err := dec.ReadToken()
		return nil, true, err
	}
	g := make(wgraph, 0, 1)
	var soulIdx map[string]int
	for dec.PeekKind() != '}' {
		rawKey, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return nil, false, err
		}
		// Check for duplicate soul key (last wins, matching map/json.Unmarshal).
		dup := -1
		if soulIdx != nil {
			if i, ok := soulIdx[string(rawKey)]; ok {
				dup = i
			}
		} else {
			for i := range g {
				if g[i].key == string(rawKey) {
					dup = i
					break
				}
			}
		}
		var key string
		if dup >= 0 {
			key = g[dup].key
		} else {
			key = string(rawKey)
		}
		if dec.PeekKind() == 'n' {
			if _, err := dec.ReadToken(); err != nil {
				return nil, false, err
			}
			wn := wnode{key: key, nilNode: true}
			if dup >= 0 {
				g[dup] = wn
			} else {
				i := len(g)
				g = append(g, wn)
				if soulIdx != nil {
					soulIdx[key] = i
				} else if len(g) > wnodeMapThreshold {
					soulIdx = make(map[string]int, len(g)*2)
					for j := range g {
						soulIdx[g[j].key] = j
					}
				}
			}
			continue
		}
		wn, err := readWNode(dec, pd, key)
		if err != nil {
			return nil, false, err
		}
		if dup >= 0 {
			g[dup] = wn
		} else {
			i := len(g)
			g = append(g, wn)
			if soulIdx != nil {
				soulIdx[key] = i
			} else if len(g) > wnodeMapThreshold {
				soulIdx = make(map[string]int, len(g)*2)
				for j := range g {
					soulIdx[g[j].key] = j
				}
			}
		}
	}
	_, err := dec.ReadToken()
	return g, true, err
}

func findWField(fields []wfield, rawKey []byte, hint int, useIdx bool, idx map[string]int) int {
	if hint >= 0 && hint < len(fields) && fields[hint].key == string(rawKey) {
		return hint
	}
	if useIdx {
		if i, ok := idx[string(rawKey)]; ok {
			return i
		}
		return -1
	}
	for i := range fields {
		if fields[i].key == string(rawKey) {
			return i
		}
	}
	return -1
}

// readWNode parses one GUN node from dec straight into a flat wnode.
func readWNode(dec *jsontext.Decoder, pd *pooledDecoder, key string) (wnode, error) {
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return wnode{}, fmt.Errorf("gundb: node: not an object")
	}
	var (
		soul       string
		hasMeta    bool
		fields     []wfield
		valsRead   int
		statesRead int
		useIdx     bool
		hint       int
	)
	defer func() {
		if useIdx {
			pd.resetIdx()
		}
	}()

	addField := func(k string, v val, state float64) int {
		if fields == nil {
			fields = make([]wfield, 0, 4)
		}
		i := len(fields)
		fields = append(fields, wfield{key: k, val: v, state: state})
		if useIdx {
			pd.idx[k] = i
		} else if len(fields) > wnodeMapThreshold {
			if pd.idx == nil {
				pd.idx = make(map[string]int, 64)
			}
			for j := range fields {
				pd.idx[fields[j].key] = j
			}
			useIdx = true
		}
		return i
	}

	for dec.PeekKind() != '}' {
		rawKey, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return wnode{}, fmt.Errorf("gundb: node: %w", err)
		}
		if len(rawKey) == 1 && rawKey[0] == '_' {
			// A repeated "_" replaces the first completely.
			soul = ""
			if statesRead > 0 {
				for i := range fields {
					fields[i].state = math.NaN()
				}
				statesRead = 0
			}
			ok, err := readWMeta(dec, pd, key, &soul, &fields, &statesRead, &useIdx, addField)
			if err != nil {
				return wnode{}, fmt.Errorf("gundb: node: %w", err)
			}
			hasMeta = ok
			hint = 0
			continue
		}
		i := findWField(fields, rawKey, hint, useIdx, pd.idx)
		var fieldKey string
		if i >= 0 {
			fieldKey = fields[i].key
			hint = i + 1
		} else {
			fieldKey = string(rawKey)
		}
		v, err := readWVal(dec, pd, fieldKey)
		if err != nil {
			return wnode{}, fmt.Errorf("gundb: node field %q: %w", fieldKey, err)
		}
		if i >= 0 {
			if fields[i].val.kind == valNone {
				valsRead++
			}
			fields[i].val = v
		} else {
			addField(fieldKey, v, math.NaN())
			valsRead++
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return wnode{}, fmt.Errorf("gundb: node: %w", err)
	}
	if !hasMeta || soul == "" {
		return wnode{}, fmt.Errorf("gundb: node has no valid _ metadata")
	}
	if valsRead == len(fields) && statesRead == len(fields) {
		return wnode{key: key, soul: soul, fields: fields}, nil
	}
	// Compact out states without a field value and reject fields without a state.
	out := 0
	for i := range fields {
		f := fields[i]
		if f.val.kind == valNone {
			continue
		}
		if math.IsNaN(f.state) {
			return wnode{}, fmt.Errorf("gundb: node %q field %q has no state", soul, f.key)
		}
		fields[out] = f
		out++
	}
	return wnode{key: key, soul: soul, fields: fields[:out]}, nil
}

func readWMeta(
	dec *jsontext.Decoder,
	pd *pooledDecoder,
	nodeKey string,
	soul *string,
	fields *[]wfield,
	statesRead *int,
	useIdx *bool,
	addField func(k string, v val, state float64) int,
) (ok bool, err error) {
	if dec.PeekKind() != '{' {
		if err := dec.SkipValue(); err != nil {
			return false, err
		}
		return false, nil
	}
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	ok = true
	for dec.PeekKind() != '}' {
		rawKey, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return false, err
		}
		if len(rawKey) == 1 {
			switch rawKey[0] {
			case '#':
				switch dec.PeekKind() {
				case '"':
					rawSoul, err := readRawString(dec, &pd.scratch)
					if err != nil {
						return false, err
					}
					if string(rawSoul) == nodeKey {
						*soul = nodeKey
					} else {
						*soul = string(rawSoul)
					}
					continue
				case 'n': // null leaves it as it was
				default:
					ok = false
				}
			case '>':
				switch dec.PeekKind() {
				case '{':
					statesOK, err := readWStates(dec, pd, fields, statesRead, useIdx, addField)
					if err != nil {
						return false, err
					}
					ok = ok && statesOK
					continue
				case 'n':
					if *statesRead > 0 {
						fs := *fields
						for i := range fs {
							fs[i].state = math.NaN()
						}
						*statesRead = 0
					}
				default:
					ok = false
				}
			}
		}
		if err := dec.SkipValue(); err != nil {
			return false, err
		}
	}
	_, err = dec.ReadToken()
	return ok, err
}

func readWStates(
	dec *jsontext.Decoder,
	pd *pooledDecoder,
	fields *[]wfield,
	statesRead *int,
	useIdx *bool,
	addField func(k string, v val, state float64) int,
) (ok bool, err error) {
	if _, err := dec.ReadToken(); err != nil {
		return false, err
	}
	ok = true
	for dec.PeekKind() != '}' {
		rawKey, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return false, err
		}
		i := findWField(*fields, rawKey, -1, *useIdx, pd.idx)
		switch dec.PeekKind() {
		case '0':
			rawNum, err := dec.ReadValue()
			if err != nil {
				return false, err
			}
			f, err := parseJSONFloat(rawNum)
			if err != nil {
				ok = false // out of range, as json reports it
				continue
			}
			if i >= 0 {
				if math.IsNaN((*fields)[i].state) {
					*statesRead++
				}
				(*fields)[i].state = f
			} else {
				addField(string(rawKey), val{}, f)
				*statesRead++
			}
		case 'n':
			if _, err := dec.ReadToken(); err != nil {
				return false, err
			}
			if i >= 0 {
				if math.IsNaN((*fields)[i].state) {
					*statesRead++
				}
				(*fields)[i].state = 0 // json stores the zero value for null
			} else {
				addField(string(rawKey), val{}, 0)
				*statesRead++
			}
		default:
			ok = false
			if err := dec.SkipValue(); err != nil {
				return false, err
			}
		}
	}
	_, err = dec.ReadToken()
	return ok, err
}

func readWVal(dec *jsontext.Decoder, pd *pooledDecoder, fieldKey string) (val, error) {
	switch dec.PeekKind() {
	case 'n':
		if _, err := dec.ReadToken(); err != nil {
			return val{}, err
		}
		return val{kind: valNull}, nil
	case 't':
		if _, err := dec.ReadToken(); err != nil {
			return val{}, err
		}
		return val{kind: valTrue}, nil
	case 'f':
		if _, err := dec.ReadToken(); err != nil {
			return val{}, err
		}
		return val{kind: valFalse}, nil
	case '"':
		raw, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return val{}, err
		}
		return val{kind: valString, str: string(raw)}, nil
	case '0':
		raw, err := dec.ReadValue()
		if err != nil {
			return val{}, err
		}
		f, err := parseJSONFloat(raw)
		if err != nil {
			return val{}, fmt.Errorf("gundb: invalid number: %w", err)
		}
		return val{kind: valNumber, num: f}, nil
	case '{':
		return readWLink(dec, pd, fieldKey)
	}
	raw, err := dec.ReadValue()
	if err != nil {
		return val{}, err
	}
	v, err := decodeValue(raw)
	if err != nil {
		return val{}, err
	}
	return fromValue(v), nil
}

func readWLink(dec *jsontext.Decoder, pd *pooledDecoder, fieldKey string) (val, error) {
	if _, err := dec.ReadToken(); err != nil {
		return val{}, err
	}
	var soul string
	isSoul, other := false, false
	for dec.PeekKind() != '}' {
		rawKey, err := readRawString(dec, &pd.scratch)
		if err != nil {
			return val{}, err
		}
		if len(rawKey) == 1 && rawKey[0] == '#' {
			if dec.PeekKind() == '"' {
				rawSoul, err := readRawString(dec, &pd.scratch)
				if err != nil {
					return val{}, err
				}
				if string(rawSoul) == fieldKey {
					soul = fieldKey
				} else {
					soul = string(rawSoul)
				}
				isSoul = true // a repeated "#": the last one counts
				continue
			}
			soul, isSoul = "", false // the last "#" is not a string
		} else {
			other = true
		}
		if err := dec.SkipValue(); err != nil {
			return val{}, err
		}
	}
	if _, err := dec.ReadToken(); err != nil {
		return val{}, err
	}
	if other || !isSoul || soul == "" {
		return val{}, errors.New("gundb: object value is not a link")
	}
	return val{kind: valLink, str: soul}, nil
}

// childrenFirstWire orders the node indices of g so that a node comes after
// the nodes in g it links to.
func childrenFirstWire(g wgraph) []int {
	if len(g) <= 1 {
		if len(g) == 0 {
			return nil
		}
		return []int{0}
	}
	order := make([]int, 0, len(g))
	done := make([]bool, len(g))
	var byKey map[string]int
	if len(g) > wnodeMapThreshold {
		byKey = make(map[string]int, len(g))
		for i := range g {
			byKey[g[i].key] = i
		}
	}
	findNode := func(soul string) int {
		if byKey != nil {
			if i, ok := byKey[soul]; ok {
				return i
			}
			return -1
		}
		for i := range g {
			if g[i].key == soul {
				return i
			}
		}
		return -1
	}
	var visit func(i int)
	visit = func(i int) {
		if done[i] {
			return
		}
		done[i] = true
		n := &g[i]
		for j := range n.fields {
			if n.fields[j].val.kind == valLink {
				if ci := findNode(n.fields[j].val.str); ci >= 0 && !g[ci].nilNode {
					visit(ci)
				}
			}
		}
		order = append(order, i)
	}
	for i := range g {
		visit(i)
	}
	return order
}

// appendJSON appends g as {soul: node, ...}, with souls sorted if sorted is set.
func (g wgraph) appendJSON(b []byte, sorted bool) ([]byte, error) {
	b = append(b, '{')
	if !sorted || len(g) <= 1 {
		for i := range g {
			if i > 0 {
				b = append(b, ',')
			}
			n := &g[i]
			b = append(js.AppendQuote(b, n.key), ':')
			if n.nilNode {
				b = append(b, "null"...)
				continue
			}
			var err error
			if b, err = n.appendJSON(b, sorted); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	idx := make([]int, len(g))
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(a, b int) int { return strings.Compare(g[a].key, g[b].key) })
	for pos, i := range idx {
		if pos > 0 {
			b = append(b, ',')
		}
		n := &g[i]
		b = append(js.AppendQuote(b, n.key), ':')
		if n.nilNode {
			b = append(b, "null"...)
			continue
		}
		var err error
		if b, err = n.appendJSON(b, true); err != nil {
			return nil, err
		}
	}
	return append(b, '}'), nil
}

// appendJSON appends the GUN wire form of n, with fields sorted if sorted is set.
func (n *wnode) appendJSON(b []byte, sorted bool) ([]byte, error) {
	b = slices.Grow(b, 32+len(n.soul)+len(n.fields)*48)
	b = append(b, `{"_":{"#":`...)
	b = js.AppendQuote(b, n.soul)
	b = append(b, `,">":{`...)
	if !sorted || len(n.fields) <= 1 {
		for i := range n.fields {
			if i > 0 {
				b = append(b, ',')
			}
			f := &n.fields[i]
			b = append(js.AppendQuote(b, f.key), ':')
			b = js.AppendNumber(b, f.state)
		}
		b = append(b, "}}"...)
		for i := range n.fields {
			f := &n.fields[i]
			b = append(js.AppendQuote(append(b, ','), f.key), ':')
			var err error
			if b, err = appendVal(b, f.val); err != nil {
				return nil, fmt.Errorf("gundb: node %q field %q: %w", n.soul, f.key, err)
			}
		}
		return append(b, '}'), nil
	}
	idx := make([]int, len(n.fields))
	for i := range idx {
		idx[i] = i
	}
	slices.SortFunc(idx, func(a, b int) int { return strings.Compare(n.fields[a].key, n.fields[b].key) })
	for pos, i := range idx {
		if pos > 0 {
			b = append(b, ',')
		}
		f := &n.fields[i]
		b = append(js.AppendQuote(b, f.key), ':')
		b = js.AppendNumber(b, f.state)
	}
	b = append(b, "}}"...)
	for _, i := range idx {
		f := &n.fields[i]
		b = append(js.AppendQuote(append(b, ','), f.key), ':')
		var err error
		if b, err = appendVal(b, f.val); err != nil {
			return nil, fmt.Errorf("gundb: node %q field %q: %w", n.soul, f.key, err)
		}
	}
	return append(b, '}'), nil
}
