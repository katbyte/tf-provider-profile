package stages

import (
	"context"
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
	TmpPeak int64   // peak size of go's scratch directory (GOTMPDIR) while the command ran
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
	cmd.Env = append(append(os.Environ(), env...), "GOTMPDIR="+tmp)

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
				m.TmpPeak = max(m.TmpPeak, dirSize(tmp))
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
