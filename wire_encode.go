package gundb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"ella.to/gundb/internal/js"
)

// appendWire appends m as one wire message: the JSON encoding/json would
// produce for it, but written straight into b with JS string escaping (no
// HTML escapes) and without re-parsing what each field's MarshalJSON wrote.
// Every message we send or relay goes through here.
//
// Souls and fields are written in map order, not sorted: nothing on the
// wire depends on their order (GUN.js doesn't sort either), and sorting
// was a large part of encoding a big node.
func (m *message) appendWire(b []byte) ([]byte, error) { return m.appendJSON(b, false) }

// appendJSON is appendWire, with souls and fields sorted if sorted is set,
// which makes the output exactly what encoding/json writes.
func (m *message) appendJSON(b []byte, sorted bool) ([]byte, error) {
	b = append(b, '{')
	str := func(k, v string) {
		if v != "" {
			b = appendKey(b, k)
			b = js.AppendQuote(b, v)
		}
	}
	raw := func(k string, v json.RawMessage) {
		if len(v) > 0 {
			b = appendKey(b, k)
			b = appendRaw(b, v)
		}
	}
	str("#", m.ID)
	str("@", m.Ack)
	if m.Put != nil {
		if len(m.Put) > 0 {
			b = appendKey(b, "put")
			var err error
			if b, err = m.Put.appendJSON(b, sorted); err != nil {
				return nil, err
			}
		}
	} else if len(m.wput) > 0 {
		b = appendKey(b, "put")
		var err error
		if b, err = m.wput.appendJSON(b, sorted); err != nil {
			return nil, err
		}
	}
	if m.Get != nil {
		b = appendKey(b, "get")
		b = m.Get.appendJSON(b)
	}
	raw("ok", m.OK)
	raw("err", m.Err)
	str("dam", m.Dam)
	str("pid", m.PID)
	raw("##", m.Hash)
	str("><", m.Sent)
	raw("%", m.More)
	return append(b, '}'), nil
}

// appendKey appends a comma unless k is the first key of the object, then
// the quoted key and a colon.
func appendKey(b []byte, k string) []byte {
	if b[len(b)-1] != '{' {
		b = append(b, ',')
	}
	return append(js.AppendQuote(b, k), ':')
}

// appendRaw appends JSON we hold verbatim, compacted the way encoding/json
// would. It came from a parsed message or from us, so it is valid.
func appendRaw(b []byte, raw json.RawMessage) []byte {
	if !bytes.ContainsAny(raw, " \t\r\n") {
		return append(b, raw...)
	}
	buf := bytes.NewBuffer(b)
	if err := json.Compact(buf, raw); err != nil {
		return append(b, raw...)
	}
	return buf.Bytes()
}

// appendJSON appends g as {soul: node, ...}, with souls sorted if sorted
// is set.
func (g graph) appendJSON(b []byte, sorted bool) ([]byte, error) {
	b = append(b, '{')
	if !sorted { // no key list to build: range over the map
		for soul, n := range g {
			if b[len(b)-1] != '{' {
				b = append(b, ',')
			}
			b = append(js.AppendQuote(b, soul), ':')
			if n == nil {
				b = append(b, "null"...)
				continue
			}
			var err error
			if b, err = n.appendJSON(b, false); err != nil {
				return nil, err
			}
		}
		return append(b, '}'), nil
	}
	for i, soul := range keysOf(g, sorted) {
		if i > 0 {
			b = append(b, ',')
		}
		b = append(js.AppendQuote(b, soul), ':')
		if g[soul] == nil {
			b = append(b, "null"...)
			continue
		}
		var err error
		if b, err = g[soul].appendJSON(b, sorted); err != nil {
			return nil, err
		}
	}
	return append(b, '}'), nil
}

// keysOf returns the keys of m, sorted if sorted is set.
func keysOf[V any](m map[string]V, sorted bool) []string {
	if sorted {
		return slices.Sorted(maps.Keys(m))
	}
	return slices.AppendSeq(make([]string, 0, len(m)), maps.Keys(m))
}

