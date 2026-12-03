package atomicfile

import (
	"errors"

	"golang.org/x/sys/windows"
)

// busy: the rename was refused because a file is open somewhere else.
func busy(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) ||
		errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
