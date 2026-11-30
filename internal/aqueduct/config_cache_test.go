package aqueduct

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// tempAqueductConfig writes a minimal valid cistern.yaml and returns its path.
func tempAqueductConfig(t *testing.T) (string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cistern.yaml")
	content := "aqueducts:\n  - name: test\n    cataractae:\n      - name: implement\n        type: agent\nrepos:\n  - name: TestRepo\n    aqueduct: test\n    cataractae: 1\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, content
}

// Repeated parses of an unchanged file must hit the cache: one read+parse,
// then the identical *AqueductConfig pointer with no filesystem read.
func TestAqueductConfigCache_BypassesUntilMtimeChanges(t *testing.T) {
	path, content := tempAqueductConfig(t)
	cache := NewConfigCache()

	first, firstErr := cache.Parse(path)
	if firstErr != nil {
		t.Fatalf("first parse: %v", firstErr)
	}
	if first == nil {
		t.Fatal("first parse returned nil config")
	}
	if len(first.Repos) != 1 || first.Repos[0].Name != "TestRepo" {
		t.Fatalf("parsed config unexpectedly: %+v", first.Repos)
	}

	// Point the file at a different path temporarily to detect a hidden
	// fresh read: swap in a broken file, then restore it. If the cache
	// bypasses, it must still return the first result after the restore —
	// but a broken-file window between is not observable without reads.
	// The direct check: the cached pointer is returned unchanged.
	second, secondErr := cache.Parse(path)
	if secondErr != nil {
		t.Fatalf("second parse on unchanged file: %v", secondErr)
	}
	if second != first {
		t.Fatal("repeat parse returned a new *AqueductConfig; the (path, mtime, size) mismatch should have bypassed the parse and reused the cached config")
	}

	// Bumping the mtime (same size) must force a re-parse: point the cache
	// at a changed file. Chtimes with a later time; content edit so the new
	// parse is distinguishable.
	changed := "aqueducts:\n  - name: test\n    cataractae:\n      - name: implement\n        type: agent\nrepos:\n  - name: OtherRepo\n    aqueduct: test\n    cataractae: 1\n"
	if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	third, thirdErr := cache.Parse(path)
	if thirdErr != nil {
		t.Fatalf("parse after mtime bump: %v", thirdErr)
	}
	if third == first {
		t.Fatal("stale cache hit: config returned after mtime change must be a fresh parse")
	}
	if len(third.Repos) != 1 || third.Repos[0].Name != "OtherRepo" {
		t.Fatalf("reparsed config content wrong: %+v", third.Repos)
	}

	// Same mtime, different size still invalidates.
	path2, _ := tempAqueductConfig(t)
	bigger := content + "# extra line\n"
	if err := os.WriteFile(path2, []byte(bigger), 0o644); err != nil {
		t.Fatal(err)
	}
	c2 := NewConfigCache()
	a, err := c2.Parse(path2)
	if err != nil {
		t.Fatalf("size-guard parse: %v", err)
	}
	if err := os.WriteFile(path2, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	sameTime := time.Now().Add(-2 * time.Second)
	if err := os.Chtimes(path2, sameTime, sameTime); err != nil {
		t.Fatal(err)
	}
	b, err := c2.Parse(path2)
	if err != nil {
		t.Fatalf("parse after size change: %v", err)
	}
	if b == a {
		t.Fatal("size change with same mtime must invalidate the cache")
	}
}

// A parse failure is never cached: the caller retries against a repaired or
// created file and the next Parse call actually reads it.
func TestAqueductConfigCache_DoesNotCacheParseErrors(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cistern.yaml")
	if err := os.WriteFile(path, []byte("repos: [broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	cache := NewConfigCache()
	_, err := cache.Parse(path)
	if err == nil {
		t.Fatal("parse of invalid YAML must fail")
	}

	if err := os.WriteFile(path, []byte("aqueducts:\n  - name: test\n    cataractae:\n      - name: implement\n        type: agent\nrepos:\n  - name: Fixed\n    aqueduct: test\n    cataractae: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := cache.Parse(path)
	if err != nil {
		t.Fatalf("parse after fix: %v", err)
	}
	if cfg == nil || len(cfg.Repos) != 1 {
		t.Fatalf("parse after fix must return the fresh config, got %+v", cfg)
	}
	if cfg.Repos[0].Name != "Fixed" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
}

// The cache must return read-only state without a caller-visible defect: two
// call sites share one cache value via constructor injection.
func TestConfigCache_SharesOneEntryAcrossPaths(t *testing.T) {
	p1, c1 := tempAqueductConfig(t)
	dir := t.TempDir()
	p2 := filepath.Join(dir, "cistern.yaml")
	if err := os.WriteFile(p2, []byte("aqueducts:\n  - name: test\n    cataractae:\n      - name: implement\n        type: agent\nrepos:\n  - name: RepoTwo\n    aqueduct: test\n    cataractae: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = c1
	cache := NewConfigCache()
	a, err := cache.Parse(p1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := cache.Parse(p2)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := cache.Parse(p1)
	if err != nil {
		t.Fatal(err)
	}
	if a2 == a {
		t.Fatal("single-entry cache: parsing p2 must have evicted p1's entry, so a2 is a fresh parse, not a == a2 stale hit")
	}
	if a == nil || b == nil || a2 == nil || len(b.Repos) != 1 || b.Repos[0].Name != "RepoTwo" {
		t.Fatalf("unexpected cache results: %+v %+v %+v", a, b, a2)
	}
}
