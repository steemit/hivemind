package indexer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Port of hive/utils/post.py — post normalization and trending/hot scoring
// used by CachedPost (PR#6c). Behavior mirrors the Python implementation,
// including its quirks (tag slicing before the nsfw check, flag_weight's
// cheap log10, preview truncation, [NUL] replacement).

// Mention name constraints (mentions regex, post.py:18):
//   - '@' at start, or preceded by a char NOT in [a-zA-Z0-9_!#$%&*@/]
//   - name: 3-16 chars, first/last alnum, middle allows [.-]
//   - NOT followed by [a-z] (Python negative lookahead; emulated below)
var mentionRunChars = regexp.MustCompile(`^[a-zA-Z0-9.\-]+$`)

// Mentions returns the @-mentioned account names in a post body
// (lowercased, deduped, first-occurrence order). The Python version returns
// a set (unordered); order here is deterministic.
func Mentions(body string) []string {
	seen := map[string]bool{}
	var out []string
	for i := 0; i < len(body); i++ {
		if body[i] != '@' {
			continue
		}
		if i > 0 && isMentionPreceded(body[i-1]) {
			continue
		}
		name, ok := scanMentionName(body, i+1)
		if !ok {
			continue
		}
		lower := strings.ToLower(name)
		if !seen[lower] {
			seen[lower] = true
			out = append(out, lower)
		}
	}
	return out
}

// isMentionPreceded reports whether prev invalidates an '@' mention
// (the class negated by the legacy regex: alnum plus _!#$%&*@/).
func isMentionPreceded(prev byte) bool {
	switch {
	case prev >= 'a' && prev <= 'z',
		prev >= 'A' && prev <= 'Z',
		prev >= '0' && prev <= '9':
		return true
	}
	return strings.IndexByte("_!#$%&*@/", prev) >= 0
}

// scanMentionName extracts the longest valid name starting at start,
// mirroring the backtracking of the Python regex (including the
// not-followed-by-[a-z] lookahead, which only bites when the char run
// exceeds the 16-char name cap).
func scanMentionName(body string, start int) (string, bool) {
	if start >= len(body) || !isMentionAlnum(body[start]) {
		return "", false
	}
	end := start
	for end < len(body) && mentionRunChars.MatchString(string(body[end])) {
		end++
	}
	run := body[start:end]
	hi := len(run)
	if hi > 16 {
		hi = 16
	}
	for n := hi; n >= 3; n-- {
		if !isMentionAlnum(run[n-1]) {
			continue // last char must be alnum
		}
		if n < len(run) && run[n] >= 'a' && run[n] <= 'z' {
			continue // followed by lowercase → lookahead fails
		}
		return run[:n], true
	}
	return "", false
}

func isMentionAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// PostBasic is the result of basic post normalization (post_basic, py:99).
type PostBasic struct {
	JSONMetadata map[string]interface{}
	// Metadata is the same json_metadata as an ORDERED tree (post image
	// mutation); the json column renders from it to preserve the on-chain
	// key order like legacy's ujson.dumps(json.loads(...)) round-trip.
	Metadata         *OrderedObject
	Image            string
	Tags             []string
	IsNSFW           bool
	Body             string
	Preview          string
	PayoutAt         string
	IsPaidout        bool
	IsPayoutDeclined bool
	IsFullPower      bool
}

