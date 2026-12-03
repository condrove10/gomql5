// Package myfxbook is a read-only client for the Myfxbook community outlook
// API (aggregate long/short positioning). It keeps the values exactly as the
// vendor supplied them and reports anything unexpected as a quality flag.
//
// Field names come from the vendor's documented example. They have NOT been
// checked against an authenticated response (see docs/goldrec.md).
package myfxbook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"sort"
	"strconv"
	"strings"
)

// Documented symbol fields. Order is the order flags are reported in.
var (
	decimalFields = []string{"longPercentage", "shortPercentage", "longVolume", "shortVolume", "avgLongPrice", "avgShortPrice"}
	countFields   = []string{"longPositions", "shortPositions", "totalPositions"}
	knownFields   = map[string]bool{"name": true}
)

func init() {
	for _, f := range append(append([]string{}, decimalFields...), countFields...) {
		knownFields[f] = true
	}
}

// Response is a decoded outlook (or login) envelope. Application errors are
// separate from transport errors: the vendor answers HTTP 200 with
// {"error":true,"message":"Invalid session."}.
type Response struct {
	Error   bool
	Message string
	Session string            // login.json only
	Symbols []RawSymbol       // get-community-outlook.json only
	General json.RawMessage   // kept verbatim, not interpreted
	Extra   map[string]string // unknown top-level keys -> raw JSON (for diagnosis)
}

// RawSymbol is one element of "symbols", undecoded.
type RawSymbol struct {
	Name   string
	Fields map[string]json.RawMessage
}

// Parse decodes an envelope. It fails only when the body is not a JSON object
// or "error" is missing/not a bool: then the attempt is a parse error and the
// body must be quarantined, never read as data.
func Parse(body []byte) (*Response, error) {
	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		return nil, fmt.Errorf("myfxbook: body is not a JSON object: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, fmt.Errorf("myfxbook: trailing content after JSON object")
	}
	if top == nil {
		return nil, fmt.Errorf("myfxbook: body is null")
	}
	r := &Response{Extra: map[string]string{}}
	e, ok := top["error"]
	if !ok {
		return nil, fmt.Errorf("myfxbook: no \"error\" field")
	}
	if !bytes.Equal(bytes.TrimSpace(e), []byte("true")) && !bytes.Equal(bytes.TrimSpace(e), []byte("false")) {
		return nil, fmt.Errorf("myfxbook: \"error\" is not a bool: %s", e)
	}
	r.Error = bytes.Equal(bytes.TrimSpace(e), []byte("true"))
	for k, v := range top {
		switch k {
		case "error":
		case "message":
			_ = json.Unmarshal(v, &r.Message) // a non-string message is kept in Extra below
			if r.Message == "" && string(v) != `""` && string(v) != "null" {
				r.Extra[k] = string(v)
			}
		case "session":
			if bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
				return nil, fmt.Errorf("myfxbook: \"session\" is not a string")
			}
			if err := json.Unmarshal(v, &r.Session); err != nil {
				return nil, fmt.Errorf("myfxbook: \"session\" is not a string")
			}
		case "general":
			r.General = v
		case "symbols":
			var arr []map[string]json.RawMessage
			if string(v) == "null" {
				continue
			}
			if err := json.Unmarshal(v, &arr); err != nil {
				return nil, fmt.Errorf("myfxbook: \"symbols\" is not an array of objects: %w", err)
			}
			for _, m := range arr {
				var name string
				if n, ok := m["name"]; ok {
					_ = json.Unmarshal(n, &name)
				}
				r.Symbols = append(r.Symbols, RawSymbol{Name: name, Fields: m})
			}
		default:
			r.Extra[k] = string(v)
		}
	}
	return r, nil
}

// Find returns the symbols whose provider name equals name (case-insensitive).
// More than one match is itself a quality problem the caller should flag.
func (r *Response) Find(name string) []RawSymbol {
	var out []RawSymbol
	for _, s := range r.Symbols {
		if strings.EqualFold(s.Name, name) {
			out = append(out, s)
		}
	}
	return out
}

