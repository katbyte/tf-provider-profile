package stages

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/katbyte/go-kt/cout"
	"github.com/katbyte/tf-provider-profile/lib/provider"
)

// downloadAll fetches every missing release zip for every platform, with bounded concurrency. Binaries are extracted
// from the zips when a stage first needs one (binaryPath) and removed again once the release is done (pruneBinaries):
// an aws binary is four times its zip, and keeping every release's would take more disk than the zips themselves.
func (r *Runner) downloadAll(ctx context.Context, rels []provider.Release) error {
	type job struct {
		rel      provider.Release
		platform string
	}
	var jobs []job
	for _, rel := range rels {
		for _, p := range r.Opts.Platforms {
			if _, err := os.Stat(r.zipPath(rel.Version, p)); err != nil {
				jobs = append(jobs, job{rel, p})
			}
		}
	}
	if len(jobs) == 0 {
		cout.Printf("<white>==></> all release zips already downloaded\n")
		return nil
	}
	cout.Printf("<white>==></> downloading <yellow>%d</> release zips\n", len(jobs))

	conc := max(r.Opts.Concurrency, 1)
	sem := make(chan struct{}, conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	failed := 0

	for _, j := range jobs {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				return
			}
			start := time.Now()
			size, err := r.download(ctx, j.rel.Version, j.platform)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				cout.Printf("  <red>%s %s failed:</> %v\n", j.rel.Version, j.platform, err)
				failed++
				return
			}
			cout.Printf("  %-9s %-13s %8s <gray>(%.1fs)</>\n", j.rel.Version, j.platform, humanBytes(size), time.Since(start).Seconds())
		})
	}
	wg.Wait()
	// a zip that will not download fails the stages that need it, for that release alone: a release can be tagged on
	// github and never published to releases.hashicorp.com (aws v5.71.0), and the rest of the run has to go on
	if failed > 0 {
		cout.Printf("<yellow>note:</> %d zips could not be downloaded; the binary, startup, schema and validate stages of those releases will record it\n", failed)
	}
	return ctx.Err()
}

// zipPath is where a release zip is stored.
func (r *Runner) zipPath(version, platform string) string {
	return filepath.Join(r.P.ReleaseDir(version), r.P.ZipName(version, platform))
}

// binaryPath locates the extracted provider executable for a release/platform, extracting it from the release zip
// first when it is not there.
func (r *Runner) binaryPath(version, platform string) (string, error) {
	dir := filepath.Join(r.P.ReleaseDir(version), platform)
	find := func() string {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), r.P.BinaryName()) {
				return filepath.Join(dir, e.Name())
			}
		}
		return ""
	}
	if bin := find(); bin != "" {
		return bin, nil
	}
	zp := r.zipPath(version, platform)
	if _, err := os.Stat(zp); err != nil {
		return "", fmt.Errorf("no release zip for %s: it failed to download, or the release was never published to releases.hashicorp.com", platform)
	}
	if err := extractZip(zp, dir); err != nil {
		return "", fmt.Errorf("extracting %s: %w", zp, err)
	}
	if bin := find(); bin != "" {
		return bin, nil
	}
	return "", fmt.Errorf("no %s* executable in %s", r.P.BinaryName(), zp)
}

// pruneBinaries removes the binaries extracted for a release, for each platform whose zip is still there to extract
// them from again.
func (r *Runner) pruneBinaries(version string) {
	entries, err := os.ReadDir(r.P.ReleaseDir(version))
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if _, err := os.Stat(r.zipPath(version, e.Name())); err == nil {
			_ = os.RemoveAll(filepath.Join(r.P.ReleaseDir(version), e.Name()))
		}
	}
}

// download fetches one zip if it is missing. Returns the zip size.
func (r *Runner) download(ctx context.Context, version, platform string) (int64, error) {
	zp := r.zipPath(version, platform)
	if err := os.MkdirAll(filepath.Dir(zp), 0o750); err != nil {
		return 0, err
	}

	if _, err := os.Stat(zp); errors.Is(err, os.ErrNotExist) {
		url := r.P.ZipURL(version, platform)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
		if err != nil {
			return 0, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return 0, fmt.Errorf("GET %s: %s", url, resp.Status)
		}

		tmp := zp + ".part"
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return 0, err
		}
		if _, err := io.Copy(f, resp.Body); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return 0, fmt.Errorf("downloading %s: %w", url, err)
		}
		if err := f.Close(); err != nil {
			return 0, err
		}
		if err := os.Rename(tmp, zp); err != nil {
			return 0, err
		}
	}

	st, err := os.Stat(zp)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func extractZip(zp, dest string) error {
	zr, err := zip.OpenReader(zp)
	if err != nil {
		return err
	}
	defer func() { _ = zr.Close() }()

	if err := os.MkdirAll(dest, 0o750); err != nil {
		return err
	}
	for _, f := range zr.File {
		// release zips are flat; refuse anything that would escape dest
		name := filepath.Base(f.Name)
		if f.FileInfo().IsDir() || name == "." || name == ".." {
			continue
		}
		out := filepath.Join(dest, name)
		// Base already strips any directory part, but check the joined path stays
		// under dest as well so the containment is explicit at the point of use
		if !strings.HasPrefix(out, filepath.Clean(dest)+string(os.PathSeparator)) {
			return fmt.Errorf("zip entry %q would land outside %s", f.Name, dest)
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		w, err := os.OpenFile(out, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode()|0o600)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, cerr := io.Copy(w, rc) //nolint:gosec // G110: release zips are a single ~200MB binary, decompression bomb risk is not a concern
		_ = rc.Close()
		if err := w.Close(); err != nil {
			return err
		}
		if cerr != nil {
			return cerr
		}
	}
	return nil
}