// PostBasic normalizes a steemd post's json-metadata, tags, and payout flags.
func ComputePostBasic(post map[string]interface{}) PostBasic {
	b := PostBasic{JSONMetadata: map[string]interface{}{}}

	// Parse into an ORDERED tree: legacy round-trips json_metadata through
	// json.loads (Python dicts keep the on-chain insertion order) and
	// ujson.dumps when storing the json column, so a Go map — which has no
	// order — cannot reproduce the stored bytes. The map consumed by the
	// tags/image logic below is derived from this same tree, after the
	// image mutation, so both views stay consistent.
	if raw, ok := post["json_metadata"].(string); ok {
		b.Metadata = parseOrderedJSONObject(raw)
	}

	// Thumb URL from md.image (wrapped if scalar; invalid entries dropped;
	// key removed entirely when nothing survives — legacy mutates md).
	if b.Metadata != nil {
		if imgAny, ok := b.Metadata.Get("image"); ok {
			var imgs []interface{}
			switch v := imgAny.(type) {
			case []interface{}:
				imgs = v
			case string:
				imgs = []interface{}{v}
			}
			var valid []interface{}
			for _, e := range imgs {
				s, ok := e.(string)
				if !ok {
					continue
				}
				if u := SafeImgURL(s, 1024); u != "" {
					valid = append(valid, u)
				}
			}
			if len(valid) > 0 {
				b.Metadata.Set("image", valid)
				b.Image, _ = valid[0].(string)
			} else {
				b.Metadata.Remove("image")
			}
		}
		b.JSONMetadata = b.Metadata.ToMap()
	}

	// Tags: category first, then md.tags (list only); normalize, dedupe,
	// cap at 5 — nsfw check happens AFTER the cap (legacy order).
	tags := []string{getStr(post, "category")}
	if rawTags, ok := b.JSONMetadata["tags"].([]interface{}); ok {
		for _, t := range rawTags {
			tags = append(tags, pyTagString(t))
		}
	}
	seen := map[string]bool{}
	for _, t := range tags {
		norm := truncateRunes(strings.Trim(strings.ToLower(t), "# "), 32)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		b.Tags = append(b.Tags, norm)
		if len(b.Tags) == 5 {
			break
		}
	}
	b.IsNSFW = false
	for _, t := range b.Tags {
		if t == "nsfw" {
			b.IsNSFW = true
			break
		}
	}

	b.Body = strings.ReplaceAll(getStr(post, "body"), "\x00", "[NUL]")
	b.Preview = truncateRunes(b.Body, 1024)

	// Payout date: last_payout once paid out (cashout_time = 1969-…), else
	// the future cashout_time.
	cashout := getStr(post, "cashout_time")
	b.IsPaidout = strings.HasPrefix(cashout, "1969")
	if b.IsPaidout {
		b.PayoutAt = getStr(post, "last_payout")
	} else {
		b.PayoutAt = cashout
	}

	// Payout declined: max_accepted_payout = 0, or 100% burned to null.
	if maxPayout, err := SBDAmount(post["max_accepted_payout"]); err == nil && maxPayout == 0 {
		b.IsPayoutDeclined = true
	} else if bennies, ok := post["beneficiaries"].([]interface{}); ok && len(bennies) == 1 {
		if benny, ok := bennies[0].(map[string]interface{}); ok {
			weight, werr := numberInt(benny["weight"])
			if getStr(benny, "account") == "null" && werr == nil && weight == 10000 {
				b.IsPayoutDeclined = true
			}
		}
	}

	// 100% SP payout.
	if psd, err := numberInt(post["percent_steem_dollars"]); err == nil && psd == 0 {
		b.IsFullPower = true
	}

	return b
}

// legacyPostFields is the whitelist preserved in hive_posts_cache.raw_json
// (post_legacy, py:167).
// legacyPostFields lists the legacy-useful subset of a steemd post in
// condenser_api wire order (api_comment_object base members, then the
// discussion extension — condenser_api.hpp:258/731). Legacy preserves this
// order: post.py:post_legacy() copies keys via a dict comprehension over the
// parsed response, and cached_post.py stores ujson.dumps() of it. root_comment
// is absent from steemd 0.23.x discussion objects but stays listed (last) for
// parity with post.py; it is emitted only if a response ever carries it.
var legacyPostFields = []string{
	"id", "parent_author", "parent_permlink", "curator_payout_value",
	"root_author", "root_permlink", "max_accepted_payout",
	"percent_steem_dollars", "allow_replies", "allow_votes",
	"allow_curation_rewards", "beneficiaries", "url", "root_title",
	"root_comment",
}

// LegacyPostFields extracts the legacy-useful subset of a steemd post.
func LegacyPostFields(post map[string]interface{}) map[string]interface{} {
	out := map[string]interface{}{}
	for _, k := range legacyPostFields {
		if v, ok := post[k]; ok {
			out[k] = v
		}
	}
	return out
}

