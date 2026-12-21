//go:build !darwin && !windows

package nativedesktop

import "context"

func browserPeer(context.Context, int, int) bool { return false }
