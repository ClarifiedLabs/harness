//go:build !aix && !darwin && !dragonfly && !freebsd && !illumos && !linux && !netbsd && !openbsd && !solaris && !windows

package filelock

import (
	"fmt"
	"os"
	"runtime"
)

func TryLock(*os.File) error {
	return fmt.Errorf("file locking is unsupported on %s", runtime.GOOS)
}

func Unlock(*os.File) error { return nil }
