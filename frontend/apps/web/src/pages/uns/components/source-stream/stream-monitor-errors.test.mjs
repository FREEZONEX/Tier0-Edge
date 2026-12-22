import test from 'node:test';
import assert from 'node:assert/strict';
import { buildMonitorErrors } from './stream-monitor-errors.ts';

test('buildMonitorErrors surfaces 24h failed runs even when 1h activity.incidents is empty', () => {
  const observation = {
    id: 1,
    revision: 3,
    activeVersion: 10,
    window: { from: 1000, to: 2000 },
    activity: { from: 1500, to: 2000, minutes: [], incidents: [] },
    diagnostics: {
      release: '10',
      streamRevision: 3,
      state: 'zeroOutput',
      stage: 'complete',
      evidence: {
        admittedRuns: 3,
        completedRuns: 0,
        failedRuns: 3,
        pendingRuns: 0,
        unknownRuns: 0,
        droppedRuns: 0,
        commitEvidenceRuns: 0,
        zeroOutputRuns: 0,
        committedWrites: 0,
        localAcceptedRuns: 0,
      },
      latestRun: null,
    },
  };
  const runs = [
    {
      id: 'run-3',
      sourceId: 0,
      streamId: 1,
      versionId: 10,
      model: 'program',
      entryId: 'collect',
      status: 'failed',
      summary: {},
      error: {
        code: 'OUTPUT_INVALID_output',
        stage: 'validate_output',
        message: 'The Stream output does not match its contract.',
        repair: 'Read the Collection schema and Stream write contract, correct the output, then redeploy.',
      },
      messageId: '',
      durationMs: 0,
      createdAt: 1900,
    },
    {
      id: 'run-2',
      sourceId: 0,
      streamId: 1,
      versionId: 10,
      model: 'program',
      entryId: 'collect',
      status: 'failed',
      summary: {},
      error: {
        code: 'OUTPUT_INVALID_output',
        stage: 'validate_output',
        message: 'The Stream output does not match its contract.',
        repair: 'Read the Collection schema and Stream write contract, correct the output, then redeploy.',
      },
      messageId: '',
      durationMs: 0,
      createdAt: 1800,
    },
  ];

  const items = buildMonitorErrors(observation, runs);
  assert.equal(items.length, 1);
  assert.equal(items[0].severity, 'error');
  assert.equal(items[0].occurrences, 2);
  assert.equal(items[0].runId, 'run-3');
  assert.equal(items[0].code, 'OUTPUT_INVALID_output');
  assert.equal(items[0].stage, 'validate_output');
  assert.equal(items[0].message, 'The Stream output does not match its contract.');
  assert.match(items[0].repair, /Collection schema/);
});

test('buildMonitorErrors enriches minute incidents with run details and includes the latest failed run', () => {
  const observation = {
    id: 2,
    revision: 1,
    activeVersion: 20,
    window: { from: 1000, to: 5000 },
    activity: {
      from: 2000,
      to: 5000,
      minutes: [],
      incidents: [
        {
          bucketStart: 4000,
          entryId: 'writeback',
          status: 'unknown',
          errorCode: 'RESULT_UNKNOWN',
          occurrences: 1,
          firstAt: 4100,
          lastAt: 4100,
          firstRunId: 'run-u1',
        },
      ],
    },
    diagnostics: {
      release: '20',
      streamRevision: 1,
      state: 'outcomeUnknown',
      stage: 'commit',
      evidence: {
        admittedRuns: 2,
        completedRuns: 0,
        failedRuns: 1,
        pendingRuns: 0,
        unknownRuns: 1,
        droppedRuns: 0,
        commitEvidenceRuns: 0,
        zeroOutputRuns: 0,
        committedWrites: 0,
        localAcceptedRuns: 0,
      },
      latestRun: {
        id: 'run-f1',
        status: 'failed',
        versionId: 20,
        createdAt: 4200,
        error: {
          code: 'SOURCE_UNREACHABLE',
          stage: 'source_read',
          message: 'OPC UA endpoint timed out after 5000ms',
          repair: 'Verify the PLC network and endpoint address.',
        },
      },
    },
  };

  const runs = [
    {
      id: 'run-u1',
      sourceId: 0,
      streamId: 2,
      versionId: 20,
      model: 'program',
      entryId: 'writeback',
      status: 'unknown',
      summary: {},
      error: {
        code: 'RESULT_UNKNOWN',
        stage: 'commit',
        message: 'Commit acknowledgement timed out.',
        repair: 'Check target system before retrying.',
      },
      messageId: '',
      durationMs: 30000,
      createdAt: 4100,
    },
  ];

  const items = buildMonitorErrors(observation, runs);
  assert.equal(items.length, 2);
  assert.equal(items[0].severity, 'error');
  assert.equal(items[0].code, 'SOURCE_UNREACHABLE');
  assert.equal(items[1].severity, 'warning');
  assert.equal(items[1].runId, 'run-u1');
  assert.equal(items[1].occurrences, 1);
  assert.equal(items[1].message, 'Commit acknowledgement timed out.');
});

