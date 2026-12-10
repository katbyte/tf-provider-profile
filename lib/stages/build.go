package stages

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/katbyte/tf-provider-profile/lib/results"
)

// buildEnv returns the environment for go commands in the source tree: an isolated GOCACHE so runs are comparable
// and never pollute the user's cache, vendor mode when a vendor dir exists, and the toolchain the release pins.
func (r *Runner) buildEnv(src string) []string {
	env := []string{
		"GOCACHE=" + r.P.GoCacheDir(),
		"CGO_ENABLED=0",
		"GOFLAGS=",
	}
	if _, err := os.Stat(filepath.Join(src, "vendor")); err == nil {
		env = append(env, "GOFLAGS=-mod=vendor")
	}
	if b, err := os.ReadFile(filepath.Join(src, ".go-version")); err == nil {
		if v := strings.TrimSpace(string(b)); v != "" {
			env = append(env, "GOTOOLCHAIN=go"+v+"+auto")
		}
	}
	return env
}

// buildStage times a clean build (isolated, emptied GOCACHE), a warm rebuild (effectively link time), and a
// stripped build, recording the local binary sizes alongside.
func (r *Runner) buildStage(ctx context.Context, res *results.Result) (string, error) {
	if _, err := r.checkoutTag(ctx, res.Version); err != nil {
		return "", err
	}
	src := r.P.SrcDir()
	env := r.buildEnv(src)
	outDir := filepath.Join(r.P.BuildOutDir(), res.Version)
	if err := os.MkdirAll(outDir, 0o750); err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(outDir) }() // 200MB+ each; only the sizes are kept

	// resolve (and if needed download) the toolchain before the clock starts
	out, err := runCmd(ctx, src, env, "go", "version")
	if err != nil {
		return "", err
	}
	// the last line: a toolchain fetched just now announces its download on the lines before
	br := &results.BuildResult{GoToolchain: strings.TrimPrefix(lastLines(out, 1), "go version ")}

	if _, err := runCmd(ctx, src, env, "go", "clean", "-cache"); err != nil {
		return "", err
	}

	bin := filepath.Join(outDir, r.P.BinaryName())
	timeBuild := func(args ...string) (measured, int64, error) {
		_ = os.Remove(bin)
		m, berr := r.measure(ctx, src, env, "go", append([]string{"build", "-o", bin}, append(args, ".")...)...)
		if berr != nil {
			return m, 0, fmt.Errorf("go build: %w: %s", berr, lastLines(string(m.Out), 5))
		}
		st, serr := os.Stat(bin)
		if serr != nil {
			return m, 0, serr
		}
		return m, st.Size(), nil
	}

	clean, size, err := timeBuild()
	if err != nil {
		return "", fmt.Errorf("clean build: %w", err)
	}
	br.CleanBuildS, br.LocalBinaryBytes = clean.WallS, size
	br.CleanCPUS, br.CleanMaxRSSBytes, br.TmpPeakBytes = clean.CPUS, clean.MaxRSS, clean.TmpPeak
	// what the clean build left behind: every compiled package of this release, and nothing else
	br.GoCacheBytes = dirSize(r.P.GoCacheDir())

	// everything is cached, so the only real work left is the link: its time and its memory
	warm, _, err := timeBuild()
	if err != nil {
		return "", fmt.Errorf("warm build: %w", err)
	}
	br.WarmBuildS, br.LinkMaxRSSBytes = warm.WallS, warm.MaxRSS

	stripped, size, err := timeBuild("-ldflags=-s -w")
	if err != nil {
		return "", fmt.Errorf("stripped build: %w", err)
	}
	br.StrippedBuildS, br.StrippedBinaryBytes = stripped.WallS, size

	// the edit-compile loop: change one resource and rebuild. In a flat layout that recompiles the resource's whole
	// service package, in the per-resource folder layout only the resource's own package and what imports it. Timed
	// twice, each after a fresh edit: compiling what the main package imports, which never links, and the full build,
	// where the link every edit also pays for tends to hide the difference
	if probe := incrementalProbe(src); probe != "" {
		path := filepath.Join(src, probe)
		orig, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		// the path is a file the walk of the checkout just found, edited in place and put back afterwards
		edit := func(n int) error {
			return os.WriteFile(path, append(bytes.Clone(orig), fmt.Appendf(nil, "\n// tfpp: incremental rebuild probe %d\n", n)...), 0o600) //nolint:gosec // G703: see above
		}
		defer func() { _ = os.WriteFile(path, orig, 0o600) }() //nolint:gosec // G703: see above

		if imports, err := runCmd(ctx, src, env, "go", "list", "-f", `{{join .Imports "\n"}}`, "."); err == nil && strings.TrimSpace(imports) != "" {
			if err := edit(1); err != nil {
				return "", err
			}
			m, err := r.measure(ctx, src, env, "go", append([]string{"build"}, strings.Fields(imports)...)...)
			if err != nil {
				return "", fmt.Errorf("incremental compile: %w: %s", err, lastLines(string(m.Out), 5))
			}
			br.IncrementalCompileS = m.WallS
		}
		if err := edit(2); err != nil {
			return "", err
		}
		inc, _, err := timeBuild()
		if err != nil {
			return "", fmt.Errorf("incremental build: %w", err)
		}
		br.IncrementalBuildS, br.IncrementalFile = inc.WallS, filepath.ToSlash(probe)
	}

	res.Build = br
	return fmt.Sprintf("clean %.0fs (cpu %.0fs, rss %s) warm %.0fs (link rss %s) stripped %.0fs incremental %.0fs (compile %.1fs); cache %s tmp %s local %s stripped %s (%s)",
		br.CleanBuildS, br.CleanCPUS, humanBytes(br.CleanMaxRSSBytes), br.WarmBuildS, humanBytes(br.LinkMaxRSSBytes), br.StrippedBuildS, br.IncrementalBuildS, br.IncrementalCompileS,
		humanBytes(br.GoCacheBytes), humanBytes(br.TmpPeakBytes), humanBytes(br.LocalBinaryBytes), humanBytes(br.StrippedBinaryBytes), br.GoToolchain), nil
}

