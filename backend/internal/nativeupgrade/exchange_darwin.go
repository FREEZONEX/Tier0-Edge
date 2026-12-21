package nativeupgrade

import "golang.org/x/sys/unix"

func exchangePrograms(a, b string) (bool, error) {
	e := unix.RenameatxNp(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_SWAP)
	return e == nil, e
}
