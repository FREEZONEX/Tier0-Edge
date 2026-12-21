package streamexec

import "encoding/json"

const MaxPureProgramBatch = 16
const MaxStatelessProgramBatch = 1024

func PureProgramBatchLimit(request ProgramRequest) int {
	if len(request.DeferredMQTTSources) == 0 && StatelessSourceProgram(request.Code) || len(request.DeferredMQTTSources) > 0 && DeferredMQTTEligible(request) {
		return MaxStatelessProgramBatch
	}
	return MaxPureProgramBatch
}

const MaxPureProgramBatchBytes = 8 * 1024 * 1024

type PureProgramBatchInput struct {
	Input   json.RawMessage `json:"input"`
	Context json.RawMessage `json:"context"`
}

type PureProgramBatch struct {
	Template    ProgramRequest          `json:"template"`
	WorkerScope string                  `json:"workerScope,omitempty"`
	Inputs      []PureProgramBatchInput `json:"inputs"`
}

type PureProgramBatchResult struct {
	Results         []ProgramResult `json:"results"`
	ManifestDigests []string        `json:"manifestDigests,omitempty"`
}
