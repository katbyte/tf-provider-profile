package stages

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/katbyte/tf-provider-profile/lib/provider"
	"github.com/katbyte/tf-provider-profile/lib/results"
)

// go-plugin handshake: the provider only starts when the parent presents the magic cookie.
const (
	pluginMagicCookieKey   = "TF_PLUGIN_MAGIC_COOKIE"
	pluginMagicCookieValue = "d602bf8f470bc67ca7faa0386276bbdd4330efaf76d1a219cb4d6991ca9872b2"
)

// handshake lines look like: 1|5|unix|/tmp/plugin123|grpc|
var handshakeRe = regexp.MustCompile(`^(\d+)\|(\d+)\|(\w+)\|([^|]+)\|(\w+)\|`)

// GODEBUG=inittrace=1 line: init <pkg> @<start> ms, <clock> ms clock, <bytes> bytes, <allocs> allocs
var initTraceRe = regexp.MustCompile(`^init (\S+) @[\d.]+ ms, ([\d.]+) ms clock, (\d+) bytes, (\d+) allocs`)

// GODEBUG=gctrace=1 line: gc 7 @0.285s 0%: <clock>, <cpu>, 27->29->21 MB, 29 MB goal, ... the three sizes are the heap
// when the collection started, when it ended, and what was still live
var gcTraceRe = regexp.MustCompile(`(?m)^gc \d+ @[\d.]+s \d+%: .*? (\d+)->(\d+)->(\d+) MB,`)

// startupStage runs the native binary as a plugin (no terraform) and times how long it takes to print the go-plugin
// handshake line, then kills it and reads what the launch cost: peak rss, private memory, cpu. This is the fixed cost
// of every provider launch. Further launches with the runtime's tracing on break that cost down: package init, how
// often the collector ran, what the heap holds once the provider is ready, and how much was allocated to get there.
func (r *Runner) startupStage(ctx context.Context, res *results.Result) (string, error) {
	native := provider.NativePlatform()
	bin, err := r.binaryPath(res.Version, native)
	if err != nil {
		return "", fmt.Errorf("native (%s) binary not downloaded: %w", native, err)
	}

	// one launch untimed first: the binary was most likely just extracted from its zip, and macOS checks a new
	// executable on its first run, which takes a couple of seconds and would otherwise land in the first sample
	if _, err := launchToHandshake(ctx, bin, r.Opts.Timeout); err != nil {
		return "", err
	}

	runs := max(r.Opts.Runs, 1)
	var times, rss, private, cpu, instructions []float64
	var proto string
	for range runs {
		l, err := launchToHandshake(ctx, bin, r.Opts.Timeout)
		if err != nil {
			return "", err
		}
		times = append(times, l.Ms)
		rss = append(rss, float64(l.MaxRSS))
		private = append(private, float64(l.Usage.Private))
		cpu = append(cpu, l.CPUMs)
		instructions = append(instructions, float64(l.Usage.Instructions))
		proto = l.Proto
	}

	st := &results.StartupResult{
		Platform:        native,
		Runs:            runs,
		HandshakeMinMs:  minOf(times),
		HandshakeMedMs:  median(times),
		MaxRSSBytes:     int64(median(rss)),
		ProtocolVersion: proto,
		PrivateBytes:    int64(median(private)),
		CPUMs:           median(cpu),
		Instructions:    int64(median(instructions)),
	}
	res.Startup = st

	// the traced launches are about allocation, which barely varies, so three of each are plenty
	traced := min(runs, 3)

	// package init cost: keep the cheapest run (init time is noisy, allocation counts are not)
	var best *results.StartupResult
	for range traced {
		tr, err := initTraceOnce(ctx, bin, r.Opts.Timeout)
		if err != nil {
			return "", err
		}
		if best == nil || tr.InitMs < best.InitMs {
			best = tr
		}
	}
	if best != nil {
		st.InitPackages, st.InitMs, st.InitHeapBytes, st.InitAllocs, st.InitTop = best.InitPackages, best.InitMs, best.InitHeapBytes, best.InitAllocs, best.InitTop
	}

	// the heap. with the release's own settings: how many collections a launch costs. with GOGC=10 the collector
	// runs every time the heap grows a tenth, so the live heap it last reported is within a tenth of what the provider
	// holds at the handshake. with GOGC=off nothing is ever freed, so the process's private memory is everything it
	// allocated on the way, plus the runtime's own
	var cycles, live, nogc, nogcCycles []float64
	for range traced {
		def, err := launchToHandshake(ctx, bin, r.Opts.Timeout, "GODEBUG=gctrace=1")
		if err != nil {
			return "", err
		}
		n, _ := gcTrace(def.Stderr)
		cycles = append(cycles, float64(n))

		tight, err := launchToHandshake(ctx, bin, r.Opts.Timeout, "GODEBUG=gctrace=1", "GOGC=10")
		if err != nil {
			return "", err
		}
		if tightCycles, liveMB := gcTrace(tight.Stderr); tightCycles > 0 {
			live = append(live, float64(liveMB)*(1<<20))
		}

		off, err := launchToHandshake(ctx, bin, r.Opts.Timeout, "GODEBUG=gctrace=1", "GOGC=off")
		if err != nil {
			return "", err
		}
		n, _ = gcTrace(off.Stderr)
		nogc = append(nogc, float64(off.Usage.Private))
		nogcCycles = append(nogcCycles, float64(n))
	}
	st.GCCycles = int(median(cycles))
	if len(live) > 0 {
		st.HeapLiveBytes = int64(median(live))
	}
	st.NoGCPrivateBytes = int64(median(nogc))
	st.NoGCCycles = int(median(nogcCycles))

	return fmt.Sprintf("handshake %.0fms (min %.0fms) rss %s private %s cpu %.0fms proto %s init %.0fms/%s heap live %s allocated ~%s gcs %d",
		st.HandshakeMedMs, st.HandshakeMinMs, humanBytes(st.MaxRSSBytes), humanBytes(st.PrivateBytes), st.CPUMs, proto,
		st.InitMs, humanBytes(st.InitHeapBytes), humanBytes(st.HeapLiveBytes), humanBytes(st.NoGCPrivateBytes), st.GCCycles), nil
}

