package ui

import (
	"strconv"
	"strings"
	"time"
)

// cellLess orders two table cells. Duration-shaped values ("2m59s", "5d")
// compare by elapsed time, absolute timestamps ("2025-03-01T12:00:00Z")
// compare chronologically, numeric-looking values (CPU "245m", MEM "1234Mi",
// percentages, restart counts, ready ratios) compare numerically, and
// everything else compares naturally: case-insensitive, with embedded digit
// runs compared by value so "node-2" sorts before "node-10". Unparseable/empty
// cells sort after numeric ones.
func cellLess(a, b string) bool {
	av, aok := sortVal(a)
	bv, bok := sortVal(b)
	if aok && bok {
		if av != bv {
			return av < bv
		}
		return false
	}
	if aok != bok {
		return aok
	}
	return naturalLess(a, b)
}

// naturalLess compares two strings chunk by chunk, where a chunk is either a
// run of ASCII digits or a run of anything else. Digit runs compare by numeric
// value (leading zeros ignored), other runs compare case-insensitively. When
// the two strings are equal under those rules, plain byte order breaks the tie
// so the result stays a strict weak ordering.
func naturalLess(a, b string) bool {
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		ad, bd := isDigit(a[i]), isDigit(b[j])
		if ad && bd {
			ai, bj := i, j
			for i < len(a) && isDigit(a[i]) {
				i++
			}
			for j < len(b) && isDigit(b[j]) {
				j++
			}
			an := strings.TrimLeft(a[ai:i], "0")
			bn := strings.TrimLeft(b[bj:j], "0")
			if len(an) != len(bn) {
				return len(an) < len(bn)
			}
			if an != bn {
				return an < bn
			}
			continue
		}
		if ad != bd {
			// Digits sort before letters and punctuation, so "node1" precedes
			// "node-a" regardless of the two runs' byte values.
			return ad
		}
		ac, bc := lower(a[i]), lower(b[j])
		if ac != bc {
			return ac < bc
		}
		i++
		j++
	}
	if len(a)-i != len(b)-j {
		return len(a)-i < len(b)-j
	}
	return a < b
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func lower(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

func sortVal(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || s == "<none>" {
		return 0, false
	}
	// Duration cells appear under many column names (AGE, LAST SEEN, DURATION,
	// LAST SCHEDULE), so the value's shape decides, not the column name.
	if v, ok := parseAge(s); ok {
		return v, true
	}
	// Absolute timestamps (e.g. CRD columns typed string instead of date) would
	// otherwise compare by their leading year only, so parse them in full.
	if v, ok := parseTimestamp(s); ok {
		return v, true
	}
	// CPU/MEM/percent/restarts/ready all lead with their number, so the leading
	// numeric prefix is a stable comparison key for them.
	return leadingNum(s)
}

// parseAge converts a Kubernetes age like "5d", "2y64d", or "1h30m" to seconds.
func parseAge(s string) (float64, bool) {
	var total float64
	num := 0
	hasDigits := false
	matched := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			num = num*10 + int(c-'0')
			hasDigits = true
			continue
		}
		if !hasDigits {
			return 0, false
		}
		var mult float64
		switch c {
		case 's':
			mult = 1
		case 'm':
			mult = 60
		case 'h':
			mult = 3600
		case 'd':
			mult = 86400
		case 'y':
			mult = 31536000
		default:
			return 0, false
		}
		total += float64(num) * mult
		num = 0
		hasDigits = false
		matched = true
	}
	if hasDigits { // trailing digits with no unit: not an age
		return 0, false
	}
	return total, matched
}

// timestampLayouts are the absolute time formats seen in table cells.
// time.RFC3339 also accepts fractional seconds when parsing.
var timestampLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05 -0700 MST",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05",
	"2006-01-02",
}

// parseTimestamp converts an absolute timestamp to Unix seconds.
func parseTimestamp(s string) (float64, bool) {
	// Cheap shape check before trying layouts: "YYYY-MM-DD..." only.
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return 0, false
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return float64(t.UnixNano()) / 1e9, true
		}
	}
	return 0, false
}

// leadingNum parses the leading numeric run of s (e.g. "245m" -> 245, "1/2" -> 1).
func leadingNum(s string) (float64, bool) {
	i := 0
	for i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == '.') {
		i++
	}
	if i == 0 {
		return 0, false
	}
	f, err := strconv.ParseFloat(s[:i], 64)
	if err != nil {
		return 0, false
	}
	return f, true
}