// Values are the supplied numbers as the exact decimal text the vendor sent
// (numeric strings are unquoted). A nil pointer means missing, null or invalid;
// the reason is in the quality flags.
type Values struct {
	LongPercentage  *string `json:"longPercentage"`
	ShortPercentage *string `json:"shortPercentage"`
	LongVolume      *string `json:"longVolume"`
	ShortVolume     *string `json:"shortVolume"`
	LongPositions   *string `json:"longPositions"`
	ShortPositions  *string `json:"shortPositions"`
	TotalPositions  *string `json:"totalPositions"`
	AvgLongPrice    *string `json:"avgLongPrice"`
	AvgShortPrice   *string `json:"avgShortPrice"`
}

func (v *Values) slot(field string) **string {
	switch field {
	case "longPercentage":
		return &v.LongPercentage
	case "shortPercentage":
		return &v.ShortPercentage
	case "longVolume":
		return &v.LongVolume
	case "shortVolume":
		return &v.ShortVolume
	case "longPositions":
		return &v.LongPositions
	case "shortPositions":
		return &v.ShortPositions
	case "totalPositions":
		return &v.TotalPositions
	case "avgLongPrice":
		return &v.AvgLongPrice
	case "avgShortPrice":
		return &v.AvgShortPrice
	}
	return nil
}

// Derived values are computed by us, never by the vendor, and are named so.
// A nil pointer means unavailable (zero denominator or missing input).
type Derived struct {
	LongVolumeShare   *float64 `json:"long_volume_share"`   // longVolume / (longVolume + shortVolume)
	LongCountShare    *float64 `json:"long_count_share"`    // longPositions / (longPositions + shortPositions)
	SumPositions      *int64   `json:"sum_positions"`       // longPositions + shortPositions
	PercentageSum     *float64 `json:"percentage_sum"`      // longPercentage + shortPercentage
	TotalMatchesCount *bool    `json:"total_matches_count"` // totalPositions == SumPositions
}

// Normalized is one symbol after validation.
type Normalized struct {
	ProviderSymbol string   `json:"provider_symbol"`
	Supplied       Values   `json:"supplied"`
	Derived        Derived  `json:"derived"`
	Quality        []string `json:"quality,omitempty"`
	// Quarantined is true when a field needed to interpret the record is
	// missing or invalid. The record is kept (with flags), never zero-filled.
	Quarantined bool `json:"quarantined"`
}

// Normalize validates one symbol. Percentages are allowed to deviate from a
// 100 sum (flagged, not corrected), and totalPositions is never overwritten by
// the computed sum.
func Normalize(s RawSymbol) Normalized {
	n := Normalized{ProviderSymbol: s.Name}
	flag := func(f string, a ...any) { n.Quality = append(n.Quality, fmt.Sprintf(f, a...)) }
	nums := map[string]float64{}
	counts := map[string]*big.Int{}

	check := func(field string, integer bool) {
		raw, ok := s.Fields[field]
		if !ok {
			flag("missing:%s", field)
			n.Quarantined = true
			return
		}
		text, isString, err := numberText(raw)
		if err != nil {
			flag("invalid:%s", field)
			n.Quarantined = true
			return
		}
		if text == "" { // JSON null
			flag("null:%s", field)
			n.Quarantined = true
			return
		}
		if isString {
			flag("numeric_string:%s", field)
		}
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || !isDecimalText(text) {
			flag("invalid:%s", field)
			n.Quarantined = true
			return
		}
		if f < 0 {
			flag("negative:%s", field)
		}
		if integer {
			if count, ok := exactInteger(text); ok {
				counts[field] = count
			} else {
				flag("non_integer:%s", field)
			}
		}
		*n.Supplied.slot(field) = &text
		nums[field] = f
	}
	if s.Name == "" {
		flag("missing:name")
		n.Quarantined = true
	}
	for _, f := range decimalFields {
		check(f, false)
	}
	for _, f := range countFields {
		check(f, true)
	}
	var unknown []string
	for k := range s.Fields {
		if !knownFields[k] {
			unknown = append(unknown, k)
		}
	}
	sort.Strings(unknown)
	for _, k := range unknown {
		flag("unknown_field:%s", k)
	}

	lv, okLV := nums["longVolume"]
	sv, okSV := nums["shortVolume"]
	if okLV && okSV {
		if x, ok := safeShare(lv, sv); ok {
			n.Derived.LongVolumeShare = &x
		} else {
			flag("zero_denominator:volume")
		}
	}
	lp, okLP := nums["longPositions"]
	sp, okSP := nums["shortPositions"]
	if okLP && okSP {
		if x, ok := safeShare(lp, sp); ok {
			n.Derived.LongCountShare = &x
		} else {
			flag("zero_denominator:positions")
		}
		longCount, exactLong := counts["longPositions"]
		shortCount, exactShort := counts["shortPositions"]
		if exactLong && exactShort {
			sum := new(big.Int).Add(longCount, shortCount)
			if sum.IsInt64() {
				x := sum.Int64()
				n.Derived.SumPositions = &x
			} else {
				flag("overflow:sum_positions")
			}
			if tp, ok := counts["totalPositions"]; ok {
				m := tp.Cmp(sum) == 0
				n.Derived.TotalMatchesCount = &m
				if !m {
					flag("total_mismatch")
				}
			}
		}
	}
	lpc, ok1 := nums["longPercentage"]
	spc, ok2 := nums["shortPercentage"]
	if ok1 && ok2 {
		sum := lpc + spc
		if math.IsInf(sum, 0) || math.IsNaN(sum) {
			flag("overflow:percentage_sum")
		} else {
			n.Derived.PercentageSum = &sum
		}
		if math.Abs(sum-100) > 1.0 {
			flag("percentage_sum_off")
		}
	}
	return n
}

