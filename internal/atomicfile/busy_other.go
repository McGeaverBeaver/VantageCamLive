//go:build !windows

package atomicfile

// busy is never true here: a rename over an open file just works.
func busy(error) bool { return false }
