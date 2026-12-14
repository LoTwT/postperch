package domain

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// TimestampLayout is the fixed 3-digit millisecond UTC layout required for all stored timestamps.
const TimestampLayout = "2006-01-02T15:04:05.000Z"

var rfc3339Pattern = regexp.MustCompile(
	`^(\d{4})-(\d{2})-(\d{2})[Tt](\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?(?:[Zz]|([+-])(\d{2}):(\d{2}))$`,
)

// Clock supplies the current time for deterministic testing.
type Clock interface {
	Now() time.Time
}

// SystemClock returns the host wall-clock time.
type SystemClock struct{}

func (SystemClock) Now() time.Time {
	return time.Now()
}

// FormatUTC formats t as a fixed 3-digit millisecond UTC timestamp (YYYY-MM-DDTHH:MM:SS.mmmZ).
// Sub-millisecond nanoseconds are floored toward negative infinity so lexicographic order
// matches millisecond instant order even before Unix epoch.
func FormatUTC(t time.Time) string {
	return floorToMillisecondUTC(t).Format(TimestampLayout)
}

func floorToMillisecondUTC(t time.Time) time.Time {
	u := t.UTC()
	ms := u.Nanosecond() / int(time.Millisecond)
	return time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(), u.Second(), ms*int(time.Millisecond), time.UTC)
}

func isRepresentableUTCYear(t time.Time) bool {
	year := t.UTC().Year()
	return year >= 0 && year <= 9999
}

// ParseUTC strictly parses a fixed 3-digit millisecond UTC timestamp (TimestampLayout).
func ParseUTC(value string) (time.Time, error) {
	if len(value) != len(TimestampLayout) {
		return time.Time{}, InvalidArgument(fmt.Sprintf("timestamp %q must match %s", value, TimestampLayout))
	}
	t, err := time.Parse(TimestampLayout, value)
	if err != nil {
		return time.Time{}, InvalidArgument(fmt.Sprintf("invalid UTC timestamp %q", value))
	}
	return t.UTC(), nil
}

type parsedRFC3339 struct {
	floorMs time.Time
	subMs   string // digits after the 3rd fractional digit with trailing zeros stripped
	exact   time.Time
}

func parseRFC3339Strict(value string) (parsedRFC3339, error) {
	matches := rfc3339Pattern.FindStringSubmatch(value)
	if matches == nil {
		return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("invalid RFC 3339 timestamp with timezone: %q", value))
	}

	year, _ := strconv.Atoi(matches[1])
	month, _ := strconv.Atoi(matches[2])
	day, _ := strconv.Atoi(matches[3])
	hour, _ := strconv.Atoi(matches[4])
	minute, _ := strconv.Atoi(matches[5])
	second, _ := strconv.Atoi(matches[6])
	frac := matches[7]
	offsetSign := matches[8]

	if month < 1 || month > 12 || day < 1 || day > 31 {
		return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("invalid calendar date in timestamp: %q", value))
	}
	if hour > 23 || minute > 59 || second > 59 {
		return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("invalid wall-clock time in timestamp: %q", value))
	}

	loc := time.UTC
	if offsetSign != "" {
		offHour, _ := strconv.Atoi(matches[9])
		offMin, _ := strconv.Atoi(matches[10])
		if offHour > 23 || offMin > 59 {
			return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("invalid timezone offset in timestamp: %q", value))
		}
		offsetSeconds := offHour*3600 + offMin*60
		if offsetSign == "-" {
			offsetSeconds = -offsetSeconds
		}
		loc = time.FixedZone("", offsetSeconds)
	}

	localDate := time.Date(year, time.Month(month), day, hour, minute, second, 0, loc)
	if localDate.Year() != year || int(localDate.Month()) != month || localDate.Day() != day {
		return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("invalid calendar date in timestamp: %q", value))
	}

	ms := 0
	subMs := ""
	ns := 0
	if frac != "" {
		paddedMs := frac
		for len(paddedMs) < 3 {
			paddedMs += "0"
		}
		ms, _ = strconv.Atoi(paddedMs[:3])
		if len(frac) > 3 {
			subMs = strings.TrimRight(frac[3:], "0")
		}

		paddedNs := frac
		if len(paddedNs) > 9 {
			paddedNs = paddedNs[:9]
		}
		for len(paddedNs) < 9 {
			paddedNs += "0"
		}
		ns, _ = strconv.Atoi(paddedNs)
	}

	utcBase := localDate.UTC()
	floorMs := utcBase.Add(time.Duration(ms) * time.Millisecond)
	exact := utcBase.Add(time.Duration(ns) * time.Nanosecond)
	if !isRepresentableUTCYear(floorMs) || !isRepresentableUTCYear(exact) {
		return parsedRFC3339{}, InvalidArgument(fmt.Sprintf("timestamp %q UTC year is outside 0000..9999", value))
	}
	return parsedRFC3339{
		floorMs: floorMs,
		subMs:   subMs,
		exact:   exact,
	}, nil
}

