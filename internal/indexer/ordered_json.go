package indexer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Order-preserving JSON parsing and legacy-compatible rendering for the
// hive_posts_cache.json column.
//
// Legacy re-serializes a post's json_metadata as ujson.dumps(json.loads(
// <wire string>)): the user's on-chain key order is preserved (Python dicts
// keep insertion order), numbers are re-rendered by value (Python repr:
// "0.10" becomes "0.1", integral floats keep ".0"), and strings follow
// ujson's escaping rules ('/' escaped, non-ASCII as \uXXXX, &<> untouched).
// A Go map carries no order, so the wire string is parsed into an ordered
// tree (parseOrderedJSONObject) and rendered back by renderOrderedJSON.

// OrderedObject is a JSON object that remembers key insertion order.
type OrderedObject struct {
	Pairs []OrderedPair
}

// OrderedPair is one key/value entry of an OrderedObject.
type OrderedPair struct {
	Key string
	Val interface{}
}

// Get returns the value stored under key.
func (o *OrderedObject) Get(key string) (interface{}, bool) {
	for i := range o.Pairs {
		if o.Pairs[i].Key == key {
			return o.Pairs[i].Val, true
		}
	}
	return nil, false
}

// Set replaces the value of an existing key in place (keeping its
// position) or appends a new entry at the end.
func (o *OrderedObject) Set(key string, val interface{}) {
	for i := range o.Pairs {
		if o.Pairs[i].Key == key {
			o.Pairs[i].Val = val
			return
		}
	}
	o.Pairs = append(o.Pairs, OrderedPair{Key: key, Val: val})
}

// Remove deletes the entry under key if present (position of the other
// entries is preserved).
func (o *OrderedObject) Remove(key string) {
	for i := range o.Pairs {
		if o.Pairs[i].Key == key {
			o.Pairs = append(o.Pairs[:i], o.Pairs[i+1:]...)
			return
		}
	}
}

// ToMap converts the tree into a plain map for consumers that only read
// (tags/image extraction, API responses). Nested objects — including those
// inside arrays — are converted recursively; scalars are shared.
func (o *OrderedObject) ToMap() map[string]interface{} {
	m := make(map[string]interface{}, len(o.Pairs))
	for _, p := range o.Pairs {
		m[p.Key] = plainValue(p.Val)
	}
	return m
}

// plainValue converts ordered subtrees to plain Go JSON values so nothing
// leaks *OrderedObject into API responses.
func plainValue(v interface{}) interface{} {
	switch t := v.(type) {
	case *OrderedObject:
		return t.ToMap()
	case []interface{}:
		out := make([]interface{}, len(t))
		for i, e := range t {
			out[i] = plainValue(e)
		}
		return out
	default:
		return v
	}
}

// parseOrderedJSONObject parses a JSON document from raw and returns its
// top-level object as an ordered tree. It returns nil unless the document
// parses completely AND the top-level value is an object — mirroring
// legacy's json.loads + isinstance(dict) check, which collapses anything
// else to {}. Integer literals become int64 (Python int semantics); float
// literals become float64 (Python float semantics); integer literals that
// do not fit int64 keep their literal text (rendered verbatim).
func parseOrderedJSONObject(raw string) *OrderedObject {
	if raw == "" {
		return nil
	}
	raw = lenientControlEscapes(raw)
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	v, err := parseOrderedValue(dec)
	if err != nil {
		return nil
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil // trailing garbage — json.loads would reject it
	}
	obj, ok := v.(*OrderedObject)
	if !ok {
		return nil // top-level non-object — legacy stores {}
	}
	return obj
}

func parseOrderedValue(dec *json.Decoder) (interface{}, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			obj := &OrderedObject{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, ok := keyTok.(string)
				if !ok {
					return nil, fmt.Errorf("object key is %T, want string", keyTok)
				}
				val, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				// CPython dict semantics for duplicate keys: first
				// occurrence fixes the position, last value wins.
				obj.Set(key, val)
			}
			if _, err := dec.Token(); err != nil { // consume '}'
				return nil, err
			}
			return obj, nil
		case '[':
			arr := []interface{}{}
			for dec.More() {
				val, err := parseOrderedValue(dec)
				if err != nil {
					return nil, err
				}
				arr = append(arr, val)
			}
			if _, err := dec.Token(); err != nil { // consume ']'
				return nil, err
			}
			return arr, nil
		}
		return nil, fmt.Errorf("unexpected delimiter %v", t)
	case json.Number:
		return pyNumber(t), nil
	default: // string, bool, nil
		return tok, nil
	}
}

