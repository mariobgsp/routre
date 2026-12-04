package proxy

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
)

type streamUsage struct {
	prompt           int64
	completion       int64
	cacheRead        int64
	cacheCreation    int64
	captured         []byte
	captureTruncated bool
}

const usageCarryMax = 64 << 10

var reUsage = regexp.MustCompile(`"(prompt_tokens|input_tokens|completion_tokens|output_tokens|cached_tokens|cache_read_input_tokens|cachedContentTokenCount|cache_creation_input_tokens)":\s*(\d+)`)

type usageSniffer struct {
	r             io.Reader
	carry         []byte
	prompt        int64
	completion    int64
	cacheRead     int64
	cacheCreation int64
}

func newUsageSniffer(r io.Reader) *usageSniffer { return &usageSniffer{r: r} }
func (u *usageSniffer) Read(p []byte) (int, error) {
	n, err := u.r.Read(p)
	if n == 0 {
		return n, err
	}
	u.carry = append(u.carry, p[:n]...)
	if i := bytes.LastIndexByte(u.carry, '\n'); i >= 0 {
		chunk := u.carry[:i+1]
		if bytes.Contains(chunk, []byte("token")) || bytes.Contains(chunk, []byte("Token")) {
			u.scan(chunk)
		}
		u.carry = append(u.carry[:0], u.carry[i+1:]...)
	}
	if len(u.carry) > usageCarryMax {
		u.carry = nil
	}
	return n, err
}
func (u *usageSniffer) scan(b []byte) {
	for _, m := range reUsage.FindAllSubmatch(b, -1) {
		v, err := strconv.ParseInt(string(m[2]), 10, 64)
		if err != nil {
			continue
		}
		switch string(m[1]) {
		case "prompt_tokens", "input_tokens":
			u.prompt = v
		case "completion_tokens", "output_tokens":
			u.completion = v
		case "cached_tokens", "cache_read_input_tokens", "cachedContentTokenCount":
			u.cacheRead = v
		case "cache_creation_input_tokens":
			u.cacheCreation = v
		}
	}
}
func (u *usageSniffer) usage() streamUsage {
	return streamUsage{prompt: u.prompt, completion: u.completion, cacheRead: u.cacheRead, cacheCreation: u.cacheCreation}
}
func (u *usageSniffer) drainCarry() {
	if len(u.carry) > 0 {
		u.scan(u.carry)
		u.carry = nil
	}
}
