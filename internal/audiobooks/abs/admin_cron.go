package abs

import (
	"regexp"
	"strconv"
	"strings"
)

// validABSCron reports whether Audiobookshelf's bundled node-cron would accept
// expression (libs/nodeCron pattern-validation.js and convert-expression):
// five or six space-separated fields (seconds first when six; more are
// ignored), month and weekday names, ranges, steps and lists, each value
// inside its field's bounds. Only the cron syntax ABS accepts passes, so a
// client that validates an expression here before saving it gets ABS's
// verdict.
//
// Two safety bounds differ, both far past any schedule: an expression longer
// than maxCronExpressionLen is refused, and so is a field whose ranges
// together span more than maxCronRangeSpan values, which node-cron would
// expand value by value.
func validABSCron(expression string) bool {
	if len(expression) > maxCronExpressionLen {
		return false
	}
	fields := strings.Split(strings.TrimSpace(cronSpaces.ReplaceAllString(expression, " ")), " ")
	if len(fields) == 5 {
		fields = append([]string{"0"}, fields...)
	}
	if len(fields) < 6 {
		return false // node-cron throws reading the missing month or weekday field
	}
	fields[4] = replaceCronNames(fields[4], cronMonthRules)
	fields[4] = replaceCronNames(fields[4], cronShortMonthRules)
	fields[5] = strings.Replace(fields[5], "7", "0", 1)
	fields[5] = replaceCronNames(fields[5], cronWeekdayRules)
	fields[5] = replaceCronNames(fields[5], cronShortWeekdayRules)
	for i, full := range []string{"0-59", "0-59", "0-23", "1-31", "1-12", "0-6"} {
		fields[i] = strings.Replace(fields[i], "*", full, 1)
	}
	for i := range fields {
		expanded, ok := expandCronRanges(fields[i])
		if !ok {
			return false
		}
		if fields[i], ok = applyCronStep(expanded); !ok {
			return false
		}
		fields[i] = normalizeCronIntegers(fields[i])
	}
	bounds := [6][2]int64{{0, 59}, {0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, b := range bounds {
		for _, option := range strings.Split(fields[i], ",") {
			if n, ok := jsParseInt(option); ok && (n < b[0] || n > b[1]) {
				return false
			}
			if !cronOption.MatchString(option) {
				return false
			}
		}
	}
	return true
}

const (
	// maxCronExpressionLen bounds the expression: every range expansion
	// rewrites its field, so the work grows with the square of the length.
	// Every value of all six fields listed one by one fits in about 450 bytes.
	maxCronExpressionLen = 1024
	// maxCronRangeSpan bounds how many values one field's ranges may expand
	// to together.
	maxCronRangeSpan = 10_000
)

type cronNameRule struct {
	re   *regexp.Regexp
	repl string
}

func compileCronNameRules(names []string, offset int) []cronNameRule {
	rules := make([]cronNameRule, len(names))
	for i, name := range names {
		rules[i] = cronNameRule{
			re:   regexp.MustCompile(`(?i)` + name),
			repl: strconv.Itoa(i + offset),
		}
	}
	return rules
}

var (
	cronSpaces            = regexp.MustCompile(`\s{2,}`)
	cronRange             = regexp.MustCompile(`(\d+)-(\d+)`)
	cronStep              = regexp.MustCompile(`^(.+)/(\w+)$`)
	cronOption            = regexp.MustCompile(`^(?:\d+|\*|\*/\d+)$`)
	cronMonthRules        = compileCronNameRules([]string{"january", "february", "march", "april", "may", "june", "july", "august", "september", "october", "november", "december"}, 1)
	cronShortMonthRules   = compileCronNameRules([]string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}, 1)
	cronWeekdayRules      = compileCronNameRules([]string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}, 0)
	cronShortWeekdayRules = compileCronNameRules([]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}, 0)
)

// replaceCronNames replaces every case-insensitive occurrence of each name
// with its precompiled index value, in list order, as node-cron's name
// conversions do.
func replaceCronNames(field string, rules []cronNameRule) string {
	for _, rule := range rules {
		field = rule.re.ReplaceAllLiteralString(field, rule.repl)
	}
	return field
}

// expandCronRanges replaces each a-b with the list of values between a and b
// (either order), leftmost first, until none is left. It refuses a field
// whose ranges add up to more than maxCronRangeSpan values.
func expandCronRanges(field string) (string, bool) {
	var expanded int64
	for {
		loc := cronRange.FindStringSubmatchIndex(field)
		if loc == nil {
			return field, true
		}
		first, _ := jsParseInt(field[loc[2]:loc[3]])
		last, _ := jsParseInt(field[loc[4]:loc[5]])
		if first > last {
			first, last = last, first
		}
		expanded += last - first + 1
		if expanded > maxCronRangeSpan {
			return "", false
		}
		values := make([]string, 0, last-first+1)
		for v := first; v <= last; v++ {
			values = append(values, strconv.FormatInt(v, 10))
		}
		field = field[:loc[0]] + strings.Join(values, ",") + field[loc[1]:]
	}
}

// applyCronStep keeps the listed values a step divides, as node-cron's step
// conversion does; it refuses a step that is not a number.
func applyCronStep(field string) (string, bool) {
	m := cronStep.FindStringSubmatch(field)
	if m == nil {
		return field, true
	}
	if !jsNumeric(m[2]) {
		return "", false
	}
	divider, ok := jsParseInt(m[2])
	kept := []string{}
	for _, v := range strings.Split(m[1], ",") {
		n, isNum := jsParseInt(v)
		if ok && isNum && divider != 0 && n%divider == 0 {
			kept = append(kept, strconv.FormatInt(n, 10))
		}
	}
	return strings.Join(kept, ","), true
}

// normalizeCronIntegers rewrites each listed value as JavaScript's parseInt
// reads it; a value it cannot read becomes "NaN", which fails validation.
func normalizeCronIntegers(field string) string {
	parts := strings.Split(field, ",")
	for i, p := range parts {
		if n, ok := jsParseInt(p); ok {
			parts[i] = strconv.FormatInt(n, 10)
		} else {
			parts[i] = "NaN"
		}
	}
	return strings.Join(parts, ",")
}

// jsParseInt is JavaScript's parseInt(s, 10): leading whitespace and a sign,
// then the leading decimal digits; false when there are none. Values beyond
// int64 saturate, which no cron bound accepts anyway.
func jsParseInt(s string) (int64, bool) {
	s = strings.TrimLeft(s, " \t\n\r\v\f")
	neg := false
	if s != "" && (s[0] == '+' || s[0] == '-') {
		neg = s[0] == '-'
		s = s[1:]
	}
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:end], 10, 64)
	if err != nil {
		n = 1 << 62
	}
	if neg {
		n = -n
	}
	return n, true
}

// jsNumeric reports whether !isNaN(s) holds in JavaScript for a step value,
// a run of word characters: decimal digits, an exponent form, a 0x, 0o or 0b
// literal, or Infinity.
func jsNumeric(s string) bool {
	if s == "Infinity" {
		return true
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			_, err := strconv.ParseUint(s[2:], base, 64)
			return err == nil || strings.Contains(err.Error(), "out of range")
		}
	}
	return cronDecimal.MatchString(s)
}

var cronDecimal = regexp.MustCompile(`^\d+(?:[eE]\d+)?$`)
