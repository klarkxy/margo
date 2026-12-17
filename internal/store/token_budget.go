package store

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

func ParseTokenCount(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	var mult int64 = 1
	switch s[len(s)-1] {
	case 'k', 'K':
		mult = 1_000
		s = s[:len(s)-1]
	case 'm', 'M':
		mult = 1_000_000
		s = s[:len(s)-1]
	case 'b', 'B':
		mult = 1_000_000_000
		s = s[:len(s)-1]
	}
	if s == "" {
		return 0, fmt.Errorf("invalid token count %q", raw)
	}
	if s[0] == '-' {
		return 0, fmt.Errorf("invalid token count %q: must not be negative", raw)
	}
	intRaw, fracRaw, hasDot := strings.Cut(s, ".")
	if hasDot {
		if mult == 1 {
			return 0, fmt.Errorf("invalid token count %q: fractional count requires a k/M/B suffix", raw)
		}
		if fracRaw == "" || strings.Contains(fracRaw, ".") {
			return 0, fmt.Errorf("invalid token count %q", raw)
		}
	}
	intDigits, err := cleanTokenDigits(intRaw, raw)
	if err != nil {
		return 0, err
	}
	fracDigits, err := cleanTokenDigits(fracRaw, raw)
	if err != nil {
		return 0, err
	}
	if intDigits == "" && fracDigits == "" {
		return 0, fmt.Errorf("invalid token count %q", raw)
	}
	var intVal int64
	if intDigits != "" {
		intVal, err = strconv.ParseInt(intDigits, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid token count %q: value overflows int64", raw)
		}
	}
	if intVal > math.MaxInt64/mult {
		return 0, fmt.Errorf("invalid token count %q: value overflows int64", raw)
	}
	total := intVal * mult
	if fracDigits != "" {
		var fracVal int64
		scale := mult
		for i := 0; i < len(fracDigits); i++ {
			digit := int64(fracDigits[i] - '0')
			if scale > 1 {
				scale /= 10
				fracVal += digit * scale
			} else {
				if digit >= 5 {
					fracVal++
				}
				break
			}
		}
		if total > math.MaxInt64-fracVal {
			return 0, fmt.Errorf("invalid token count %q: value overflows int64", raw)
		}
		total += fracVal
	}
	return total, nil
}

func cleanTokenDigits(part, raw string) (string, error) {
	if part == "" {
		return "", nil
	}
	var b strings.Builder
	b.Grow(len(part))
	prevSep := true
	for i := 0; i < len(part); i++ {
		c := part[i]
		switch {
		case c >= '0' && c <= '9':
			b.WriteByte(c)
			prevSep = false
		case c == ',' || c == '_':
			if prevSep || i == len(part)-1 {
				return "", fmt.Errorf("invalid token count %q", raw)
			}
			prevSep = true
		default:
			return "", fmt.Errorf("invalid token count %q", raw)
		}
	}
	return b.String(), nil
}

func FormatTokenCount(n int64) string {
	switch {
	case n == 0:
		return "0"
	case n >= 1_000_000_000:
		return formatScaledTokens(n, 1_000_000_000, "B")
	case n >= 1_000_000:
		return formatScaledTokens(n, 1_000_000, "M")
	case n >= 1_000:
		return formatScaledTokens(n, 1_000, "K")
	default:
		return strconv.FormatInt(n, 10)
	}
}

func formatScaledTokens(n, unit int64, suffix string) string {
	s := strconv.FormatFloat(float64(n)/float64(unit), 'f', 1, 64)
	return strings.TrimSuffix(s, ".0") + suffix
}
