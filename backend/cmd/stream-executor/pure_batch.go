package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"

	"backend/internal/streamexec"
)

func pureBatchHandler(capacity chan struct{}, pool *programChildPool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case capacity <- struct{}{}:
			defer func() { <-capacity }()
		default:
			rejectExecution(w, "executor busy", http.StatusServiceUnavailable)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, streamexec.MaxPureProgramBatchBytes)
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var batch streamexec.PureProgramBatch
		if decoder.Decode(&batch) != nil || len(batch.Inputs) == 0 || decoder.Decode(new(any)) != io.EOF {
			rejectExecution(w, "invalid batch", http.StatusBadRequest)
			return
		}
		scope := batch.WorkerScope
		if batch.Template.Code == "" {
			if scope == "" {
				rejectExecution(w, "invalid batch", http.StatusBadRequest)
				return
			}
			template, ok := pool.template(scope)
			if !ok {
				rejectExecution(w, "scope not ready", http.StatusConflict)
				return
			}
			batch.Template = template
		} else {
			scope = streamexec.ProgramProcessScope(batch.Template)
			if scope == "" {
				rejectExecution(w, "invalid batch", http.StatusBadRequest)
				return
			}
			pool.rememberTemplate(scope, batch.Template)
		}
		if !pureSourceEntry(batch.Template) || len(batch.Inputs) > streamexec.PureProgramBatchLimit(batch.Template) {
			rejectExecution(w, "invalid batch", http.StatusBadRequest)
			return
		}
		batchCtx, cancelBatch := context.WithTimeout(r.Context(), streamexec.MaxExecutorTransportTimeout)
		defer cancelBatch()
		results, digests, err := pool.executePureBatch(batchCtx, batch.Template, batch.Inputs)
		if err != nil {
			rejectExecution(w, "pure execution failed: "+err.Error(), http.StatusUnprocessableEntity)
			return
		}
		encoded, err := json.Marshal(streamexec.PureProgramBatchResult{Results: results, ManifestDigests: digests})
		if err != nil || len(encoded) > streamexec.MaxPureProgramBatchBytes {
			rejectExecution(w, "batch output exceeds limit", http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}
}

func pureSourceEntry(request streamexec.ProgramRequest) bool {
	if request.ExpectedManifest == nil || request.CheckOnly || request.AllowHTTPReply {
		return false
	}
	for _, entry := range request.ExpectedManifest.Entries {
		if entry.ID == request.EntryID {
			return entry.Kind == "source-event" && entry.Request == nil
		}
	}
	return false
}
