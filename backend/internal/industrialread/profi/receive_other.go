//go:build !linux

package profi

import "context"

func (m *Monitor) receive(context.Context) ([]byte, error) { return nil, ErrUnavailable }
