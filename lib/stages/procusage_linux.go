//go:build linux

package stages

import (
	"bytes"
	"os"
	"strconv"
)

// readProcUsage reads the anonymous part of the resident set from /proc/<pid>/status ("RssAnon:  123456 kB"), which
// leaves out the file-backed pages of the binary. The kernel keeps no high-water mark for it, so the caller samples.
func readProcUsage(pid int) (procUsage, bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return procUsage{}, false
	}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		rest, ok := bytes.CutPrefix(line, []byte("RssAnon:"))
		if !ok {
			continue
		}
		fields := bytes.Fields(rest)
		if len(fields) == 0 {
			return procUsage{}, false
		}
		kb, err := strconv.ParseInt(string(fields[0]), 10, 64)
		if err != nil {
			return procUsage{}, false
		}
		return procUsage{Private: kb * 1024}, true
	}
	return procUsage{}, false // a zombie has no memory lines left
}
