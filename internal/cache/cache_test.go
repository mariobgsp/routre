package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mariobgsp/routre/internal/config"
)

func newTest(t *testing.T, entries int, ttl int64) *Cache {
	return New(Config{Enabled: true, MaxEntries: entries, TTLSeconds: ttl, MaxBytes: 1 << 20, SlidingTTL: true})
}

func expire(c *Cache, key string) {
	c.mu.Lock()
	c.m[key].Value.(*item).exp = time.Now().Add(-time.Second)
	c.mu.Unlock()
}

func TestGetPutAndMissReasons(t *testing.T) {
	c := newTest(t, 8, 3600)
	if _, ok, r := c.GetWithReason("k"); ok || r != MissAbsent {
		t.Fatalf("absent: ok=%v reason=%q", ok, r)
	}
	c.Put("k", Entry{Body: []byte("body"), ContentType: "application/json", PromptTokens: 3})
	if e, ok, r := c.GetWithReason("k"); !ok || r != "" || string(e.Body) != "body" || e.PromptTokens != 3 {
		t.Fatalf("hit: %+v ok=%v reason=%q", e, ok, r)
	}
	expire(c, "k")
	if _, ok, r := c.GetWithReason("k"); ok || r != MissExpired || c.Len() != 0 {
		t.Fatalf("expired: ok=%v reason=%q len=%d", ok, r, c.Len())
	}
}

func TestLRUAndByteCap(t *testing.T) {
	c := New(Config{Enabled: true, MaxEntries: 2, TTLSeconds: 3600})
	for _, k := range []string{"a", "b"} {
		c.Put(k, Entry{Body: []byte(k)})
	}
	c.Get("a")
	c.Put("c", Entry{Body: []byte("c")})
	_, a := c.Get("a")
	_, b := c.Get("b")
	_, cc := c.Get("c")
	if !a || b || !cc {
		t.Fatalf("LRU: a=%v b=%v c=%v", a, b, cc)
	}
	bc := New(Config{Enabled: true, MaxEntries: 100, TTLSeconds: 3600, MaxBytes: 10})
	bc.Put("a", Entry{Body: []byte("aaaaaa")})
	bc.Put("b", Entry{Body: []byte("bbbbb")})
	if _, ok := bc.Get("a"); ok || bc.SizeBytes() != 5 || bc.Len() != 1 {
		t.Fatalf("byte cap: a=%v size=%d len=%d", ok, bc.SizeBytes(), bc.Len())
	}
}

func TestKeyAndConfig(t *testing.T) {
	if Key([]byte("x")) != Key([]byte("x")) || Key([]byte("x")) == Key([]byte("y")) {
		t.Fatal("key must be deterministic and distinct")
	}
	cfg := FromConfig(config.CacheConfig{Enabled: true, MaxEntries: 9, TTLSeconds: 10, MaxBytes: 11, SlidingTTL: true})
	if !cfg.Enabled || cfg.MaxEntries != 9 || cfg.TTLSeconds != 10 || cfg.MaxBytes != 11 || !cfg.SlidingTTL {
		t.Fatalf("FromConfig = %+v", cfg)
	}
}

func TestPersistence(t *testing.T) {
	src := newTest(t, 10, 3600)
	src.Put("k1", Entry{Body: []byte("one"), ContentType: "application/json", PromptTokens: 3})
	src.Put("k2", Entry{Body: []byte("two"), ContentType: "text/event-stream", SSE: true})
	expire(src, "k2")
	snap := src.Snapshot()
	if len(snap) != 1 || snap[0].Key != "k1" || snap[0].TTL <= 0 {
		t.Fatalf("snapshot = %+v", snap)
	}

	dst := newTest(t, 10, 3600)
	if restored, skipped := dst.Restore([]Record{
		{Key: "expired", Body: []byte("x"), TTL: -time.Second},
		{Key: "empty", TTL: time.Minute},
		{Key: "huge", Body: make([]byte, MaxSingleEntryBytes+1), TTL: time.Minute},
		{Key: "good", Body: []byte("ok"), TTL: time.Minute},
	}); restored != 1 || skipped != 3 {
		t.Fatalf("restore = %d/%d", restored, skipped)
	}
	if restored, _ := dst.Restore(snap); restored != 1 {
		t.Fatal("snapshot restore failed")
	}
	if e, ok := dst.Get("k1"); !ok || string(e.Body) != "one" || e.PromptTokens != 3 {
		t.Fatalf("k1 = %+v ok=%v", e, ok)
	}

	path := filepath.Join(t.TempDir(), "cache.gz")
	fileSrc := newTest(t, 10, 3600)
	fileSrc.Put("k", Entry{Body: []byte("body"), ContentType: "application/json", PromptTokens: 7, SSE: true})
	if err := SaveFile(fileSrc, path); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stat = %v %v", info, err)
	}
	fileDst := newTest(t, 10, 3600)
	if restored, skipped, err := LoadFile(fileDst, path); err != nil || restored != 1 || skipped != 0 {
		t.Fatalf("LoadFile = %d/%d %v", restored, skipped, err)
	}
	if e, ok := fileDst.Get("k"); !ok || string(e.Body) != "body" || !e.SSE || e.PromptTokens != 7 {
		t.Fatalf("loaded = %+v ok=%v", e, ok)
	}
}
