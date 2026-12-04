package proxy

import (
	"bytes"
	"strings"
	"testing"

	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/rtk"
)

func TestEnvelopeKeyIsBodyHash(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]}`)
	env := newEnvelope(body)
	env.finish(false)
	if want := cacheKeyVersion + cache.Key(body); env.key != want {
		t.Fatalf("key = %q, want hash of the exact body %q", env.key, want)
	}
	if env.requested != "m" {
		t.Fatalf("requested = %q, want m", env.requested)
	}
}

func TestEnvelopeRTKNeverGrows(t *testing.T) {
	raw := fixtureJSStyleBody(t, 256<<10, nextFixtureNonce())
	env := newEnvelope(raw)
	if !env.applyRTK(rtk.New(rtk.DefaultConfig())) {
		t.Fatal("RTK did not fire on the JS-style fixture")
	}
	if len(env.body) > len(raw) {
		t.Fatalf("envelope grew the body: %d > %d", len(env.body), len(raw))
	}
	if env.rtkSaved <= 0 {
		t.Fatalf("rtkSaved = %d, want > 0", env.rtkSaved)
	}
}

func TestEnvelopeMalformedFallsBackToBytes(t *testing.T) {
	raw := []byte(`{"model":`)
	env := newEnvelope(raw)
	env.applyRTK(rtk.New(rtk.DefaultConfig()))
	env.finish(true)
	if !bytes.Equal(env.body, raw) {
		t.Fatalf("malformed body changed: %q", env.body)
	}
	if !strings.HasPrefix(env.key, cacheKeyVersion) {
		t.Fatalf("key %q missing version prefix", env.key)
	}
}
