package stages

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// WrapRecord is what the shim writes about one provider process, one json object per line.
type WrapRecord struct {
	WallMs       float64        `json:"wall_ms"`
	MaxRSS       int64          `json:"max_rss"`
	Private      int64          `json:"private"`
	CPUMs        float64        `json:"cpu_ms"`
	Instructions int64          `json:"instructions,omitempty"`
	RPCs         map[string]int `json:"rpcs,omitempty"` // requests received, by rpc name
}

// the provider's sdk logs every request it receives to stderr as a json line, at trace level whatever TF_LOG says
// (terraform does the filtering), so which rpcs a process served can be read without changing how it runs:
// {"@level":"trace","@message":"Received request","@module":"sdk.proto",...,"tf_rpc":"GetProviderSchema"}
var (
	rpcReceived = []byte(`"@message":"Received request"`)
	rpcNameRe   = regexp.MustCompile(`"tf_rpc":"([A-Za-z0-9_]+)"`)
)

// rpcOf returns the rpc a log line reports the arrival of, or "".
func rpcOf(line []byte) string {
	if !bytes.Contains(line, rpcReceived) {
		return ""
	}
	if m := rpcNameRe.FindSubmatch(line); m != nil {
		return string(m[1])
	}
	return ""
}

// forwardCountingRPCs copies the provider's stderr through untouched and counts the requests it logs. A line longer
// than the buffer is forwarded whole and matched on its start, which is where the fields looked for sit.
func forwardCountingRPCs(dst io.Writer, src io.Reader, rpcs map[string]int) {
	br := bufio.NewReaderSize(src, 256*1024)
	continued := false
	for {
		chunk, err := br.ReadSlice('\n')
		if len(chunk) > 0 {
			_, _ = dst.Write(chunk)
			if !continued {
				if rpc := rpcOf(chunk); rpc != "" {
					rpcs[rpc]++
				}
			}
		}
		switch {
		case err == nil:
			continued = false
		case errors.Is(err, bufio.ErrBufferFull):
			continued = true
		default:
			return
		}
	}
}

// Wrap execs a provider binary on terraform's behalf, passing stdin and stdout straight through so the go-plugin
// handshake is untouched, and once the provider exits appends what it cost to out: peak rss, peak private memory,
// cpu time and the requests it served. It is installed as the dev_overrides plugin executable by the schema and
// validate stages. Returns the exit code to use.
func Wrap(out string, args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "tfpp _wrap: missing provider binary")
		return 2
	}
	cmd := exec.CommandContext(context.Background(), args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout = os.Stdin, os.Stdout
	stderr, err := cmd.StderrPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "tfpp _wrap: %v\n", err)
		return 2
	}
	start := time.Now()
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "tfpp _wrap: starting %s: %v\n", args[0], err)
		return 2
	}
	watch := watchProc(cmd.Process.Pid)

	// forward termination signals so terraform killing us kills the provider
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = cmd.Process.Signal(s)
			case <-done:
				return
			}
		}
	}()

	// stderr closes when the provider exits, which leaves it unreaped until Wait: the moment its final figures can
	// still be read
	rec := WrapRecord{RPCs: map[string]int{}}
	forwardCountingRPCs(os.Stderr, stderr, rec.RPCs)
	usage := watch.Stop(true)
	werr := cmd.Wait()
	close(done)
	signal.Stop(sigs)

	rec.WallMs = float64(time.Since(start).Microseconds()) / 1000
	rec.MaxRSS = maxRSSBytes(cmd.ProcessState)
	rec.CPUMs = cpuMs(cmd.ProcessState)
	rec.Private, rec.Instructions = usage.Private, usage.Instructions
	if b, err := json.Marshal(rec); err == nil && out != "" {
		if f, err := os.OpenFile(out, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}

	if ee, ok := errors.AsType[*exec.ExitError](werr); ok {
		return ee.ExitCode()
	}
	if werr != nil {
		return 2
	}
	return 0
}

// cpuMs is the user and system cpu time of a finished process in milliseconds.
func cpuMs(ps *os.ProcessState) float64 {
	if ps == nil {
		return 0
	}
	return float64((ps.UserTime() + ps.SystemTime()).Microseconds()) / 1000
}

// readWrapRecords parses the lines the shim appended to out, oldest first.
func readWrapRecords(out string) ([]WrapRecord, error) {
	b, err := os.ReadFile(out)
	if err != nil {
		return nil, err
	}
	var recs []WrapRecord
	for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec WrapRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", out, err)
		}
		recs = append(recs, rec)
	}
	return recs, nil
}

// wrapperScript is the executable terraform is pointed at instead of the provider: it runs the real binary through
// the shim, which appends a WrapRecord to out for every launch.
func wrapperScript(self, out, bin string) string {
	return fmt.Sprintf("#!/bin/sh\nexec %q _wrap --out %q -- %q \"$@\"\n", self, out, bin)
}
