package gundb

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
)

// Value is a leaf value stored in a node field. It is a closed set that
// mirrors what GUN accepts on the wire:
//
//	null            -> Null   (also the tombstone for deleted fields)
//	true / false    -> Bool
//	123.45          -> Number
//	"hello"         -> String
//	{"#": "soul"}   -> Link   (a reference to another node)
//
// Most code never touches Value directly: Ref.Put and Ref.Once convert
// to and from ordinary Go types. Value matters when you implement a Store.
type Value interface{ isValue() }

// Null is the JSON null value. GUN uses null as the tombstone for deleted fields.
type Null struct{}

// Bool is a JSON boolean.
type Bool bool

// Number is a JSON number. GUN, like JavaScript, has a single float64 number type.
type Number float64

// String is a JSON string.
type String string

// Link is a reference to another node, written on the wire as {"#": "soul"}.
type Link struct{ Soul string }

func (Null) isValue()   {}
func (Bool) isValue()   {}
func (Number) isValue() {}
func (String) isValue() {}
func (Link) isValue()   {}

func (Null) MarshalJSON() ([]byte, error) { return []byte("null"), nil }

func (b Bool) MarshalJSON() ([]byte, error) {
	if b {
		return []byte("true"), nil
	}
	return []byte("false"), nil
}

func (n Number) MarshalJSON() ([]byte, error) {
	f := float64(n)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("gundb: %v is not a valid GUN number", f)
	}
	return []byte(jsonNumber(f)), nil
}

func (s String) MarshalJSON() ([]byte, error) { return []byte(jsQuote(string(s))), nil }

func (l Link) MarshalJSON() ([]byte, error) { return []byte(`{"#":` + jsQuote(l.Soul) + `}`), nil }

// valKind discriminates the unboxed value stored in val.
type valKind uint8

const (
	valNone valKind = iota
	valNull
	valFalse
	valTrue
	valNumber
	valString
	valLink
)

// val is a flat, unboxed GUN leaf value used on hot paths (wire decoding,
// in-memory storage, HAM merging, and wire encoding) to avoid interface
// boxing allocations and keep field data contiguous in memory.
type val struct {
	str  string  // valString text, or valLink soul
	num  float64 // valNumber value
	kind valKind
}

func fromValue(v Value) val {
	switch x := v.(type) {
	case Null:
		return val{kind: valNull}
	case Bool:
		if x {
			return val{kind: valTrue}
		}
		return val{kind: valFalse}
	case Number:
		return val{kind: valNumber, num: float64(x)}
	case String:
		return val{kind: valString, str: string(x)}
	case Link:
		return val{kind: valLink, str: x.Soul}
	}
	return val{}
}

func (v val) toValue() Value {
	switch v.kind {
	case valNull:
		return Null{}
	case valFalse:
		return Bool(false)
	case valTrue:
		return Bool(true)
	case valNumber:
		return Number(v.num)
	case valString:
		return String(v.str)
	case valLink:
		return Link{Soul: v.str}
	}
	return nil
}

func (a val) equal(b val) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case valNumber:
		return a.num == b.num
	case valString, valLink:
		return a.str == b.str
	}
	return true
}

func (v val) lexical() string {
	switch v.kind {
	case valNull:
		return "null"
	case valFalse:
		return "false"
	case valTrue:
		return "true"
	case valNumber:
		return jsonNumber(v.num)
	case valString:
		return jsQuote(v.str)
	case valLink:
		return `{"#":` + jsQuote(v.str) + `}`
	}
	return ""
}

func (v val) isDeleted() bool {
	return v.kind == valNull || (v.kind == valString && len(v.str) >= len(signedNull) && v.str[:len(signedNull)] == signedNull)
}

func (v val) isLive() bool {
	return v.kind != valNone && !v.isDeleted()
}

// lexical returns JSON.stringify(v), the string HAM compares to break ties
// between two writes that carry the same state. nil (an absent value)
// stringifies to "" just like undefined does in the reference.
func lexical(v Value) string {
	switch x := v.(type) {
	case Null:
		return "null"
	case Bool:
		return strconv.FormatBool(bool(x))
	case Number:
		return jsonNumber(float64(x))
	case String:
		return jsQuote(string(x))
	case Link:
		return `{"#":` + jsQuote(x.Soul) + `}`
	}
	return ""
}

// decodeValue parses one JSON value into the matching Value variant. Objects
// are only valid when they are a link: exactly one key "#" holding a string.
func decodeValue(raw json.RawMessage) (Value, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("gundb: empty value")
	}
	switch raw[0] {
	case 'n':
		if string(raw) != "null" {
			return nil, fmt.Errorf("gundb: invalid value %s", raw)
		}
		return Null{}, nil
	case 't', 'f':
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, fmt.Errorf("gundb: invalid value %s", raw)
		}
		return Bool(b), nil
	case '"':
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("gundb: invalid string: %w", err)
		}
		return String(s), nil
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return nil, fmt.Errorf("gundb: invalid object: %w", err)
		}
		var soul string
		if len(obj) != 1 || json.Unmarshal(obj["#"], &soul) != nil || soul == "" {
			return nil, fmt.Errorf("gundb: object value is not a link: %s", raw)
		}
		return Link{Soul: soul}, nil
	case '[':
		return nil, errors.New("gundb: arrays are not valid GUN values")
	default:
		var f float64
		if err := json.Unmarshal(raw, &f); err != nil {
			return nil, fmt.Errorf("gundb: invalid number: %w", err)
		}
		return Number(f), nil
	}
}
