// Package filelock provides nonblocking exclusive advisory locks on open files.
// TryLock returns ErrHeld on contention. Unlock releases the lock.
package filelock

import "errors"

var ErrHeld = errors.New("file lock held")