// MarshalLegacyPost renders the legacy-useful subset of a steemd post as
// compact JSON in steemd wire order, reproducing legacy's
// ujson.dumps(post_legacy(post)) byte for byte (O6 2026-12-08: the Go sync
// stored alphabetically-sorted keys because json.Marshal sorts map keys,
// while legacy stores the chain's original field order).
//
// json.Marshal cannot be used directly for two reasons: Go maps carry no
// order, and Marshal HTML-escapes <, >, & by default while ujson does not.
func MarshalLegacyPost(post map[string]interface{}) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for _, k := range legacyPostFields {
		v, ok := post[k]
		if !ok {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		kb, err := marshalJSONNoEscape(k)
		if err != nil {
			return nil, fmt.Errorf("legacy field %s key: %w", k, err)
		}
		vb, err := marshalLegacyValue(v)
		if err != nil {
			return nil, fmt.Errorf("legacy field %s value: %w", k, err)
		}
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// marshalJSONNoEscape encodes v like json.Marshal but without HTML escaping.
func marshalJSONNoEscape(v interface{}) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// marshalLegacyValue encodes a legacy field value the way ujson does.
// Strings go through legacyEscapeString (ujson's own escaping: forward
// slashes, non-ASCII, short control-character escapes). Non-string values
// (numbers, bools, the beneficiaries array whose account names are ASCII)
// need no extra handling.
func marshalLegacyValue(v interface{}) ([]byte, error) {
	if s, ok := v.(string); ok {
		return legacyEscapeString(s), nil
	}
	return marshalJSONNoEscape(v)
}

// legacyEscapeString renders a Go string as a complete ujson string literal
// (including the surrounding quotes): '"' and '\' escaped; \b \t \n \f \r as
// short escapes and other control characters as lowercase \u00XX; '/' as \/;
// every rune above ASCII as a lowercase \uXXXX escape (surrogate pairs above
// the BMP); and no HTML escaping of &<>. Verified byte-for-byte against
// ujson 4.3.0 (escape table probed 2026-12-11). Shared by the raw_json path
// (MarshalLegacyPost) and the json column renderer (renderOrderedJSON).
func legacyEscapeString(s string) []byte {
	var buf bytes.Buffer
	buf.Grow(len(s) + 2)
	buf.WriteByte('"')
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			i++
			switch c {
			case '"':
				buf.WriteString(`\"`)
			case '\\':
				buf.WriteString(`\\`)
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
			case '/':
				buf.WriteString(`\/`)
			default:
				if c < 0x20 {
					fmt.Fprintf(&buf, `\u%04x`, c)
				} else {
					buf.WriteByte(c)
				}
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if r > 0xFFFF {
			r -= 0x10000
			fmt.Fprintf(&buf, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		} else {
			fmt.Fprintf(&buf, `\u%04x`, r)
		}
	}
	buf.WriteByte('"')
	return buf.Bytes()
}

// PostPayout is the computed payout/vote state (post_payout, py:179).
type PostPayout struct {
	Payout  float64
	RShares int64
	CSVotes string
	SCTrend float64
	SCHot   float64
}

// Trending score timescales (py:198-199).
const (
	SCTrendTimescale = 240000.0
	SCHotTimescale   = 10000.0
)

// PostPayout computes payout sum, rshares, the votes CSV blob, and the
// trend/hot scores for a steemd post.
func ComputePostPayout(post map[string]interface{}) (PostPayout, error) {
	var p PostPayout

	for _, key := range []string{"total_payout_value", "curator_payout_value", "pending_payout_value"} {
		amt, err := SBDAmount(post[key])
		if err != nil {
			return p, fmt.Errorf("%s: %w", key, err)
		}
		p.Payout += amt
	}

	votes, _ := post["active_votes"].([]interface{})
	rows := make([]string, 0, len(votes))
	for _, v := range votes {
		vote, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		rsStr, err := numberString(vote["rshares"])
		if err != nil {
			return p, err
		}
		rs, err := strconv.ParseInt(rsStr, 10, 64)
		if err != nil {
			return p, fmt.Errorf("vote rshares %q: %w", rsStr, err)
		}
		p.RShares += rs

		pct, err := numberString(vote["percent"])
		if err != nil {
			return p, err
		}
		rep, err := RepLog10(vote["reputation"])
		if err != nil {
			// Legacy rep_log10 never fails; degrade like Python's crash-free
			// paths by treating bad reps as the default.
			rep = 25
		}
		rows = append(rows, fmt.Sprintf("%s,%s,%s,%s",
			getStr(vote, "voter"), rsStr, pct, pyRepString(rep)))
	}
	p.CSVotes = strings.Join(rows, "\n")

	created := getStr(post, "created")
	ts, err := ParseTime(created)
	if err != nil {
		return p, fmt.Errorf("created %q: %w", created, err)
	}
	unix := UTCTimestamp(ts)
	p.SCTrend = Score(p.RShares, unix, SCTrendTimescale)
	p.SCHot = Score(p.RShares, unix, SCHotTimescale)
	return p, nil
}

// PostStats is the derived display state (post_stats, py:224).
type PostStats struct {
	Hide       bool
	Gray       bool
	AuthorRep  float64
	FlagWeight int
	TotalVotes int64
	UpVotes    int64
}

// PostStats computes vote statistics and the hide/gray flags.
func ComputePostStats(post map[string]interface{}) (PostStats, error) {
	var s PostStats
	var negRShares int64
	votes, _ := post["active_votes"].([]interface{})
	for _, v := range votes {
		vote, ok := v.(map[string]interface{})
		if !ok {
			continue
		}
		rsStr, err := numberString(vote["rshares"])
		if err != nil {
			return s, err
		}
		rs, err := strconv.ParseInt(rsStr, 10, 64)
		if err != nil {
			return s, fmt.Errorf("vote rshares %q: %w", rsStr, err)
		}
		if rs == 0 {
			continue
		}
		s.TotalVotes++
		if rs > 0 {
			s.UpVotes++
		} else {
			negRShares += rs
		}
	}

	// Cheap stake-based log10: digits of neg_rshares/2 minus 11
	// (1 ≈ $400 of downvote stake, 2 ≈ $4,000, …). Python's str(int) of a
	// negative value includes the sign, so count it via %d formatting.
	s.FlagWeight = len(fmt.Sprintf("%d", negRShares/2)) - 11
	if s.FlagWeight < 0 {
		s.FlagWeight = 0
	}

	rep, err := RepLog10(post["author_reputation"])
	if err != nil {
		return s, fmt.Errorf("author_reputation: %w", err)
	}
	s.AuthorRep = rep

	pending, _ := SBDAmount(post["pending_payout_value"])
	hasPendingPayout := pending >= 0.02

	s.Hide = rep < 0 && !hasPendingPayout
	s.Gray = rep < 1
	return s, nil
}

// Score calculates the trending/hot score. Source: steem tags_plugin
// calculate_score (referenced at py:214).
func Score(rshares int64, createdTimestamp int64, timescale float64) float64 {
	modScore := float64(rshares) / 10000000.0
	order := math.Log10(math.Max(math.Abs(modScore), 1))
	sign := 1.0
	if modScore <= 0 {
		sign = -1
	}
	return sign*order + float64(createdTimestamp)/timescale
}

// --- small helpers ---

func getStr(m map[string]interface{}, key string) string {
	s, _ := m[key].(string)
	return s
}

// pyTagString renders a possibly-non-string metadata tag the way Python
// str() would.
func pyTagString(t interface{}) string {
	switch v := t.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

// pyFloat formats a float like Python's str(): integral values keep ".0".
func pyFloat(f float64) string {
	s := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(s, ".eE") {
		s += ".0"
	}
	return s
}

// pyRepString formats a rep_log10 result the way Python's rep_log10 returns
// it: round(x, 2) yields an int 25 when max(out-9, 0) clamps to 0 (reputations
// below 1e9 in absolute value), and a float (e.g. 25.0, 78.14) otherwise.
// str(int) renders "25" while str(float) renders "25.0" — the votes CSV's
// 4th field stores that rendering verbatim (29M O6: every vote row with a
// sub-1e9 reputation diverged as "25" vs "25.0").
func pyRepString(rep float64) string {
	if rep == 25 {
		return "25"
	}
	return pyFloat(rep)
}

// truncateRunes caps a string at n characters (Python slices by char).
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}
