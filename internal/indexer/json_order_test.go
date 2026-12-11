package indexer

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// Golden fixtures (testdata/json_golden_<pid>.json and the
// json_golden.ndjson bulk sample) are real hive_posts_cache.json values
// exported from the legacy Python reference database: legacy stores
// ujson.dumps(json.loads(<chain string>)) — on-chain key order, compact,
// '/'-escaped, non-ASCII as \uXXXX, Python number rendering. Parsing a
// fixture and re-rendering must reproduce the exact bytes (round-trip).
func TestLegacyJSONBytesGolden(t *testing.T) {
	singles, err := filepath.Glob(filepath.Join("testdata", "json_golden_3*.json"))
	if err != nil || len(singles) == 0 {
		t.Fatalf("glob fixtures: %v (%d)", err, len(singles))
	}
	for _, fx := range singles {
		raw, err := os.ReadFile(fx)
		if err != nil {
			t.Fatalf("read %s: %v", fx, err)
		}
		want := bytes.TrimSpace(raw)
		got := LegacyJSONBytes(parseOrderedJSONObject(string(want)))
		if !bytes.Equal(got, want) {
			t.Errorf("%s: byte mismatch\n got: %.200s\nwant: %.200s", fx, got, want)
		}
	}
}

func TestLegacyJSONBytesBulk(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "json_golden.ndjson"))
	if err != nil {
		t.Skipf("bulk fixture not present: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) == 0 {
		t.Fatal("bulk fixture empty")
	}
	for i, want := range lines {
		got := LegacyJSONBytes(parseOrderedJSONObject(string(bytes.TrimSpace(want))))
		if !bytes.Equal(got, bytes.TrimSpace(want)) {
			t.Errorf("line %d byte mismatch\n got: %.200s\nwant: %.200s", i, got, want)
		}
	}
	t.Logf("verified %d samples byte-identical", len(lines))
}

func TestLegacyJSONNumberForms(t *testing.T) {
	cases := map[string]string{
		`{"a":1e2,"b":100,"c":1.50,"d":3}`: `{"a":100.0,"b":100,"c":1.5,"d":3}`,
		`{"x":0.1,"y":120000036}`:          `{"x":0.1,"y":120000036}`,
	}
	for in, want := range cases {
		got := LegacyJSONBytes(parseOrderedJSONObject(in))
		if string(got) != want {
			t.Errorf("numbers: %s\n got: %s\nwant: %s", in, got, want)
		}
	}
}

func TestLegacyJSONNonObjectAndGarbage(t *testing.T) {
	for _, in := range []string{"", "[1,2]", `"str"`, "not json", `{"a":1} trailing`, "{unclosed"} {
		if md := parseOrderedJSONObject(in); md != nil {
			t.Errorf("input %q: expected nil tree, got %s", in, LegacyJSONBytes(md))
		}
		if got := string(LegacyJSONBytes(parseOrderedJSONObject(in))); got != "{}" {
			t.Errorf("input %q: expected {}, got %s", in, got)
		}
	}
}

func TestLegacyJSONDuplicateKeys(t *testing.T) {
	// CPython dict semantics: first occurrence fixes position, last wins.
	got := string(LegacyJSONBytes(parseOrderedJSONObject(`{"b":1,"a":2,"b":3}`)))
	if want := `{"b":3,"a":2}`; got != want {
		t.Errorf("duplicate keys\n got: %s\nwant: %s", got, want)
	}
}

