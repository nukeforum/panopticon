package core

import (
	"regexp"
	"strconv"
)

// DefaultInterval is the fallback collection interval in seconds.
const DefaultInterval = 600

var intervalRe = regexp.MustCompile(`^([0-9]+)([smh]?)$`)

// ParseInterval mirrors parse_interval: raw seconds, or a suffixed value
// (30s / 10m / 1h), clamped to [60,3600], defaulting to 600 on empty/garbage.
func ParseInterval(raw string) int {
	if raw == "" {
		return DefaultInterval
	}
	m := intervalRe.FindStringSubmatch(raw)
	var secs int
	if m == nil {
		secs = DefaultInterval
	} else {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "m":
			secs = n * 60
		case "h":
			secs = n * 3600
		default:
			secs = n
		}
	}
	if secs < 60 {
		secs = 60
	}
	if secs > 3600 {
		secs = 3600
	}
	return secs
}
