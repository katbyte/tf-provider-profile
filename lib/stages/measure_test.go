package stages

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// a command that exits by itself is a measurement however it fails; one killed or out of time is not
func TestInterrupted(t *testing.T) {
	t.Parallel()

	run := func(ctx context.Context, script string) error {
		return exec.CommandContext(ctx, "sh", "-c", script).Run()
	}
	ctx := t.Context()
	if err := interrupted(ctx, run(ctx, "exit 2")); err != nil {
		t.Errorf("failing exit: %v, want nil", err)
	}
	if err := interrupted(ctx, run(ctx, "kill -9 $$")); err == nil {
		t.Error("killed by a signal: nil, want an error")
	}
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := interrupted(short, run(short, "sleep 5")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("past its deadline: %v, want %v", err, context.DeadlineExceeded)
	}
}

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
