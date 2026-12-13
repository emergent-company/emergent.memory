package mcp

import (
	"bytes"
	"context"
	"testing"
)

// TestRunFileBodyCacheBoundedByBytes pins the #1891 bound: the contents-API body
// memo holds at most maxFileBytes and evicts the least recently used body, so an
// attacker-controlled pull request with many large withheld files cannot grow the
// run's memory without limit.
func TestRunFileBodyCacheBoundedByBytes(t *testing.T) {
	c := NewToolResultCache()
	c.maxFileBytes = 8
	ctx := ContextWithToolResultCache(context.Background(), c)

	CacheRunFileBody(ctx, "a", bytes.Repeat([]byte("a"), 4))
	CacheRunFileBody(ctx, "b", bytes.Repeat([]byte("b"), 4))
	if c.fileBytes != 8 || len(c.fileBodies) != 2 {
		t.Fatalf("after two bodies: bytes=%d entries=%d, want 8/2", c.fileBytes, len(c.fileBodies))
	}

	// Touch "a" so "b" becomes the least recently used body.
	if _, ok := RunCachedFileBody(ctx, "a"); !ok {
		t.Fatal("expected a hit for a")
	}

	CacheRunFileBody(ctx, "c", bytes.Repeat([]byte("c"), 4))
	if c.fileBytes > c.maxFileBytes {
		t.Fatalf("retained bytes = %d, want at most %d", c.fileBytes, c.maxFileBytes)
	}
	if _, ok := RunCachedFileBody(ctx, "b"); ok {
		t.Fatal("the least recently used body must be evicted")
	}
	if _, ok := RunCachedFileBody(ctx, "a"); !ok {
		t.Fatal("a recently used body must survive eviction")
	}
	if got, ok := RunCachedFileBody(ctx, "c"); !ok || len(got) != 4 {
		t.Fatal("the newest body must be retained")
	}
}

// TestRunFileBodyCacheRejectsOversizeBody pins that a body larger than the whole
// bound is not retained, mirroring ToolResultCache.put (a re-download is cheap
// compared with unbounded retention).
func TestRunFileBodyCacheRejectsOversizeBody(t *testing.T) {
	c := NewToolResultCache()
	c.maxFileBytes = 8
	ctx := ContextWithToolResultCache(context.Background(), c)

	CacheRunFileBody(ctx, "big", bytes.Repeat([]byte("x"), 9))
	if _, ok := RunCachedFileBody(ctx, "big"); ok {
		t.Fatal("an oversize body must not be retained")
	}
	if c.fileBytes != 0 {
		t.Fatalf("retained bytes = %d, want 0", c.fileBytes)
	}

	CacheRunFileBody(ctx, "fit", bytes.Repeat([]byte("x"), 8))
	if _, ok := RunCachedFileBody(ctx, "fit"); !ok {
		t.Fatal("a body exactly at the bound must be retained")
	}
}

// TestRunFileBodyCacheDefaultBoundIsFinite pins that a freshly constructed run
// cache bounds the body memo and that the bound can hold a maximum-size
// contents-API read, so a resumed read of one large file is never thrashing.
func TestRunFileBodyCacheDefaultBoundIsFinite(t *testing.T) {
	c := NewToolResultCache()
	if c.maxFileBytes <= 0 {
		t.Fatalf("maxFileBytes = %d, want a finite positive bound", c.maxFileBytes)
	}
	const contentsAPIReadBound = 16 << 20
	if c.maxFileBytes < contentsAPIReadBound {
		t.Fatalf("maxFileBytes = %d, want at least the %d-byte contents-API read bound", c.maxFileBytes, contentsAPIReadBound)
	}
}

// TestRunFileBodyCacheWithoutRunCache pins that a body is never cached outside a
// run: evidence and bodies are run-scoped state, never a process-wide default.
func TestRunFileBodyCacheWithoutRunCache(t *testing.T) {
	ctx := context.Background()
	CacheRunFileBody(ctx, "a", []byte("body"))
	if _, ok := RunCachedFileBody(ctx, "a"); ok {
		t.Fatal("a body must not be cached without a run cache")
	}
	CacheRunFileBody(ctx, "", []byte("body"))
	CacheRunFileBody(ContextWithNewToolResultCache(ctx), "empty", nil)
}