// Scaling avoids overflowing the denominator even when both finite inputs are
// close to MaxFloat64. The scale is a power of two, so it is exact unless the
// smaller input underflows (it is below 2^-1022 times the larger); otherwise
// the share equals long/(long+short) whenever that does not overflow. Negative
// inputs remain separately flagged by Normalize.
func safeShare(long, short float64) (float64, bool) {
	m := math.Max(math.Abs(long), math.Abs(short))
	if m == 0 {
		return 0, false
	}
	_, e := math.Frexp(m)
	l, s := math.Ldexp(long, -e), math.Ldexp(short, -e)
	if l+s <= 0 {
		return 0, false
	}
	share := l / (l + s)
	return share, !math.IsInf(share, 0) && !math.IsNaN(share)
}

// exactInteger interprets validated decimal text without passing through
// float64, which can round large counts and even fractional counts to integers.
// Strip decimal zeroes before constructing a big.Int; extreme negative
// exponents then require no enormous power-of-ten allocation.
func exactInteger(text string) (*big.Int, bool) {
	s := text
	negative := strings.HasPrefix(s, "-")
	if negative {
		s = s[1:]
	}
	exponentText := "0"
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		exponentText, s = s[i+1:], s[:i]
	}
	fraction := 0
	if i := strings.IndexByte(s, '.'); i >= 0 {
		fraction = len(s) - i - 1
		s = s[:i] + s[i+1:]
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return new(big.Int), true
	}
	exponent, err := strconv.Atoi(exponentText)
	if err != nil || exponent < -len(text) || exponent > len(text)+309 {
		return nil, false
	}
	shift := exponent - fraction
	if shift < 0 {
		cut := -shift
		if cut >= len(s) || strings.Trim(s[len(s)-cut:], "0") != "" {
			return nil, false
		}
		s = s[:len(s)-cut]
	} else {
		// A finite integer accepted by ParseFloat needs at most 309 digits.
		if len(s)+shift > 309 {
			return nil, false
		}
		s += strings.Repeat("0", shift)
	}
	if negative {
		s = "-" + s
	}
	n, ok := new(big.Int).SetString(s, 10)
	return n, ok
}

// numberText returns the decimal text of a JSON number or numeric string.
// text=="" with err==nil means null.
func numberText(raw json.RawMessage) (text string, isString bool, err error) {
	t := bytes.TrimSpace(raw)
	switch {
	case string(t) == "null":
		return "", false, nil
	case len(t) > 0 && t[0] == '"':
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return "", true, err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			return "", true, fmt.Errorf("empty string")
		}
		return s, true, nil
	case len(t) > 0 && (t[0] == '-' || (t[0] >= '0' && t[0] <= '9')):
		return string(t), false, nil
	}
	return "", false, fmt.Errorf("not a number: %s", t)
}

// isDecimalText rejects forms ParseFloat accepts but JSON/decimal do not
// ("Inf", "0x1p3", "1_000", "+5").
func isDecimalText(s string) bool {
	return json.Valid([]byte(s)) && s[0] != '"'
}
