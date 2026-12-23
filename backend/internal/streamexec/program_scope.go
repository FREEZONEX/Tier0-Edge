package streamexec

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// ProgramProcessScope identifies a bounded process session. Authorization is
// still checked by the Backend on every call; no VM or host state is reused.
func ProgramProcessScope(r ProgramRequest) string {
	if r.CheckOnly || r.ExpectedManifest == nil || r.WorkerScope == "" || len(r.WorkerScope) > 256 || r.TimeoutMs < 1 || r.TimeoutMs > 5000 {
		return ""
	}
	allowed := false
	for _, entry := range r.ExpectedManifest.Entries {
		if entry.ID == r.EntryID {
			allowed = entry.Kind == "source-event" || entry.Kind == "interval" || entry.Kind == "uns-event"
		}
	}
	if !allowed {
		return ""
	}
	raw, err := json.Marshal([]any{r.WorkerScope, r.Code, r.ExpectedManifest, r.SourceAliases, r.EntryID, r.CaptureLogs})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
