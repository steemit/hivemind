package indexer

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Golden fixtures are real hive_posts_cache.raw_json strings exported from
// the legacy Python reference database (20M dual-sync, 2026-12). Legacy
// stores ujson.dumps(post_legacy(post)) — steemd wire order, compact, no
// HTML escaping — so re-marshaling the parsed subset must reproduce the
// exact bytes.
func TestMarshalLegacyPostGolden(t *testing.T) {
	fixtures, err := filepath.Glob(filepath.Join("testdata", "rawjson_golden_*.json"))
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("glob fixtures: %v (found %d)", err, len(fixtures))
	}
	for _, fx := range fixtures {
		raw, err := os.ReadFile(fx)
		if err != nil {
			t.Fatalf("read %s: %v", fx, err)
		}
		want := bytes.TrimSpace(raw)
		var post map[string]interface{}
		if err := json.Unmarshal(want, &post); err != nil {
			t.Fatalf("parse %s: %v", fx, err)
		}
		got, err := MarshalLegacyPost(post)
		if err != nil {
			t.Fatalf("marshal %s: %v", fx, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: byte mismatch\n got: %s\nwant: %s", fx, got, want)
		}
	}
}

func TestMarshalLegacyPostWireOrder(t *testing.T) {
	post := map[string]interface{}{
		// insertion order deliberately scrambled vs steemd wire order
		"root_title":             "T",
		"beneficiaries":          []interface{}{},
		"parent_permlink":        "life",
		"id":                     9.0,
		"allow_curation_rewards": true,
		"max_accepted_payout":    "0.000 SBD",
		"parent_author":          "",
		"percent_steem_dollars":  10000.0,
		"allow_replies":          true,
		"curator_payout_value":   "0.000 SBD",
		"root_permlink":          "p",
		"url":                    "life/@a/p",
		"allow_votes":            true,
		"root_author":            "a",
	}
	want := `{"id":9,"parent_author":"","parent_permlink":"life","curator_payout_value":"0.000 SBD","root_author":"a","root_permlink":"p","max_accepted_payout":"0.000 SBD","percent_steem_dollars":10000,"allow_replies":true,"allow_votes":true,"allow_curation_rewards":true,"beneficiaries":[],"url":"life\/@a\/p","root_title":"T"}`
	got, err := MarshalLegacyPost(post)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(got) != want {
		t.Errorf("wire order mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestMarshalLegacyPostNoHTMLEscape(t *testing.T) {
	post := map[string]interface{}{
		"id":         1.0,
		"root_title": "a <b> & c",
	}
	want := `{"id":1,"root_title":"a <b> & c"}`
	got, err := MarshalLegacyPost(post)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(got) != want {
		t.Errorf("HTML escaping not disabled\n got: %s\nwant: %s", got, want)
	}
}

func TestMarshalLegacyPostSkipsAbsentFields(t *testing.T) {
	got, err := MarshalLegacyPost(map[string]interface{}{"id": 3.0, "unrelated": true})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if want := `{"id":3}`; string(got) != want {
		t.Errorf("absent-field skip mismatch\n got: %s\nwant: %s", got, want)
	}
}

// TestMarshalLegacyPostBulk verifies byte-identity against a large local
// sample (testdata/rawjson_bulk.ndjson, 200 random reference-DB rows; the
// file is not committed — the test skips when absent).
func TestMarshalLegacyPostBulk(t *testing.T) {
	path := filepath.Join("testdata", "rawjson_bulk.ndjson")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("bulk fixture not present: %v", err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) == 0 {
		t.Fatal("bulk fixture empty")
	}
	for i, want := range lines {
		var post map[string]interface{}
		if err := json.Unmarshal(bytes.TrimSpace(want), &post); err != nil {
			t.Fatalf("line %d parse: %v", i, err)
		}
		got, err := MarshalLegacyPost(post)
		if err != nil {
			t.Fatalf("line %d marshal: %v", i, err)
		}
		if !bytes.Equal(got, bytes.TrimSpace(want)) {
			t.Errorf("line %d byte mismatch\n got: %s\nwant: %s", i, got, want)
		}
	}
	t.Logf("verified %d samples byte-identical", len(lines))
}

func TestMarshalLegacyPostNonASCII(t *testing.T) {
	post := map[string]interface{}{
		"id":         1.0,
		"root_title": "산 아침 & 👍 <ok>",
		"url":        "/a/@b/c",
	}
	// ujson: &<> untouched, '/' escaped, non-ASCII as lowercase \uXXXX
	// (BMP) and surrogate pairs (above BMP).
	want := `{"id":1,"url":"\/a\/@b\/c","root_title":"\uc0b0 \uc544\uce68 & \ud83d\udc4d <ok>"}`
	got, err := MarshalLegacyPost(post)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(got) != want {
		t.Errorf("non-ASCII mismatch\n got: %s\nwant: %s", got, want)
	}
}
