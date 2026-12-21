import type { useTranslate } from '@/hooks';
import type { WorkflowAction, WorkflowTrace } from './program-workflow';

export type StepVisualState = 'idle' | 'incomplete' | 'warning' | 'failed' | 'passed' | 'stopped' | 'skipped';

export interface StepTestFailure {
  stepId?: string;
  message: string;
}

export function workflowFailureMessage(
  action: WorkflowAction | undefined,
  message: string,
  t: ReturnType<typeof useTranslate>
) {
  if (action?.kind === 'device-write' && action.operation === 'publish' && action.topic) {
    if (message === 'Expected a nonempty, exact MQTT publish topic') return t('Workflow.issue.mqttPublishTopic');
    if (message === 'Reserved local broker topic') return t('Workflow.issue.localBrokerPublishTopic');
  }
  return message || t('SourceStream.executionFailed');
}

const STEP_ERROR_PATTERN = /\bStep\s+([a-zA-Z][\w-]*):\s*([\s\S]+)/;

/** Extract step ID and human-readable message from runtime error strings like "Step step-1: HTTP request failed: 502". */
export function parseStepTestFailure(rawMessage?: string, fallbackStepId?: string): StepTestFailure {
  const trimmed = (rawMessage ?? '').trim();
  if (!trimmed) return { stepId: fallbackStepId, message: '' };
  const match = STEP_ERROR_PATTERN.exec(trimmed);
  if (match) {
    return {
      stepId: match[1],
      message: match[2].trim(),
    };
  }
  return {
    stepId: fallbackStepId,
    message: trimmed,
  };
}

export type OutputSummary =
  { kind: 'items'; count: number } | { kind: 'fields'; count: number } | { kind: 'scalar'; text: string } | undefined;

/** Produce a compact single-token summary of a step's test output for display on the workflow node. */
export function summarizeTraceOutput(output: unknown): OutputSummary {
  if (output === undefined || output === null) return undefined;
  if (Array.isArray(output)) {
    return { kind: 'items', count: output.length };
  }
  if (typeof output === 'object') {
    const record = output as Record<string, unknown>;
    if (Array.isArray(record.records)) {
      return { kind: 'items', count: record.records.length };
    }
    if (typeof record.count === 'number' && Number.isFinite(record.count)) {
      return { kind: 'items', count: record.count };
    }
    const keys = Object.keys(record);
    if (keys.length > 0) {
      return { kind: 'fields', count: keys.length };
    }
    return undefined;
  }
  const text = String(output).trim();
  if (!text) return undefined;
  return { kind: 'scalar', text: text.length > 24 ? `${text.slice(0, 24)}…` : text };
}

/** Determine whether a step is downstream of an earlier failed or stopped step in the current test trace. */
export function isDownstreamBlockedByTrace(
  stepIds: string[],
  currentStepId: string,
  results: WorkflowTrace[],
  testFailure?: StepTestFailure
): boolean {
  const currentIdx = stepIds.indexOf(currentStepId);
  if (currentIdx <= 0) return false;
  const hasTrace = results.some((item) => item.id === currentStepId);
  if (hasTrace) return false;
  if (testFailure?.stepId === currentStepId) return false;

  for (let i = 0; i < currentIdx; i++) {
    const id = stepIds[i];
    if (testFailure?.stepId && testFailure.stepId === id) return true;
    const trace = results.find((item) => item.id === id);
    if (trace?.failed || trace?.stopped) return true;
  }
  return false;
}
