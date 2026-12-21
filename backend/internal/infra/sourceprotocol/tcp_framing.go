package sourceprotocol

import (
	"bytes"
	"errors"
)

var errTCPFrameTooLarge = errors.New("tcp frame exceeds limit")

type tcpFrameMode string

const (
	tcpFrameChunk     tcpFrameMode = "chunk"
	tcpFrameDelimiter tcpFrameMode = "delimiter"
	tcpFrameFixed     tcpFrameMode = "fixed"
)

type tcpFramer struct {
	mode             tcpFrameMode
	delimiter        []byte
	fixedSize        int
	maxFrame         int
	includeDelimiter bool
	pending          []byte
}

func (f *tcpFramer) feed(data []byte, emit func([]byte) error) error {
	if f.maxFrame <= 0 || emit == nil || (f.mode == tcpFrameDelimiter && len(f.delimiter) == 0) || (f.mode == tcpFrameFixed && (f.fixedSize <= 0 || f.fixedSize > f.maxFrame)) {
		return ErrProtocol
	}
	switch f.mode {
	case tcpFrameChunk:
		if len(data) > f.maxFrame {
			return errTCPFrameTooLarge
		}
		if len(data) > 0 {
			return emit(bytes.Clone(data))
		}
		return nil
	case tcpFrameFixed:
		for len(data) > 0 {
			need := f.fixedSize - len(f.pending)
			n := min(need, len(data))
			f.pending = append(f.pending, data[:n]...)
			data = data[n:]
			if len(f.pending) == f.fixedSize {
				frame := f.pending
				f.pending = nil
				if err := emit(frame); err != nil {
					return err
				}
			}
		}
		return nil
	case tcpFrameDelimiter:
		for _, b := range data {
			f.pending = append(f.pending, b)
			if bytes.HasSuffix(f.pending, f.delimiter) {
				frame := f.pending
				f.pending = nil
				if !f.includeDelimiter {
					frame = frame[:len(frame)-len(f.delimiter)]
				}
				if len(frame) > f.maxFrame {
					return errTCPFrameTooLarge
				}
				if err := emit(frame); err != nil {
					return err
				}
			} else if len(f.pending) > f.maxFrame+len(f.delimiter)-1 {
				return errTCPFrameTooLarge
			}
		}
		return nil
	default:
		return ErrProtocol
	}
}