// ujson's string escaping, probed against ujson 4.3.0 (the legacy image):
// \b\f\n\r\t as short escapes, other control chars as lowercase \u00XX,
// '/' escaped, non-ASCII as \uXXXX / surrogate pairs, &<> untouched, and
// raw control characters inside string literals accepted on input.
func TestLegacyJSONEscapeForms(t *testing.T) {
	cases := []struct{ in, want string }{
		// escaped input forms are re-rendered the ujson way
		{`{"a":"\u0008\f\n"}`, `{"a":"\b\f\n"}`},
		// raw control characters: lenient input, escaped output
		{"{\"a\":\"x\x01\by\"}", `{"a":"x\u0001\by"}`},
		{"{\"a\":\"line1\nline2\"}", `{"a":"line1\nline2"}`},
		// literal backslash text must never be mangled (a real backslash
		// renders as \\ and the following slash still as \/)
		{`{"a":"\\u0008"}`, `{"a":"\\u0008"}`},
		{`{"a":"\\/"}`, `{"a":"\\\/"}`},
		// non-ASCII: lowercase \uXXXX, surrogate pairs above the BMP
		{`{"a":"中文👍<&>"}`, `{"a":"\u4e2d\u6587\ud83d\udc4d<&>"}`},
		// forward slash escaping
		{`{"a":"x/y"}`, `{"a":"x\/y"}`},
		// raw whitespace between tokens is not touched by the lenient scan
		{"{\n\t\"a\" : 1\n}", `{"a":1}`},
	}
	for _, c := range cases {
		got := string(LegacyJSONBytes(parseOrderedJSONObject(c.in)))
		if got != c.want {
			t.Errorf("escape forms\n in:  %q\n got: %s\nwant: %s", c.in, got, c.want)
		}
	}
}

// raw control chars outside strings stay invalid for both parsers.
func TestLegacyJSONRawControlOutsideStringRejected(t *testing.T) {
	if md := parseOrderedJSONObject("{\"a\":1\x01}"); md != nil {
		t.Errorf("expected nil tree for raw control outside string, got %s", LegacyJSONBytes(md))
	}
}

// MarshalLegacyPost (raw_json) shares legacyEscapeString; its string fields
// must render \b/\f short escapes too.
func TestMarshalLegacyPostControlEscapes(t *testing.T) {
	post := map[string]interface{}{
		"id":         int64(1),
		"url":        "/x/@a/b",
		"root_title": "a\fb\bc",
	}
	got, err := MarshalLegacyPost(post)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":1,"url":"\/x\/@a\/b","root_title":"a\fb\bc"}`
	if string(got) != want {
		t.Errorf("raw_json escapes\n got: %s\nwant: %s", got, want)
	}
}

// Nested objects inside arrays must not leak *OrderedObject into the map
// consumed by API responses (bridge post json_metadata).
func TestOrderedObjectToMapNested(t *testing.T) {
	md := parseOrderedJSONObject(`{"a":[{"x":1},{"y":{"z":[true]}}],"b":"s"}`)
	m := md.ToMap()
	if _, ok := m["a"].([]interface{}); !ok {
		t.Fatalf("a: want []interface{}, got %T", m["a"])
	}
	first, ok := m["a"].([]interface{})[0].(map[string]interface{})
	if !ok {
		t.Fatalf("a[0]: want map, got %T", m["a"].([]interface{})[0])
	}
	if first["x"] != int64(1) {
		t.Errorf("a[0].x: want int64(1), got %T %v", first["x"], first["x"])
	}
	inner := m["a"].([]interface{})[1].(map[string]interface{})["y"].(map[string]interface{})
	if inner["z"].([]interface{})[0] != true {
		t.Errorf("nested bool lost: %v", inner)
	}
}

func TestComputePostBasicJSONColumnOrder(t *testing.T) {
	post := map[string]interface{}{
		// image is invalid -> the key must be dropped from the stored json
		"json_metadata": `{"image":"ftp://nope/x.png","tags":["zeta","alpha"],"app":"x/1"}`,
		"category":      "life",
		"body":          "b",
	}
	b := ComputePostBasic(post)
	got := string(LegacyJSONBytes(b.Metadata))
	want := `{"tags":["zeta","alpha"],"app":"x\/1"}`
	if got != want {
		t.Errorf("json column after image mutation\n got: %s\nwant: %s", got, want)
	}
	if len(b.Tags) != 3 { // category first, then md.tags order
		t.Errorf("tags extraction changed: %v", b.Tags)
	}
}