// appendJSON appends the GUN wire form of n, with fields sorted if sorted
// is set.
func (n *Node) appendJSON(b []byte, sorted bool) ([]byte, error) {
	if sorted {
		return n.appendKeysJSON(b, keysOf(n.Fields, true))
	}
	// Unsorted, the states and the values are each written in map order.
	// The two orders may differ, which means nothing to GUN, and no key
	// list is built.
	b = slices.Grow(b, 32+len(n.Soul)+len(n.Fields)*64)
	b = append(b, `{"_":{"#":`...)
	b = js.AppendQuote(b, n.Soul)
	b = append(b, `,">":{`...)
	first := true
	for k := range n.Fields {
		s, ok := n.States[k]
		if !ok {
			return nil, fmt.Errorf("gundb: node %q has no state for %q", n.Soul, k)
		}
		if !first {
			b = append(b, ',')
		}
		first = false
		b = append(js.AppendQuote(b, k), ':')
		b = js.AppendNumber(b, s)
	}
	b = append(b, "}}"...)
	for k, v := range n.Fields {
		b = append(js.AppendQuote(append(b, ','), k), ':')
		var err error
		if b, err = appendValue(b, v); err != nil {
			return nil, fmt.Errorf("gundb: node %q field %q: %w", n.Soul, k, err)
		}
	}
	return append(b, '}'), nil
}

// appendKeysJSON appends the GUN wire form of n with only the fields keys.
func (n *Node) appendKeysJSON(b []byte, keys []string) ([]byte, error) {
	b = slices.Grow(b, 32+len(n.Soul)+len(keys)*64)
	b = append(b, `{"_":{"#":`...)
	b = js.AppendQuote(b, n.Soul)
	b = append(b, `,">":{`...)
	for i, k := range keys {
		s, ok := n.States[k]
		if !ok {
			return nil, fmt.Errorf("gundb: node %q has no state for %q", n.Soul, k)
		}
		if i > 0 {
			b = append(b, ',')
		}
		b = append(js.AppendQuote(b, k), ':')
		b = js.AppendNumber(b, s)
	}
	b = append(b, "}}"...)
	for _, k := range keys {
		b = append(js.AppendQuote(append(b, ','), k), ':')
		var err error
		if b, err = appendValue(b, n.Fields[k]); err != nil {
			return nil, fmt.Errorf("gundb: node %q field %q: %w", n.Soul, k, err)
		}
	}
	return append(b, '}'), nil
}

// appendValue appends the JSON of one field value; see Value.
func appendValue(b []byte, v Value) ([]byte, error) {
	switch x := v.(type) {
	case Null:
		return append(b, "null"...), nil
	case Bool:
		if x {
			return append(b, "true"...), nil
		}
		return append(b, "false"...), nil
	case Number:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("gundb: %v is not a valid GUN number", f)
		}
		return js.AppendNumber(b, f), nil
	case String:
		return js.AppendQuote(b, string(x)), nil
	case Link:
		return append(js.AppendQuote(append(b, `{"#":`...), x.Soul), '}'), nil
	}
	return nil, errors.New("gundb: missing value")
}

// appendVal appends the JSON of one unboxed field value.
func appendVal(b []byte, v val) ([]byte, error) {
	switch v.kind {
	case valNull:
		return append(b, "null"...), nil
	case valTrue:
		return append(b, "true"...), nil
	case valFalse:
		return append(b, "false"...), nil
	case valNumber:
		if math.IsNaN(v.num) || math.IsInf(v.num, 0) {
			return nil, fmt.Errorf("gundb: %v is not a valid GUN number", v.num)
		}
		return js.AppendNumber(b, v.num), nil
	case valString:
		return js.AppendQuote(b, v.str), nil
	case valLink:
		return append(js.AppendQuote(append(b, `{"#":`...), v.str), '}'), nil
	}
	return nil, errors.New("gundb: missing value")
}
