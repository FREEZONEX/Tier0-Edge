package sourcehealth

// OPCUAReadBatch describes one UA Read service call. Unknown points have no
// per-item result. They must never be counted as a Bad quality from the device.
type OPCUAReadBatch struct {
	Method                 string `json:"method"`
	BatchNumber            int    `json:"batchNumber"`
	Total                  int    `json:"total"`
	Requested              int    `json:"requested"`
	Returned               int    `json:"returned"`
	Good                   int    `json:"good"`
	Bad                    int    `json:"bad"`
	Uncertain              int    `json:"uncertain"`
	Unknown                int    `json:"unknown"`
	Unattempted            int    `json:"unattempted"`
	CompletedGood          int    `json:"completedGood"`
	DurationMs             int64  `json:"durationMs"`
	CycleDurationMs        int64  `json:"cycleDurationMs"`
	StatusCode             string `json:"statusCode,omitempty"`
	ResponseHeaderObserved *bool  `json:"responseHeaderObserved,omitempty"`
	ObservedAt             int64  `json:"observedAt"`
}

type OPCUAObservation struct {
	SourceID       int64           `json:"sourceId"`
	ConfigRevision int64           `json:"configRevision"`
	EntryID        string          `json:"entryId,omitempty"`
	Method         string          `json:"method"`
	Scope          string          `json:"scope"`
	Stage          string          `json:"stage"`
	ObservedAt     int64           `json:"observedAt"`
	Code           string          `json:"code,omitempty"`
	Message        string          `json:"message,omitempty"`
	ReadBatch      *OPCUAReadBatch `json:"readBatch,omitempty"`
}

type OPCUAAcquisition struct {
	EntryID        string             `json:"entryId"`
	StreamID       int64              `json:"streamId"`
	VersionID      int64              `json:"versionId"`
	SourceID       int64              `json:"sourceId"`
	ConfigRevision int64              `json:"configRevision"`
	Latest         *OPCUAObservation  `json:"latest,omitempty"`
	LastFailure    *OPCUAObservation  `json:"lastFailure,omitempty"`
	Batches        []OPCUAObservation `json:"batches,omitempty"`
}

// Merge compares each observation separately: a late flush from a different
// watch must neither roll back newer data nor erase a failure on recovery.
func (o *OPCUAObservation) supersedes(previous *OPCUAObservation) bool {
	if o == nil {
		return false
	}
	if previous == nil || o.ObservedAt != previous.ObservedAt {
		return previous == nil || o.ObservedAt > previous.ObservedAt
	}
	// Multiple batches can arrive in one millisecond. A later worker flush of
	// the same event must also preserve the enriched protocol description.
	if o.ReadBatch != nil && previous.ReadBatch != nil && o.ReadBatch.BatchNumber != previous.ReadBatch.BatchNumber {
		return o.ReadBatch.BatchNumber > previous.ReadBatch.BatchNumber
	}
	if previous.Message != "" && o.Message == "" {
		return false
	}
	return o.ReadBatch != nil || previous.ReadBatch == nil
}

func (s *OPCUAAcquisition) Merge(update OPCUAAcquisition) bool {
	changed := false
	if update.Latest.supersedes(s.Latest) {
		s.Latest = update.Latest
		changed = true
	}
	if update.LastFailure.supersedes(s.LastFailure) {
		s.LastFailure = update.LastFailure
		changed = true
	}
	if n := len(update.Batches); n > 0 {
		if m := len(s.Batches); m == 0 || update.Batches[n-1].supersedes(&s.Batches[m-1]) {
			s.Batches = update.Batches
			changed = true
		}
	}
	return changed
}
