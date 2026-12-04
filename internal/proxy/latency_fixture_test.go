package proxy

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
)

var fixtureNonce atomic.Int64

func nextFixtureNonce() int { return int(fixtureNonce.Add(1)) }

func fixtureToolHeavyBody(t testing.TB, size, nonce int) []byte {
	t.Helper()
	var sb strings.Builder
	sb.WriteString(`{"model":"m","max_tokens":4096,"messages":[`)
	for seed := 0; sb.Len() < size; seed++ {
		if seed > 0 {
			sb.WriteByte(',')
		}
		content, _ := json.Marshal(grepShapedContent(seed, nonce))
		fmt.Fprintf(&sb, `{"role":"tool","tool_call_id":"call_%d","content":%s}`, seed, content)
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}

func grepShapedContent(seed, nonce int) string {
	var sb strings.Builder
	for i := 0; sb.Len() < 24<<10; i++ {
		fmt.Fprintf(&sb, "internal/proxy/fixture%04d.go:%d:func handler%04d(ctx context.Context) error { // nonce=%d\n",
			i%97, seed*1000+i, seed*1000+i, nonce)
	}
	return sb.String()
}

func fixtureJSStyleBody(t testing.TB, size, nonce int) []byte {
	t.Helper()
	segment := fmt.Sprintf(`<T> && a->b <div class=x>c</div> typescript<Integer> nonce=%d`, nonce)
	var sb strings.Builder
	sb.WriteString(`{"model":"m","max_tokens":4096,"messages":[{"role":"user","content":"`)
	for sb.Len() < size*9/10 {
		sb.WriteString(segment)
		sb.WriteByte(' ')
	}
	sb.WriteString(`"}`)
	for seed := 0; seed < 3; seed++ {
		content, _ := json.Marshal(grepShapedContent(seed, nonce))
		fmt.Fprintf(&sb, `,{"role":"tool","tool_call_id":"call_%d","content":%s}`, seed, content)
	}
	sb.WriteString(`]}`)
	return []byte(sb.String())
}
