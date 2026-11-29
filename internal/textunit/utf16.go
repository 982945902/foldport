// Package textunit measures model-visible bounds in UTF-16 units, as the Bili wire contract does.
package textunit

import "unicode/utf8"

func width(r rune) int {
	if r > 0xffff {
		return 2
	}
	return 1
}

func Len(s string) int {
	n := 0
	for _, r := range s {
		n += width(r)
	}
	return n
}

// End and Start return UTF-8 byte boundaries without splitting a surrogate pair.
func End(s string, start, units int) int {
	for start < len(s) && units > 0 {
		r, size := utf8.DecodeRuneInString(s[start:])
		units -= width(r)
		if units < 0 {
			break
		}
		start += size
	}
	return start
}

func Start(s string, end, units int) int {
	for end > 0 && units > 0 {
		r, size := utf8.DecodeLastRuneInString(s[:end])
		units -= width(r)
		if units < 0 {
			break
		}
		end -= size
	}
	return end
}

func Prefix(s string, units int) string {
	if len(s) <= units {
		return s
	}
	return s[:End(s, 0, units)]
}
