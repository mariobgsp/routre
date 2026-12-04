package proxy

import (
	"github.com/mariobgsp/routre/internal/cache"
	"github.com/mariobgsp/routre/internal/jsonx"
	"github.com/mariobgsp/routre/internal/rtk"
)

// cacheKeyVersion prefixes every cache key. Bumping it invalidates persisted
// entries explicitly instead of silently dropping to a 0% hit ratio.
const cacheKeyVersion = "v3:"

// envelope holds the per-request body state: the bytes to send upstream, the
// requested model, and the exact-match cache key. It never decodes the body
// into a document; RTK splices the few strings it rewrites and the key is a
// hash of the resulting bytes.
type envelope struct {
	body       []byte
	requested  string
	key        string
	rtkSaved   int
	rtkChanged bool
	rtkPartial bool
}

func newEnvelope(raw []byte) *envelope {
	return &envelope{body: raw, requested: jsonx.Model(raw)}
}

func (e *envelope) applyRTK(r *rtk.RTK) bool {
	out, changed, saved, partial := r.ApplyBody(e.body)
	if changed {
		e.body = out
	}
	e.rtkChanged = e.rtkChanged || changed
	e.rtkSaved += saved
	e.rtkPartial = e.rtkPartial || partial
	return changed
}

func (e *envelope) finish(_ bool) {
	e.key = cacheKeyVersion + cache.Key(e.body)
}

// orderPrompt is retained for source compatibility; prefix ordering was
// dropped with the canonical-key path (it required the full document).
func (e *envelope) orderPrompt() bool { return false }
