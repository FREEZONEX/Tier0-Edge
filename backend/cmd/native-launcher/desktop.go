//go:build windows || darwin || linux

package main

import (
	"context"
	"errors"
	"runtime"

	"backend/internal/nativedesktop"
	"backend/internal/nativeui"
	"backend/internal/runtimeenv"
)

func desktopEdge() bool {
	return runtimeenv.IsEdge() && (runtime.GOOS == "windows" || runtime.GOOS == "darwin")
}

func desktopBackendReady(p nativeui.Progress) bool {
	if p.Phase == "ready" {
		for _, service := range p.Services {
			if service.ID == "backend" {
				return service.State == "ready"
			}
		}
	}
	return false
}

func openDesktop(ctx context.Context, root, action string) error {
	result, err := nativedesktop.Request(ctx, root, action)
	if err != nil {
		return err
	}
	if result.URL == "" {
		return errors.New("desktop service did not return a browser address")
	}
	return openBrowser(result.URL)
}