// what marks a flat-layout file as a candidate for the incremental rebuild probe, besides the typed assertion. Looser
// than the source stage's own detection on purpose: it only has to pick the same file release after release
var reProbeUntyped = regexp.MustCompile(`(?m)^func (resource[A-Za-z0-9]*|[a-z][A-Za-z0-9]*Resource)\(\) \*(pluginsdk|schema)\.Resource \{`)

// incrementalProbe picks the file the incremental rebuild edits: the first resource, by path, of the service with the
// most non-test go code. That is the most expensive single-resource edit a flat layout has, and the same service's
// resource once it has moved to a package of its own. Empty when the tree has no service packages with resources.
func incrementalProbe(src string) string {
	root := filepath.Join(src, "internal", "services")
	if _, err := os.Stat(root); err != nil {
		root = filepath.Join(src, "internal", "service")
	}
	size := map[string]int64{}
	resources := map[string][]string{}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil //nolint:nilerr // an unreadable entry is just not a candidate
		}
		rel, _ := filepath.Rel(src, path)
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) < 4 {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return nil //nolint:nilerr // as above
		}
		svc := parts[2]
		size[svc] += int64(len(b))
		_, foldered := folderedUnit(rel)
		if (foldered && parts[len(parts)-1] == "resource.go") || (!foldered && len(parts) == 4 && (reProbeUntyped.Match(b) || reTypedResource.Match(b))) {
			resources[svc] = append(resources[svc], rel)
		}
		return nil
	})
	best := ""
	for svc, files := range resources {
		if len(files) > 0 && (best == "" || size[svc] > size[best] || (size[svc] == size[best] && svc < best)) {
			best = svc
		}
	}
	if best == "" {
		return ""
	}
	return slices.Min(resources[best])
}
