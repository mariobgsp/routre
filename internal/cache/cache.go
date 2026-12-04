package cache

import (
	"bytes"
	"compress/gzip"
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mariobgsp/routre/internal/config"
)

type MissReason string

const (
	MissDisabled MissReason = "disabled"
	MissAbsent   MissReason = "absent"
	MissExpired  MissReason = "expired"
)

type Entry struct {
	Body             []byte
	ContentType      string
	PromptTokens     int64
	CompletionTokens int64
	SSE              bool
}

type Config struct {
	Enabled    bool  `json:"enabled"`
	MaxEntries int   `json:"max_entries"`
	TTLSeconds int64 `json:"ttl_seconds"`
	MaxBytes   int64 `json:"max_bytes"`
	SlidingTTL bool  `json:"sliding_ttl"`
}

func DefaultConfig() Config {
	return Config{Enabled: true, MaxEntries: 16384, TTLSeconds: 604800, MaxBytes: 128 << 20, SlidingTTL: true}
}

const MaxSingleEntryBytes = 8 << 20

type Cache struct {
	mu   sync.Mutex
	cfg  Config
	ll   *list.List
	m    map[string]*list.Element
	size int
}

type item struct {
	key string
	e   Entry
	exp time.Time
}

func New(cfg Config) *Cache {
	return &Cache{cfg: cfg, ll: list.New(), m: make(map[string]*list.Element)}
}

func (c *Cache) Reconfigure(cfg config.Config) { c.Update(FromConfig(cfg.Cache)) }

func FromConfig(c config.CacheConfig) Config {
	return Config{Enabled: c.Enabled, MaxEntries: c.MaxEntries, TTLSeconds: c.TTLSeconds,
		MaxBytes: c.MaxBytes, SlidingTTL: c.SlidingTTL}
}

func (c *Cache) Update(cfg Config) { c.mu.Lock(); c.cfg = cfg; c.mu.Unlock() }

func Key(body []byte) string { sum := sha256.Sum256(body); return hex.EncodeToString(sum[:]) }

func (c *Cache) Get(key string) (Entry, bool) { e, ok, _ := c.GetWithReason(key); return e, ok }

func (c *Cache) GetWithReason(key string) (Entry, bool, MissReason) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cfg.Enabled {
		return Entry{}, false, MissDisabled
	}
	el, ok := c.m[key]
	if !ok {
		return Entry{}, false, MissAbsent
	}
	it := el.Value.(*item)
	now := time.Now()
	if now.After(it.exp) {
		c.remove(el)
		return Entry{}, false, MissExpired
	}
	if c.cfg.SlidingTTL {
		it.exp = now.Add(time.Duration(c.cfg.TTLSeconds) * time.Second)
	}
	c.ll.MoveToFront(el)
	return it.e, true, ""
}

func (c *Cache) Put(key string, e Entry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cfg.Enabled || len(e.Body) > MaxSingleEntryBytes {
		return
	}
	now := time.Now()
	exp := now.Add(time.Duration(c.cfg.TTLSeconds) * time.Second)
	if el, ok := c.m[key]; ok {
		it := el.Value.(*item)
		c.size += len(e.Body) - len(it.e.Body)
		it.e, it.exp = e, exp
		c.ll.MoveToFront(el)
		return
	}
	c.m[key] = c.ll.PushFront(&item{key: key, e: e, exp: exp})
	c.size += len(e.Body)
	for c.ll.Len() > 0 && !now.Before(c.ll.Back().Value.(*item).exp) {
		c.remove(c.ll.Back())
	}
	for c.ll.Len() > c.cfg.MaxEntries || (c.cfg.MaxBytes > 0 && int64(c.size) > c.cfg.MaxBytes) {
		c.remove(c.ll.Back())
	}
}

func (c *Cache) SizeBytes() int { c.mu.Lock(); defer c.mu.Unlock(); return c.size }

func (c *Cache) Len() int { c.mu.Lock(); defer c.mu.Unlock(); return c.ll.Len() }

func (c *Cache) remove(el *list.Element) {
	it := el.Value.(*item)
	c.ll.Remove(el)
	delete(c.m, it.key)
	c.size -= len(it.e.Body)
}

type Record struct {
	Key              string
	Body             []byte
	ContentType      string
	PromptTokens     int64
	CompletionTokens int64
	SSE              bool
	TTL              time.Duration
}

func (c *Cache) Snapshot() []Record {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	out := make([]Record, 0, c.ll.Len())
	for el := c.ll.Front(); el != nil; el = el.Next() {
		it := el.Value.(*item)
		if !it.exp.After(now) {
			continue
		}
		out = append(out, Record{Key: it.key, Body: it.e.Body, ContentType: it.e.ContentType,
			PromptTokens: it.e.PromptTokens, CompletionTokens: it.e.CompletionTokens,
			SSE: it.e.SSE, TTL: it.exp.Sub(now)})
	}
	return out
}

func (c *Cache) Restore(recs []Record) (restored, skipped int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cfg.Enabled {
		return 0, len(recs)
	}
	now := time.Now()
	for _, r := range recs {
		if r.Key == "" || r.TTL <= 0 || len(r.Body) == 0 || len(r.Body) > MaxSingleEntryBytes {
			skipped++
			continue
		}
		if _, ok := c.m[r.Key]; ok {
			skipped++
			continue
		}
		c.m[r.Key] = c.ll.PushFront(&item{key: r.Key,
			e:   Entry{Body: r.Body, ContentType: r.ContentType, PromptTokens: r.PromptTokens, CompletionTokens: r.CompletionTokens, SSE: r.SSE},
			exp: now.Add(r.TTL)})
		c.size += len(r.Body)
		restored++
	}
	for c.ll.Len() > c.cfg.MaxEntries || (c.cfg.MaxBytes > 0 && int64(c.size) > c.cfg.MaxBytes) {
		c.remove(c.ll.Back())
	}
	return restored, skipped
}

func SaveFile(c *Cache, path string) error {
	recs := c.Snapshot()
	if len(recs) == 0 {
		return nil
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if err := json.NewEncoder(gz).Encode(recs); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func LoadFile(c *Cache, path string) (restored, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, 0, err
	}
	defer gz.Close()
	var recs []Record
	if err := json.NewDecoder(gz).Decode(&recs); err != nil {
		return 0, 0, err
	}
	restored, skipped = c.Restore(recs)
	return restored, skipped, nil
}
