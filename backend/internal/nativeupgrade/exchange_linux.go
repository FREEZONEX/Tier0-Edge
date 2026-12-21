package nativeupgrade

import "golang.org/x/sys/unix"

func exchangePrograms(a, b string) (bool, error) {
	e := unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	return e == nil, e
}