// gcTrace returns how many collections a gctrace reports and the live heap, in MB, after the last of them.
func gcTrace(stderr string) (cycles int, liveMB int64) {
	for _, m := range gcTraceRe.FindAllStringSubmatch(stderr, -1) {
		cycles++
		liveMB, _ = strconv.ParseInt(m[3], 10, 64)
	}
	return cycles, liveMB
}

// initTraceOnce launches the provider with GODEBUG=inittrace=1 and sums the per-package init lines the runtime prints
// to stderr before main; the process is killed once it handshakes.
func initTraceOnce(ctx context.Context, bin string, timeout time.Duration) (*results.StartupResult, error) {
	l, err := launchToHandshake(ctx, bin, timeout, "GODEBUG=inittrace=1")
	if err != nil {
		return nil, err
	}

	out := &results.StartupResult{}
	var entries []results.InitEntry
	for line := range strings.SplitSeq(l.Stderr, "\n") {
		m := initTraceRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		ms, _ := strconv.ParseFloat(m[2], 64)
		b, _ := strconv.ParseInt(m[3], 10, 64)
		a, _ := strconv.ParseInt(m[4], 10, 64)
		out.InitPackages++
		out.InitMs += ms
		out.InitHeapBytes += b
		out.InitAllocs += a
		entries = append(entries, results.InitEntry{Package: m[1], Ms: ms, Bytes: b})
	}
	if out.InitPackages == 0 {
		return nil, errors.New("no inittrace output on stderr")
	}
	slices.SortFunc(entries, func(a, b results.InitEntry) int {
		return cmp.Or(cmp.Compare(b.Ms, a.Ms), strings.Compare(a.Package, b.Package))
	})
	out.InitTop = entries[:min(10, len(entries))]
	return out, nil
}

// launch is one start of the provider as a plugin, killed as soon as it printed the handshake line.
type launch struct {
	Ms     float64 // exec to handshake line
	Proto  string
	MaxRSS int64
	CPUMs  float64
	Usage  procUsage
	Stderr string // only kept when the launch set extra environment, which is what makes the runtime write there
}

// launchToHandshake starts the provider the way terraform would, with nothing in its environment but what a plugin
// needs plus extraEnv, and stops it at the handshake.
func launchToHandshake(ctx context.Context, bin string, timeout time.Duration, extraEnv ...string) (launch, error) {
	if err := ctx.Err(); err != nil {
		return launch{}, err
	}
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, bin)
	cmd.Env = append([]string{
		pluginMagicCookieKey + "=" + pluginMagicCookieValue,
		"PLUGIN_PROTOCOL_VERSIONS=5,6",
		"PATH=/usr/bin:/bin",
		"HOME=/tmp",
		"TMPDIR=/tmp",
	}, extraEnv...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return launch{}, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = io.Discard
	if len(extraEnv) > 0 {
		cmd.Stderr = &stderr
	}

	var l launch
	start := time.Now()
	if err := cmd.Start(); err != nil {
		return launch{}, fmt.Errorf("starting %s: %w", bin, err)
	}
	watch := watchProc(cmd.Process.Pid)

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	found := false
	for sc.Scan() {
		if m := handshakeRe.FindStringSubmatch(sc.Text()); m != nil {
			l.Ms = float64(time.Since(start).Microseconds()) / 1000
			l.Proto = m[2]
			found = true
			break
		}
	}
	// the last sample is taken while the process still exists, then it is killed, drained so it can exit, and reaped
	l.Usage = watch.Stop(true)
	_ = cmd.Process.Kill()
	_, _ = io.Copy(io.Discard, stdout)
	werr := cmd.Wait()
	l.MaxRSS = maxRSSBytes(cmd.ProcessState)
	l.CPUMs = cpuMs(cmd.ProcessState)
	l.Stderr = stderr.String()

	if !found {
		if ctx.Err() != nil {
			return launch{}, fmt.Errorf("no handshake within %s", timeout)
		}
		if ee, ok := errors.AsType[*exec.ExitError](werr); ok && !strings.Contains(ee.String(), "killed") {
			return launch{}, fmt.Errorf("provider exited before handshake: %w", ee)
		}
		return launch{}, errors.New("provider exited before handshake")
	}
	return l, nil
}
