//go:build fts5

package distill

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pieteams/piekbs/internal/kb"
)

// fakeDistillFile replaces DistillFile and writes a fake source-note to signal "distillation succeeded".
// This test uses the real queue but a fake distill function to avoid real LLM calls.
// worker.go injects through the distillFn parameter; tests pass fakeDistillFile.
func fakeDistillFile(config Config, rawPath, kbRoot string, _ kb.Embedder) error {
	rawDir := filepath.Join(kbRoot, "raw")
	rel, _ := filepath.Rel(rawDir, rawPath)
	notePath := filepath.Join(kbRoot, "wiki", "source-notes", rel)
	if err := os.MkdirAll(filepath.Dir(notePath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(notePath, []byte("# fake note\n"), 0o644)
}

func TestRunWorkersProcessesQueue(t *testing.T) {
	dir := t.TempDir()
	rawDir := filepath.Join(dir, "raw")
	os.MkdirAll(rawDir, 0o755)

	// Write 2 raw files
	for _, name := range []string{"a.md", "b.md"} {
		os.WriteFile(filepath.Join(rawDir, name), []byte("# "+name), 0o644)
	}

	db, err := kb.OpenDB(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	Enqueue(db, dir)

	cfg := Config{BaseURL: "fake", Token: "fake", Model: "fake"}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Inject fakeDistillFile with 1 worker
	runWorkersWithFn(ctx, cfg, dir, 1, fakeDistillFile)

	// Wait for the queue to drain
	deadline := time.Now().Add(4 * time.Second)
	// MarkDone now deletes rows, so wait until queue is empty (both processed).
	for time.Now().Before(deadline) {
		stats, _ := Stats(db)
		if stats["pending"] == 0 && stats["processing"] == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}

	stats, _ := Stats(db)
	if stats["pending"] != 0 || stats["processing"] != 0 {
		t.Errorf("expected queue empty after processing, got %+v", stats)
	}
}
