//go:build !darwin && !linux

package stages

// readProcUsage has no implementation here; the private memory figures are left out on this platform.
func readProcUsage(_ int) (procUsage, bool) { return procUsage{}, false }
