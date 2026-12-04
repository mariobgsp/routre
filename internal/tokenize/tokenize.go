package tokenize

import (
	"strings"
	"sync/atomic"
)

const ExactLimit = 64 << 10

func CountCapped(text string) int64 {
	if len(text) <= ExactLimit {
		return int64(Count(text, KindOpenAI))
	}
	return int64(EstimateFast(text))
}
func EstimateFast(text string) int {
	if text == "" {
		return 0
	}
	n := len(text)/4 + strings.Count(text, "\n")/2
	if n < 1 {
		n = 1
	}
	return n
}
func ClampCount(text string) int64 {
	if len(text) <= ExactLimit {
		return int64(Count(text, KindOpenAI))
	}
	return int64(len(text)+2)/3 + 1
}

var countObserver atomic.Pointer[func(int)]

func SetCountObserver(fn func(int)) {
	if fn == nil {
		countObserver.Store(nil)
		return
	}
	countObserver.Store(&fn)
}
func Estimate(text string) int {
	if text == "" {
		return 0
	}
	var ascii, other, newlines int
	for _, r := range text {
		if r == '\n' {
			newlines++
		}
		if r < 0x80 {
			ascii++
		} else {
			other++
		}
	}
	t := ascii/4 + other + (newlines+1)/2
	if t < 1 {
		t = 1
	}
	return t
}