test('minute counts own matching transitions including latest, while other buckets and codes remain visible', () => {
  const run = {
    id: 'a',
    status: 'failed',
    versionId: 7,
    entryId: 'collect',
    createdAt: 1000,
    diagnosticAt: 120001,
    diagnosticCode: 'EXECUTION_FAILED',
    error: { code: 'SOURCE_READ_TIMEOUT', stage: 'read', message: 'Read timed out' },
  };
  const second = { ...run, id: 'b' };
  const observation = {
    activeVersion: 7,
    window: { from: 1, to: 300000 },
    diagnostics: { latestRun: second },
    activity: {
      incidents: [
        {
          bucketStart: 120000,
          entryId: 'collect',
          status: 'failed',
          errorCode: 'EXECUTION_FAILED',
          occurrences: 2,
          firstAt: 120001,
          lastAt: 120010,
          firstRunId: 'a',
        },
      ],
    },
  };
  const unrelated = { ...run, id: 'c', diagnosticCode: 'SCRIPT_TIMEOUT', error: { code: 'SCRIPT_TIMEOUT' } };
  const previous = { ...unrelated, id: 'd', versionId: 6 };
  const otherMinute = { ...run, id: 'e', diagnosticAt: 180001 };
  const items = buildMonitorErrors(observation, [run, second, unrelated, previous, otherMinute]);
  assert.equal(
    items.reduce((total, item) => total + item.occurrences, 0),
    4
  );
  assert.equal(items.find((item) => item.code === 'EXECUTION_FAILED').occurrences, 2);
  assert.equal(buildMonitorErrors(observation, [run, second])[0].occurrences, 2);
  assert.equal(buildMonitorErrors(observation, [run])[0].occurrences, 2);
});

test('grouped failures show only the evidence of the linked receipt', () => {
  const previous = {
    id: 'older',
    status: 'failed',
    entryId: 'collect',
    createdAt: 100,
    error: { code: 'SCRIPT_REJECTION', stage: 'script', message: 'Previous' },
    diagnostics: { hostError: { operation: 'source.read', code: '42601', message: 'Query failed' } },
  };
  const current = {
    ...previous,
    id: 'newer',
    createdAt: 200,
    diagnostics: {},
    error: { code: 'SCRIPT_REJECTION', stage: 'execution', message: 'Current' },
  };
  for (const runs of [
    [previous, current],
    [current, previous],
  ]) {
    const [item] = buildMonitorErrors(undefined, runs);
    assert.equal(item.occurrences, 2);
    assert.equal(item.runId, 'newer');
    assert.equal(item.hostDetail, undefined);
    assert.equal(item.message, 'Current');
    assert.equal(item.stage, 'execution');
  }
});

test('one timeline orders shared acquisition failures and run issues by observation time within the window', () => {
  const lastFailure = { method: 'poll', scope: 'shared', stage: 'read', observedAt: 30, code: 'BadTimeout' };
  const scope = { versionId: '7', sourceId: '2', configRevision: 1, lastFailure };
  const observation = {
    activeVersion: 7,
    window: { from: 10, to: 50 },
    diagnostics: { latestRun: { id: 'old', versionId: 7, status: 'failed', createdAt: 5 } },
    opcuaAcquisition: [
      { ...scope, entryId: 'a' },
      { ...scope, entryId: 'b' },
      { ...scope, lastFailure: { ...lastFailure, observedAt: 9 } },
      { ...scope, latest: { ...lastFailure, stage: 'quality', readBatch: { bad: 1 } }, lastFailure: undefined },
    ],
  };
  const runs = [
    { id: 'script', versionId: 7, status: 'failed', createdAt: 15, error: { code: 'SCRIPT_REJECTION' } },
    { id: 'unconfirmed', versionId: 7, status: 'unknown', createdAt: 12, diagnosticAt: 40 },
  ];
  const items = buildMonitorErrors(observation, runs);
  assert.deepEqual(
    items.map((item) => [item.runId, item.lastAt]),
    [
      ['unconfirmed', 40],
      ['', 30],
      ['script', 15],
    ]
  );
  assert.equal(items[1].code, 'BadTimeout');
  assert.equal(items[1].sourceId, '2');
});

test('script messages survive error grouping alongside the original status code', () => {
  const run = {
    id: 'run-7',
    status: 'failed',
    createdAt: 127,
    error: { code: 'SCRIPT_EXCEPTION', message: 'The script failed.' },
    summary: { scriptFailure: { message: 'sensor offline' } },
  };
  const [item] = buildMonitorErrors(undefined, [run]);
  assert.equal(item.message, 'sensor offline');
  assert.equal(item.code, 'SCRIPT_EXCEPTION');
});