// IsValidRFC3339 reports whether value is a strict RFC 3339 timestamp with timezone.
func IsValidRFC3339(value string) bool {
	_, err := parseRFC3339Strict(value)
	return err == nil
}

// ParseRFC3339 strictly parses an RFC 3339 timestamp with timezone into UTC time.
func ParseRFC3339(value string) (time.Time, error) {
	parsed, err := parseRFC3339Strict(value)
	if err != nil {
		return time.Time{}, err
	}
	return parsed.exact, nil
}

// NormalizeRFC3339UTC parses an RFC 3339 timestamp with timezone and formats it as a fixed
// 3-digit millisecond UTC timestamp (2006-01-02T15:04:05.000Z), flooring sub-millisecond digits.
func NormalizeRFC3339UTC(value string) (string, error) {
	parsed, err := parseRFC3339Strict(value)
	if err != nil {
		return "", err
	}
	return FormatUTC(parsed.floorMs), nil
}

// FormatLowerBoundUTC converts an inclusive RFC 3339 lower bound (received_after) into
// the smallest stored fixed-millisecond UTC timestamp >= value.
// Any non-zero sub-millisecond fraction rounds up by 1ms and must remain within 0000..9999 UTC.
func FormatLowerBoundUTC(value string) (string, error) {
	parsed, err := parseRFC3339Strict(value)
	if err != nil {
		return "", err
	}
	bound := parsed.floorMs
	if parsed.subMs != "" {
		bound = bound.Add(time.Millisecond)
		if !isRepresentableUTCYear(bound) {
			return "", InvalidArgument(fmt.Sprintf("timestamp %q rounds above 9999-12-31T23:59:59.999Z", value))
		}
	}
	return FormatUTC(bound), nil
}

// FormatUpperBoundUTC converts an inclusive RFC 3339 upper bound (received_before) into
// the largest stored fixed-millisecond UTC timestamp <= value.
func FormatUpperBoundUTC(value string) (string, error) {
	parsed, err := parseRFC3339Strict(value)
	if err != nil {
		return "", err
	}
	return FormatUTC(parsed.floorMs), nil
}

// CompareRFC3339 compares two RFC 3339 timestamps with arbitrary sub-millisecond precision.
// Returns -1 if a < b, 0 if a == b, and +1 if a > b.
func CompareRFC3339(a, b string) (int, error) {
	pa, err := parseRFC3339Strict(a)
	if err != nil {
		return 0, err
	}
	pb, err := parseRFC3339Strict(b)
	if err != nil {
		return 0, err
	}
	if pa.floorMs.Before(pb.floorMs) {
		return -1, nil
	}
	if pa.floorMs.After(pb.floorMs) {
		return 1, nil
	}
	return strings.Compare(pa.subMs, pb.subMs), nil
}
