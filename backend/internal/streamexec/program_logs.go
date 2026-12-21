package streamexec

const (
	maxProgramLogMessageBytes = 2048
	maxProgramLogs            = 100
	maxProgramLogBytes        = 64 * 1024
)

type programLogSinkKey struct{}

// ProgramLogBuffer validates log frames received from an isolated worker.
type ProgramLogBuffer struct {
	Entries []Log
	bytes   int
}

func (b *ProgramLogBuffer) Append(entry Log) bool {
	switch entry.Level {
	case "info", "warn", "error", "debug":
	default:
		return false
	}
	if len(entry.Message) > maxProgramLogMessageBytes || len(b.Entries) >= maxProgramLogs ||
		b.bytes+len(entry.Message) > maxProgramLogBytes {
		return false
	}
	b.Entries = append(b.Entries, entry)
	b.bytes += len(entry.Message)
	return true
}
