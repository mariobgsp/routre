package jsonx

import (
	"bytes"
	"encoding/json"
	"unicode/utf16"
	"unicode/utf8"
)

func ws(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}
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
func Skip(b []byte, i int) (int, bool) { return skip(b, i, 0) }
func skip(b []byte, i, depth int) (int, bool) {
	if depth > 512 {
		return i, false
	}
	i = ws(b, i)
	if i >= len(b) {
		return i, false
	}
	switch b[i] {
	case '"':
		_, _, n, ok := str(b, i)
		return n, ok
	case '{':
		return walk(b, i, '{', '}', depth+1, func([]byte, int, int) bool { return true })
	case '[':
		return walk(b, i, '[', ']', depth+1, func([]byte, int, int) bool { return true })
	default:
		start := i
		for i < len(b) && b[i] != ',' && b[i] != '}' && b[i] != ']' && b[i] != ' ' && b[i] != '\t' && b[i] != '\n' && b[i] != '\r' {
			i++
		}
		return i, json.Valid(b[start:i])
	}
}
func walk(b []byte, i int, open, close byte, depth int, fn func(key []byte, vs, ve int) bool) (int, bool) {
	i = ws(b, i)
	if i >= len(b) || b[i] != open {
		return i, false
	}
	i++
	for {
		i = ws(b, i)
		if i >= len(b) {
			return i, false
		}
		if b[i] == close {
			return i + 1, true
		}
		var key []byte
		if open == '{' {
			ks, ke, n, ok := str(b, i)
			if !ok {
				return i, false
			}
			key = b[ks:ke]
			i = ws(b, n)
			if i >= len(b) || b[i] != ':' {
				return i, false
			}
			i = ws(b, i+1)
		}
		vs := i
		ve, ok := skip(b, i, depth)
		if !ok || !fn(key, vs, ve) {
			return ve, ok
		}
		i = ws(b, ve)
		if i < len(b) && b[i] == ',' {
			i = ws(b, i+1)
			if i >= len(b) || b[i] == close {
				return i, false
			}
			continue
		}
		if i < len(b) && b[i] == close {
			return i + 1, true
		}
		return i, false
	}
}
func Object(b []byte, i int, fn func(key []byte, vs, ve int) bool) (int, bool) {
	return walk(b, i, '{', '}', 0, fn)
}
func Array(b []byte, i int, fn func(vs, ve int) bool) (int, bool) {
	return walk(b, i, '[', ']', 0, func(_ []byte, vs, ve int) bool { return fn(vs, ve) })
}
func hex4(b []byte, i int) (rune, bool) {
	if i+4 > len(b) {
		return 0, false
	}
	var r rune
	for k := i; k < i+4; k++ {
		c := b[k]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		case c >= 'A' && c <= 'F':
			d = c - 'A' + 10
		default:
			return 0, false
		}
		r = r<<4 | rune(d)
	}
	return r, true
}

var unesc = [256]byte{'"': '"', '\\': '\\', '/': '/', 'n': '\n', 't': '\t', 'r': '\r', 'b': '\b', 'f': '\f'}

func Unescape(raw []byte, dst []byte) []byte {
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
		if raw[i] == 'u' {
			r, ok := hex4(raw, i+1)
			if !ok {
				dst = utf8.AppendRune(dst, utf8.RuneError)
			} else {
				i += 4
				if r >= 0xD800 && r <= 0xDBFF && i+6 < len(raw) && raw[i+1] == '\\' && raw[i+2] == 'u' {
					if r2, ok2 := hex4(raw, i+3); ok2 && r2 >= 0xDC00 && r2 <= 0xDFFF {
						dst = utf8.AppendRune(dst, utf16.DecodeRune(r, r2))
						i += 6
					} else {
						dst = utf8.AppendRune(dst, r)
					}
				} else {
					dst = utf8.AppendRune(dst, r)
				}
			}
		} else if c := unesc[raw[i]]; c != 0 {
			dst = append(dst, c)
		} else {
			dst = append(dst, raw[i])
		}
		i++
	}
	return dst
}
func Unquote(b []byte, i int) (string, int, bool) {
	s, e, n, ok := str(b, i)
	if !ok {
		return "", i, false
	}
	return string(Unescape(b[s:e], nil)), n, true
}

var esc = [256]string{'"': `\"`, '\\': `\\`, '\n': `\n`, '\r': `\r`, '\t': `\t`}

func AppendString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		if e := esc[c]; e != "" {
			dst = append(dst, e...)
		} else if c < 0x20 {
			const h = "0123456789abcdef"
			dst = append(dst, '\\', 'u', '0', '0', h[c>>4], h[c&15])
		} else {
			dst = append(dst, c)
		}
	}
	return append(dst, '"')
}
func Field(b []byte, key string) (int, int, bool) {
	vs, ve, ok := 0, 0, false
	Object(b, 0, func(k []byte, s, e int) bool {
		if ok = string(k) == key; ok {
			vs, ve = s, e
		}
		return !ok
	})
	return vs, ve, ok
}
func StringField(b []byte, key string) string {
	vs, _, ok := Field(b, key)
	if !ok || vs >= len(b) || b[vs] != '"' {
		return ""
	}
	s, _, _ := Unquote(b, vs)
	return s
}
func Model(b []byte) string { return StringField(b, "model") }
func Stream(b []byte) bool {
	if bytes.IndexByte(b, '"') < 0 || !bytes.Contains(b, []byte(`"stream"`)) {
		return false
	}
	vs, ve, ok := Field(b, "stream")
	return ok && bytes.Equal(bytes.TrimSpace(b[vs:ve]), []byte("true"))
}
