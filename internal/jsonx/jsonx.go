// Package jsonx is a small zero-allocation JSON scanner for the request hot
// path. It finds top-level fields and value spans without building a document,
// which is what encoding/json's map decode costs most on a 1 MiB body.
package jsonx

import "bytes"

func ws(b []byte, i int) int {
	for i < len(b) {
		switch b[i] {
		case ' ', '\t', '\n', '\r':
			i++
		default:
			return i
		}
	}
	return i
}

// str returns the contents of the JSON string starting at i (b[i] must be '"'),
// exclusive of the quotes, plus the index just past the closing quote.
func str(b []byte, i int) (int, int, int, bool) {
	if i >= len(b) || b[i] != '"' {
		return 0, 0, i, false
	}
	j := i + 1
	for {
		q := bytes.IndexByte(b[j:], '"')
		if q < 0 {
			return 0, 0, i, false
		}
		at := j + q
		bs := 0
		for k := at - 1; k > i && b[k] == '\\'; k-- {
			bs++
		}
		if bs%2 == 0 {
			return i + 1, at, at + 1, true
		}
		j = at + 1
	}
}

// Skip returns the index just past the JSON value starting at i.
func Skip(b []byte, i int) (int, bool) {
	i = ws(b, i)
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		_, _, n, ok := str(b, i)
		return n, ok
	case '{', '[':
		depth := 0
		for i < len(b) {
			switch b[i] {
			case '"':
				_, _, n, ok := str(b, i)
				if !ok {
					return i, false
				}
				i = n
				continue
			case '{', '[':
				depth++
			case '}', ']':
				depth--
				if depth == 0 {
					return i + 1, true
				}
			}
			i++
		}
		return i, false
	default:
		for i < len(b) {
			switch b[i] {
			case ',', '}', ']', ' ', '\t', '\n', '\r':
				return i, true
			}
			i++
		}
		return i, true
	}
}

// Object walks the object at i, calling fn for each key with its raw value
// span. Keys are passed raw (JSON escapes intact); comparing them to ASCII
// literals is exact for every key this gateway looks at. Returning false from
// fn stops the walk but keeps the parse result.
func Object(b []byte, i int, fn func(key []byte, vs, ve int) bool) (int, bool) {
	i = ws(b, i)
	if i >= len(b) || b[i] != '{' {
		return i, false
	}
	i++
	for {
		i = ws(b, i)
		if i >= len(b) {
			return i, false
		}
		if b[i] == '}' {
			return i + 1, true
		}
		ks, ke, n, ok := str(b, i)
		if !ok {
			return i, false
		}
		i = ws(b, n)
		if i >= len(b) || b[i] != ':' {
			return i, false
		}
		i = ws(b, i+1)
		vs := i
		ve, ok := Skip(b, i)
		if !ok || !fn(b[ks:ke], vs, ve) {
			return ve, ok
		}
		i = ws(b, ve)
		if i < len(b) && b[i] == ',' {
			i++
			continue
		}
		if i < len(b) && b[i] == '}' {
			return i + 1, true
		}
		return i, false
	}
}

// Array walks the array at i, calling fn for each element's raw value span.
func Array(b []byte, i int, fn func(vs, ve int) bool) (int, bool) {
	i = ws(b, i)
	if i >= len(b) || b[i] != '[' {
		return i, false
	}
	i++
	for {
		i = ws(b, i)
		if i >= len(b) {
			return i, false
		}
		if b[i] == ']' {
			return i + 1, true
		}
		vs := i
		ve, ok := Skip(b, i)
		if !ok || !fn(vs, ve) {
			return ve, ok
		}
		i = ws(b, ve)
		if i < len(b) && b[i] == ',' {
			i++
			continue
		}
		if i < len(b) && b[i] == ']' {
			return i + 1, true
		}
		return i, false
	}
}

// Unescape appends the decoded contents of a raw JSON string (quotes already
// stripped) to dst.
func Unescape(raw []byte, dst []byte) []byte {
	if cap(dst) < len(raw) {
		dst = make([]byte, 0, len(raw))
	}
	dst = dst[:0]
	for i := 0; i < len(raw); {
		j := bytes.IndexByte(raw[i:], '\\')
		if j < 0 {
			return append(dst, raw[i:]...)
		}
		dst = append(dst, raw[i:i+j]...)
		i += j
		if i+1 >= len(raw) {
			return append(dst, raw[i:]...)
		}
		i++
		switch raw[i] {
		case '"', '\\', '/':
			dst = append(dst, raw[i])
		case 'n':
			dst = append(dst, '\n')
		case 't':
			dst = append(dst, '\t')
		case 'r':
			dst = append(dst, '\r')
		case 'b':
			dst = append(dst, '\b')
		case 'f':
			dst = append(dst, '\f')
		case 'u':
			if i+4 < len(raw) {
				var r rune
				ok := true
				for k := i + 1; k <= i+4; k++ {
					r <<= 4
					switch c := raw[k]; {
					case c >= '0' && c <= '9':
						r |= rune(c - '0')
					case c >= 'a' && c <= 'f':
						r |= rune(c-'a') + 10
					case c >= 'A' && c <= 'F':
						r |= rune(c-'A') + 10
					default:
						ok = false
					}
				}
				if ok {
					dst = append(dst, string(r)...)
				}
				i += 4
			}
		default:
			dst = append(dst, raw[i])
		}
		i++
	}
	return dst
}

// Unquote decodes one raw JSON string value including its quotes.
func Unquote(b []byte, i int) (string, int, bool) {
	s, e, n, ok := str(b, i)
	if !ok {
		return "", i, false
	}
	return string(Unescape(b[s:e], nil)), n, true
}

// AppendString appends s as a JSON string literal.
func AppendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"', '\\':
			dst = append(dst, '\\', c)
		case '\n':
			dst = append(dst, '\\', 'n')
		case '\r':
			dst = append(dst, '\\', 'r')
		case '\t':
			dst = append(dst, '\\', 't')
		default:
			if c < 0x20 {
				const hex = "0123456789abcdef"
				dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
			} else {
				dst = append(dst, c)
			}
		}
	}
	return append(dst, '"')
}

// Field returns the raw value span of a top-level object field.
func Field(b []byte, key string) (int, int, bool) {
	var vs, ve int
	found := false
	_, ok := Object(b, 0, func(k []byte, s, e int) bool {
		if string(k) == key {
			vs, ve, found = s, e, true
			return false
		}
		return true
	})
	return vs, ve, ok && found
}

// StringField returns a decoded top-level string field.
func StringField(b []byte, key string) string {
	vs, _, ok := Field(b, key)
	if !ok || vs >= len(b) || b[vs] != '"' {
		return ""
	}
	s, _, ok := Unquote(b, vs)
	if !ok {
		return ""
	}
	return s
}

// Model returns the requested model from a request body, or "".
func Model(b []byte) string { return StringField(b, "model") }

// Stream reports whether a top-level "stream" field is true.
func Stream(b []byte) bool {
	if bytes.IndexByte(b, '"') < 0 || !bytes.Contains(b, []byte(`"stream"`)) {
		return false
	}
	vs, ve, ok := Field(b, "stream")
	if !ok {
		return false
	}
	return bytes.Equal(bytes.TrimSpace(b[vs:ve]), []byte("true"))
}
