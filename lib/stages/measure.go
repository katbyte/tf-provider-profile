package stages

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// measured is what a timed command cost besides its wall time.
type measured struct {
	Out     []byte
	WallS   float64
	CPUS    float64 // user + system cpu of the command and every child it waited for: the work done, however many cores shared it
	MaxRSS  int64   // largest peak rss of any single process in the tree: the compile of the biggest package, or the link
	TmpPeak int64   // peak size of go's scratch directory (GOTMPDIR), and any scratch the makefile made itself, while the command ran
}

// providerScratch are scratch directories a provider's makefile makes for itself outside GOTMPDIR and TMPDIR, sampled
// along with them: aws's `make test` on macOS keeps its own GOCACHE and GOTMPDIR in /tmp/terraform-aws-build-<pid> from
// v6.27.0 to v6.66.0 (v6.67.0 moved it under $TMPDIR, which already is the measured scratch), and that is 40GB and more of test
// binaries and build cache that would otherwise go unrecorded.
var providerScratch = []string{"/tmp/terraform-aws-build-*"}

// scratchSize is the size of the measured scratch directory and of any provider scratch directory that was not
// there before the command started (one left by an interrupted run is not this run's).
func scratchSize(tmp string, before map[string]bool) int64 {
	n := dirSize(tmp)
	for _, g := range providerScratch {
		ms, _ := filepath.Glob(g)
		for _, d := range ms {
			if !before[d] {
				n += dirSize(d)
			}
		}
	}
	return n
}

// measure runs a go-driven command (go build, go test, make test, make pr-check) and records its cpu time, the
// largest process it spawned, and how much scratch disk go needed at its worst. Go writes objects, test binaries and
// link output under GOTMPDIR before they are cached or installed, so the command gets an emptied one of its own and
// its size is sampled once a second. The returned error is the command's own, exit status included.
func (r *Runner) measure(ctx context.Context, dir string, env []string, name string, args ...string) (measured, error) {
	tmp := filepath.Join(r.P.CacheDir, "gotmp")
	if err := os.RemoveAll(tmp); err != nil {
		return measured{}, err
	}
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		return measured{}, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	// TMPDIR as well: aws's makefile moves GOTMPDIR under $TMPDIR on macOS, and test binaries write their own temp
	// files there, both of which are scratch disk the command needs
	cmd.Env = append(append(os.Environ(), env...), "GOTMPDIR="+tmp, "TMPDIR="+tmp)

	before := map[string]bool{}
	for _, g := range providerScratch {
		ms, _ := filepath.Glob(g)
		for _, d := range ms {
			before[d] = true
		}
	}

	var m measured
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				m.TmpPeak = max(m.TmpPeak, scratchSize(tmp, before))
			}
		}
	}()

	start := time.Now()
	out, err := cmd.CombinedOutput()
	m.WallS = time.Since(start).Seconds()
	close(stop)
	<-done

	m.Out = out
	if ps := cmd.ProcessState; ps != nil {
		m.CPUS = (ps.UserTime() + ps.SystemTime()).Seconds()
		m.MaxRSS = maxRSSBytes(ps)
	}
	return m, err
}

// interrupted says why a measured command did not finish on its own: its deadline passed, the run was cancelled, or
// it was killed by a signal from outside (stopping a run kills the whole process group). What it got through by then
// is not a measurement, so stages fail on this rather than record it, and --retry runs them again. nil when the
// command exited by itself, failing or not.
func interrupted(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if ee, ok := errors.AsType[*exec.ExitError](err); ok && ee.ExitCode() == -1 {
		return fmt.Errorf("killed (%w)", err)
	}
	return nil
}

// dirSize sums the regular files under dir. Entries that vanish mid-walk are skipped: the scratch directory is
// sampled while go is creating and deleting work directories in it.
func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if info, err := d.Info(); err == nil {
				n += info.Size()
			}
		}
		return nil
	})
	return n
}
