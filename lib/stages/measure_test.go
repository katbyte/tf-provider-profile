package stages

import (
	"os"
	"path/filepath"
	"testing"
)

// a provider's own scratch directory counts toward the peak only when the command made it
func TestScratchSize(t *testing.T) { //nolint:paralleltest // swaps the package's providerScratch
	root := t.TempDir()
	write := func(p string, n int) {
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, make([]byte, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tmp := filepath.Join(root, "gotmp")
	write(filepath.Join(tmp, "a"), 10)
	write(filepath.Join(root, "terraform-aws-build-1", "cache", "x"), 100) // left by an interrupted run
	write(filepath.Join(root, "terraform-aws-build-2", "tmp", "y"), 1000)  // this run's

	old := providerScratch
	providerScratch = []string{filepath.Join(root, "terraform-aws-build-*")}
	t.Cleanup(func() { providerScratch = old })

	if got, want := scratchSize(tmp, map[string]bool{filepath.Join(root, "terraform-aws-build-1"): true}), int64(1010); got != want {
		t.Errorf("scratchSize = %d, want %d", got, want)
	}
}
