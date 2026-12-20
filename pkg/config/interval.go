package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// ParseInterval reads a time interval as the reference's settings take one: a
// number with a unit -- s, m, h, d or w, or any start of their words (secs,
// seconds, mins, minutes, hours, days, weeks), a space allowed before it --
// and, here also, a bare number as seconds. Milliseconds are taken when they
// make whole seconds. There is no month and no year. "" is 0.
func ParseInterval(v string) (time.Duration, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, nil
	}
	i := 0
	for i < len(v) && v[i] >= '0' && v[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid time interval %q", v)
	}
	n, err := strconv.ParseUint(v[:i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("time interval %q is too large", v)
	}
	unit := strings.ToLower(strings.TrimLeft(v[i:], " "))
	var mult uint64
	switch {
	case unit == "":
		mult = 1
	case startOf(unit, "secs", "seconds"):
		mult = 1
	case startOf(unit, "mins", "minutes"): // before msecs: a bare "m" is minutes
		mult = 60
	case startOf(unit, "msecs", "mseconds", "millisecs", "milliseconds"):
		if n%1000 != 0 {
			return 0, fmt.Errorf("time interval %q is not whole seconds", v)
		}
		n, mult = n/1000, 1
	case startOf(unit, "hours"):
		mult = 60 * 60
	case startOf(unit, "days"):
		mult = 24 * 60 * 60
	case startOf(unit, "weeks"):
		mult = 7 * 24 * 60 * 60
	default:
		return 0, fmt.Errorf("invalid time interval %q: the units are s, m, h, d and w", v)
	}
	if n > math.MaxUint32/mult {
		return 0, fmt.Errorf("time interval %q is too large", v)
	}
	return time.Duration(n*mult) * time.Second, nil
}

// startOf reports unit as the start of one of words.
func startOf(unit string, words ...string) bool {
	for _, w := range words {
		if strings.HasPrefix(w, unit) {
			return true
		}
	}
	return false
}