// pyNumber types a JSON number literal the way Python's json.loads does:
// no '.', 'e' or 'E' in the literal means int, otherwise float.
func pyNumber(n json.Number) interface{} {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		return n // out-of-int64 integer: render the literal verbatim
	}
	if f, err := n.Float64(); err == nil {
		return f
	}
	return n
}

// LegacyJSONBytes renders the json column bytes for the (already
// image-mutated) metadata tree; a nil tree is legacy's {} fallback.
func LegacyJSONBytes(md *OrderedObject) []byte {
	if md == nil {
		return []byte("{}")
	}
	return renderOrderedJSON(md)
}

// renderOrderedJSON renders v compact, in insertion order, with legacy
// string escaping and Python-style number rendering.
func renderOrderedJSON(v interface{}) []byte {
	switch t := v.(type) {
	case *OrderedObject:
		var buf bytes.Buffer
		buf.WriteByte('{')
		for i := range t.Pairs {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(legacyEscapeString(t.Pairs[i].Key))
			buf.WriteByte(':')
			buf.Write(renderOrderedJSON(t.Pairs[i].Val))
		}
		buf.WriteByte('}')
		return buf.Bytes()
	case []interface{}:
		var buf bytes.Buffer
		buf.WriteByte('[')
		for i := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(renderOrderedJSON(t[i]))
		}
		buf.WriteByte(']')
		return buf.Bytes()
	case string:
		return legacyEscapeString(t)
	case float64:
		b, _ := marshalJSONNoEscape(t)
		// Python renders integral floats with a trailing ".0"
		// (repr(100.0) == "100.0"); Go's encoder prints "100".
		if !bytes.ContainsAny(b, ".eE") {
			return append(b, '.', '0')
		}
		return b
	default: // int64, json.Number, bool, nil
		b, err := marshalJSONNoEscape(t)
		if err != nil {
			return []byte("null")
		}
		return b
	}
}

// lenientControlEscapes pre-processes a raw json_metadata string the way
// ujson's lenient parser accepts it: raw control characters (0x00-0x1F)
// inside string literals are valid ujson input and are re-escaped on output,
// while Go's encoding/json rejects the document outright. Only bytes inside
// strings are touched — raw \t/\n/\r between tokens are ordinary whitespace
// and must survive so pretty-printed documents still parse.
func lenientControlEscapes(raw string) string {
	inString, esc := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			continue
		}
		if esc {
			esc = false
			continue
		}
		switch c {
		case '\\':
			esc = true
		case '"':
			inString = false
		default:
			if c < 0x20 {
				return rewriteControlEscapes(raw)
			}
		}
	}
	return raw
}

// rewriteControlEscapes is lenientControlEscapes' slow path: it copies raw,
// replacing raw control characters inside string literals with their JSON
// escape forms (short forms for \b\t\n\f\r, lowercase \u00XX otherwise) so
// the strict decoder accepts the same documents ujson does.
func rewriteControlEscapes(raw string) string {
	var buf strings.Builder
	buf.Grow(len(raw) + 8)
	inString, esc := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if !inString {
			if c == '"' {
				inString = true
			}
			buf.WriteByte(c)
			continue
		}
		if esc {
			esc = false
			buf.WriteByte(c)
			continue
		}
		switch {
		case c == '\\':
			esc = true
			buf.WriteByte(c)
		case c == '"':
			inString = false
			buf.WriteByte(c)
		case c < 0x20:
			switch c {
			case '\b':
				buf.WriteString(`\b`)
			case '\t':
				buf.WriteString(`\t`)
			case '\n':
				buf.WriteString(`\n`)
			case '\f':
				buf.WriteString(`\f`)
			case '\r':
				buf.WriteString(`\r`)
			default:
				fmt.Fprintf(&buf, `\u%04x`, c)
			}
		default:
			buf.WriteByte(c)
		}
	}
	return buf.String()
}
