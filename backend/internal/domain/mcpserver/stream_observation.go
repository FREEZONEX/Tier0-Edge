package mcpserver

// Stream evidence helpers mirror Cloud Code Mode, using the authorized request
// dispatcher. Native diagnosis derives evidence from existing Stream/run reads;
// no separate query channel, chat model, or inferred write success is involved.
const streamObservationHelpers = `
  async diagnoseStream({streamId, fleetNodeId}) {
    if (typeof streamId !== "string" || !/^[1-9][0-9]*$/.test(streamId)) throw new TypeError("provide the Stream ID");
    const read = async (path, body) => (await tier0.request({method:"POST",path:"/openapi/v2/uns/"+path,body,fleetNodeId})).data;
    const current = await read("streams/documents/get", {id:streamId});
    if (!current || current.activeRelease === undefined) throw new Error("unexpected streams/documents/get response");
    const page = await read("streams/runs/list", {id:streamId,size:50});
    const rows = Array.isArray(page.list) ? page.list : page.items;
    if (!Array.isArray(rows)) throw new Error("unexpected streams/runs/list response");
    const release = current.activeRelease;
    const matching = rows.filter(r => String(r.release) === String(release)).sort((a,b) => Number(b.createdAt)-Number(a.createdAt));
    const raw = matching[0];
    const safe = (value, names) => {
      if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
      const out = {};
      for (const name of names) if (typeof value[name] === "string") out[name] = value[name];
      return out;
    };
    const run = raw && {id:raw.id,entryId:raw.entryId,release:raw.release,status:raw.status,createdAt:raw.createdAt,
      error:safe(raw.error,["code","stage","message","path","reason","repair"])};
    const summary = raw && raw.summary;
    const targets = summary && Array.isArray(summary.targets) ? summary.targets : undefined;
    const diagnostics = {state:"noEvidence",stage:"unknown",code:"STREAM_DIAG_NO_EVIDENCE",
      message:"No matching retained run proves a write. Direct Source ingestion may not create runs; query its actual target Records/Samples.",
      release,latestRun:run,evidence:{retainedRuns:matching.length,windowTruncated:!!page.nextCursor}};
    if (!Number(release)) Object.assign(diagnostics,{state:"notDeployed",stage:"admission",code:"STREAM_DIAG_NOT_DEPLOYED"});
    else if (raw) {
      if (["unknown","result-unknown"].includes(raw.status)) Object.assign(diagnostics,{state:"outcomeUnknown",stage:"unknown",code:"STREAM_DIAG_OUTCOME_UNKNOWN"});
      else if (["computed","awaiting-commit"].includes(raw.status) || run.error && run.error.code === "SINK_COMMIT_FAILED")
        Object.assign(diagnostics,{state:"commitBlocked",stage:"commit",code:"STREAM_DIAG_COMMIT_BLOCKED"});
      else if (["failed","partial-failure"].includes(raw.status))
        Object.assign(diagnostics,{state:"executionFailed",stage:run.error && run.error.stage || "execution",code:run.error && ["uns_commit","uns-commit","validate_output"].includes(run.error.stage) ? "STREAM_DIAG_COMMIT_FAILED" : "STREAM_DIAG_EXECUTION_FAILED"});
      else if (["pending","running","queued","admitted","response-sent"].includes(raw.status)) Object.assign(diagnostics,{state:"waiting",stage:"execution",code:"STREAM_DIAG_WAITING"});
      else if (targets && targets.some(t => t && t.status === "deliveryFailed")) Object.assign(diagnostics,{state:"deliveryBlocked",stage:"delivery",code:"STREAM_DIAG_DELIVERY_BLOCKED"});
      else if (targets && targets.some(t => t && t.location === "cloud" && t.centerCommitted !== true)) Object.assign(diagnostics,{state:"commitBlocked",stage:"delivery",code:"STREAM_DIAG_COMMIT_BLOCKED"});
      else if (["succeeded","completed"].includes(raw.status) && summary && summary.committed === true && targets && targets.length)
        Object.assign(diagnostics,{state:"writeCommitted",stage:"complete",code:"STREAM_DIAG_WRITE_COMMITTED"});
      else if (["succeeded","completed"].includes(raw.status) && summary && summary.committed === true && targets && !targets.length)
        Object.assign(diagnostics,{state:"zeroOutput",stage:"complete",code:"STREAM_DIAG_ZERO_OUTPUT"});
    } else {
      // Native Source inputs can commit through durable receipts without
      // adding rows to the separate Stream runs view.
      const observed = await read("streams/observation/get", {id:streamId});
      const native = observed && observed.diagnostics;
      if (native && String(observed.activeRelease) === String(release) &&
          String(native.release) === String(current.activeVersion) && !native.latestRun) {
        const states = {
          writeCommitted:["complete","STREAM_DIAG_WRITE_COMMITTED","Current-release Source receipts confirm a commit. Verify business values in the actual target."],
          zeroOutput:["complete","STREAM_DIAG_ZERO_OUTPUT","Current-release Source receipts record an execution with no writes."],
          localAccepted:["commit","STREAM_DIAG_LOCAL_ACCEPTED","Current-release Source receipts confirm local acceptance. Verify delivery and read the actual target before claiming Center persistence."]
        };
        const state = states[native.state];
        if (state) {
          Object.assign(diagnostics,{state:native.state,stage:state[0],code:state[1],message:state[2]});
          for (const key of ["commitEvidenceRuns","committedWrites","zeroOutputRuns","localAcceptedRuns"]) {
            const count = native.evidence && native.evidence[key];
            if (Number.isSafeInteger(count) && count >= 0) diagnostics.evidence[key] = count;
          }
        }
      }
    }
    const checks = {
      notDeployed:"Read the saved draft and deployed version; saving a draft is not deployment.",
      noEvidence:"Read active Source bindings and the exact output Collection. Empty/stale run evidence does not prove a disconnected Source.",
      waiting:"Compare same-release progress and Source receive times before diagnosing a stall.",
      executionFailed:"Inspect the returned run error code/path/reason/repair and the deployed operation schemas.",
      commitBlocked:"Inspect frozen output recovery and delivery receipts. Do not rerun external effects.",
      deliveryBlocked:"Inspect the target schema and current center/registered-node permission; retained output must not be redirected.",
      outcomeUnknown:"Reconcile existing effects and receipts before retrying; never automatically replay an unknown result.",
      zeroOutput:"Inspect input, filters, early returns and the deployed write branch.",
      localAccepted:"Read the delivery receipt and the exact target Collection to confirm persistence.",
      writeCommitted:"Read the exact target Record or Sample with a correlated filter; commit evidence alone does not verify business content."
    };
    return {id:streamId,checkedAt:page.checkedAt || Date.now(),diagnostics,investigation:{
      stage:diagnostics.stage,code:diagnostics.code,runId:run && run.id,entryId:run && run.entryId,error:run && run.error,
      nextCheck:checks[diagnostics.state] || checks.noEvidence,
      verification:"After authorized repair, validate/deploy and observe the new release with an exact Collection readback; old frozen output is separate evidence."}};
  },
  async observeStream({streamId, release, entryId, collectionId, since, filter, fleetNodeId, collectionLocation}) {
    if (![streamId, entryId, collectionId].every(x => typeof x === "string" && x.length > 0) ||
        !/^[A-Za-z0-9_-]+$/.test(collectionId) || !Number.isSafeInteger(since) || since <= 0 ||
        !Number.isSafeInteger(Number(release)) || Number(release) <= 0 ||
        !filter || Array.isArray(filter) || typeof filter !== "object") {
      throw new TypeError("provide streamId, active release, entryId, collectionId, observation start in epoch ms, and a record filter");
    }
    const cloudOutput = collectionLocation === "cloud";
    if (collectionLocation !== undefined && (!cloudOutput || !fleetNodeId)) {
      throw new TypeError("collectionLocation must be cloud and requires an Edge fleetNodeId");
    }
    const read = async (path, body, nodeId) => (await tier0.request({method:"POST",path:"/openapi/v2/uns/"+path,body,fleetNodeId:nodeId})).data;
    const strings = (value, keys) => {
      if (!value || typeof value !== "object" || Array.isArray(value)) return undefined;
      const result = {};
      for (const key of keys) if (typeof value[key] === "string") result[key] = value[key];
      return result;
    };
    const runError = value => {
      const error = strings(value, ["code","stage","message","repair","reason","path"]);
      if (error && value.sourceRequest === "notDispatched") error.sourceRequest = value.sourceRequest;
      return error;
    };
    const runDiagnostics = value => {
      const diagnostics = strings(value, ["runtimeCode","hostFailureKind","lastHostKind"]);
      if (!diagnostics) return undefined;
      for (const key of ["hostCallCount","hostCompletedCount","timeoutMs"]) {
        if (Number.isSafeInteger(value[key]) && value[key] >= 0) diagnostics[key] = value[key];
      }
      diagnostics.hostError = runError(value.hostError);
      const publication = value.publication;
      if (publication && ["unconfirmed","succeeded","failed","unknown"].includes(publication.status) &&
          Number.isSafeInteger(publication.count) && publication.count > 0) {
        diagnostics.publication = {status:publication.status,count:publication.count,error:runError(publication.error)};
      }
      return diagnostics;
    };
    let observation;
    const evidenceFailed = (operation, error) => {
      observation.evidenceErrors.push({operation,status:error.status,code:error.code || "MCP_EVIDENCE_READ_FAILED",stage:error.stage,requestId:error.requestId});
      if (observation.state === "awaitingEvidence") observation.state = "evidenceIncomplete";
    };
    for (let attempt = 0; attempt < 3; attempt++) {
      let runs;
      try {
        runs = await read("streams/runs/list", {id:streamId,size:50}, fleetNodeId);
      } catch (error) {
        if (!observation) throw error;
        evidenceFailed("streams/runs/list", error);
        return observation;
      }
      const nativeEdge = Array.isArray(runs.list);
      const rows = nativeEdge ? runs.list : runs.items;
      if (!Array.isArray(rows)) throw new Error("unexpected streams/runs/list response for the selected target");
      const matching = rows.filter(r => String(r.release) === String(release) &&
        r.entryId === entryId && Number(r.createdAt) >= since)
        .sort((a,b) => Number(b.createdAt)-Number(a.createdAt));
      observation = {state:"awaitingEvidence",streamId,release,entryId,collectionId,since,
        runs:matching.slice(0,8).map(r => {
          const run = {id:r.id,status:r.status,release:r.release,entryId:r.entryId,trigger:r.trigger,
            createdAt:r.createdAt,finishedAt:r.finishedAt,error:runError(r.error),errorCode:r.errorCode,
            diagnostics:runDiagnostics(r.diagnostics)};
          if (r.delivery) {
            run.delivery = strings(r.delivery, ["stage"]);
            if (run.delivery && Number.isSafeInteger(r.delivery.at) && r.delivery.at >= 0) run.delivery.at = r.delivery.at;
          }
          if (nativeEdge && r.summary && typeof r.summary === "object") {
            run.summary = strings(r.summary, ["commitScope","phase"]);
            if (run.summary) {
              if (typeof r.summary.committed === "boolean") run.summary.committed = r.summary.committed;
              if (Array.isArray(r.summary.targets)) run.summary.targets = r.summary.targets.filter(t => t && typeof t === "object" && !Array.isArray(t)).map(t => {
                const target = strings(t, ["collectionId","location","status"]);
                if (typeof t.centerCommitted === "boolean") target.centerCommitted = t.centerCommitted;
                if (target.location === "cloud" && typeof t.errorCode === "string" &&
                    /^(?:STREAM|CLOUD)_OUTPUT_[A-Z_]{1,60}$/.test(t.errorCode)) target.errorCode = t.errorCode;
                return target;
              });
            }
          }
          return run;
        }),records:observation ? observation.records : [],readback:"unverified",releaseVerified:false,evidenceErrors:[]};
      const latest = observation.runs[0];
      if (latest && ["failed","partial-failure"].includes(latest.status)) observation.state = "runFailed";
      if (latest && ["unknown","result-unknown"].includes(latest.status)) observation.state = "outcomeUnknown";
      if (latest && latest.status === "completed" && latest.diagnostics && latest.diagnostics.publication) {
        const status = latest.diagnostics.publication.status;
        if (status === "failed") observation.state = "postCommitFailed";
        if (status === "unknown" || status === "unconfirmed") observation.state = "postCommitUnconfirmed";
      }
      let delivered;
      if (cloudOutput && nativeEdge && latest && latest.status === "succeeded") {
        for (const run of matching) {
          const targets = run.summary && run.summary.targets;
          if (run.status !== "succeeded" || !Array.isArray(targets)) continue;
          const outputs = targets.filter(target => target && target.location === "cloud" && target.collectionId === collectionId);
          if (!outputs.length) continue;
          if (outputs.some(target => target.status === "deliveryFailed")) observation.state = "deliveryBlocked";
          else if (outputs.every(target => target.centerCommitted === true)) delivered = run;
          break;
        }
      }
      if (!cloudOutput || delivered) {
        try {
          const page = await read("collections/"+collectionId+"/records:find", {filter,limit:10,sort:[["_meta.updatedAt",-1]]}, cloudOutput ? undefined : fleetNodeId);
          if (!Array.isArray(page.items)) throw new Error("unexpected records:find response");
          observation.records = page.items.filter(r => Number(r.updatedAt) >= since)
            .map(r => ({id:r.id, updatedAt:r.updatedAt, revision:r.revision}));
          observation.readback = observation.records.length ? "observed" : "empty";
        } catch (error) {
          observation.readback = "unavailable";
          evidenceFailed("records:find", error);
        }
      }
      try {
        const current = await read("streams/documents/get", {id:streamId}, fleetNodeId);
        if (!current || current.activeRelease === undefined) throw new Error("unexpected streams/documents/get response");
        if (String(current.activeRelease) !== String(release)) {
          return {...observation,state:"releaseChanged",activeRelease:current.activeRelease};
        }
        observation.releaseVerified = true;
      } catch (error) {
        evidenceFailed("streams/documents/get", error);
      }
      if (observation.state !== "awaitingEvidence") return observation;
      const completed = cloudOutput ? delivered : matching.find(r => {
        if (!latest || latest.status !== (nativeEdge ? "succeeded" : "completed")) return false;
        if (!nativeEdge) return r.status === "completed";
        if (r.status !== "succeeded") return false;
        // An Edge timer may complete without writing after its checkpoint.
        const targets = r.summary && r.summary.targets;
        return !Array.isArray(targets) || targets.some(target => target && target.collectionId === collectionId);
      });
      if (completed && observation.records.length) {
        observation.completedRunId = completed.id;
        observation.state = "runAndRecordsObserved";
        break;
      }
      if (attempt < 2) __observationPause();
    }
    return observation;
  },
`
