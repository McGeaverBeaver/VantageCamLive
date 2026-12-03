//go:build !linux

package admin

// System figures are read from /proc on Linux. Elsewhere the page shows
// them as unavailable, the same as the Python server outside a container.

func cpuTotals() (total, idle uint64, ok bool) { return 0, 0, false }
func procJiffies(pid int) (uint64, bool)       { return 0, false }
func memInfo() (total, avail any)              { return nil, nil }
func loadAvg() any                             { return nil }
