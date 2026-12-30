package toolralph

import "go-harness/core/workflow"

// RalphMeta is the RALPH_META block the engine validates before
// running the script. Byte-equivalent to dsh
// tool-ralph/src/index.ts:78-82.
var RalphMeta = workflow.WorkflowMeta{
	Name:        "ralph-loop",
	Description: "Iterate toward one objective with a fresh child and bounded structured handoff per round.",
	Phases: []workflow.WorkflowPhase{
		{Title: "Fresh-agent rounds", Detail: "One clean child context per Ralph round."},
	},
}

// RALPH_SCRIPT is the fixed, deployment-owned orchestrator. The
// model supplies data only — it cannot alter the loop, provider
// route, schema, or handoff validation.
//
// Byte-equivalent (logical structure) to dsh
// tool-ralph/src/index.ts:88-175. We keep the script as a Go
// string constant so the validation rules are not re-implemented
// in Go (drift risk is too high).
//
// The script uses the runtime's host-side `agent()` hook, which
// enforces the structured-output contract (provider must have
// capabilities.outputSchema) — matching the dsh semantics where
// requireFreshProvider gates the loop before the script runs.
const RALPH_SCRIPT = `
const reportSchema = {
  type: 'object',
  properties: {
    status: { type: 'string', enum: ['continue', 'complete', 'blocked'] },
    summary: { type: 'string' },
    evidence: { type: 'array', items: { type: 'string' } },
    nextSteps: { type: 'array', items: { type: 'string' } },
    blocker: { type: 'string' },
  },
  required: ['status', 'summary', 'evidence', 'nextSteps', 'blocker'],
  additionalProperties: false,
};

function normalizedText(value) {
  return typeof value === 'string' && value.length > 0 && value === value.trim();
}

function normalizedList(value) {
  return Array.isArray(value) && value.every(normalizedText);
}

function validateReport(report) {
  if (report === null || typeof report !== 'object' || Array.isArray(report)) {
    throw new Error('Ralph child returned no structured round report');
  }
  if (!normalizedText(report.summary)) {
    throw new Error('Ralph round report summary must be non-empty and normalized');
  }
  if (!normalizedList(report.evidence) || !normalizedList(report.nextSteps)) {
    throw new Error('Ralph round report evidence and nextSteps must contain only non-empty normalized strings');
  }
  if (typeof report.blocker !== 'string' || report.blocker !== report.blocker.trim()) {
    throw new Error('Ralph round report blocker must be a normalized string');
  }
  switch (report.status) {
    case 'continue':
      if (report.nextSteps.length === 0 || report.blocker !== '') {
        throw new Error('a continuing Ralph report needs nextSteps and an empty blocker');
      }
      break;
    case 'complete':
      if (report.evidence.length === 0 || report.nextSteps.length !== 0 || report.blocker !== '') {
        throw new Error('a complete Ralph report needs evidence, no nextSteps, and an empty blocker');
      }
      break;
    case 'blocked':
      if (!normalizedText(report.blocker)) {
        throw new Error('a blocked Ralph report needs a concrete blocker');
      }
      break;
    default:
      throw new Error('Ralph round report status is invalid');
  }
  const serialized = JSON.stringify(report);
  if (serialized.length > args.maxHandoffChars) {
    throw new Error('Ralph round report exceeds maxHandoffChars (' + serialized.length + ' > ' + args.maxHandoffChars + ')');
  }
  return report;
}

let previous;
phase('Fresh-agent rounds');
for (let round = 1; round <= args.maxRounds; round += 1) {
  const prior = previous === undefined ? '(none — this is the first round)' : JSON.stringify(previous);
  const prompt = [
    'You are one fresh worker in a foreground Ralph loop. You receive no parent conversation and no prior child session. Do not call the ralph tool: this round already is its worker.',
    'Immutable objective:\n' + args.objective,
    'Ralph round: ' + round + ' of ' + args.maxRounds + '.',
    'The shared workspace and its current working tree are the long-term memory and source of truth. Inspect them before acting, preserve existing work, perform concrete in-scope work, and verify what you change. Treat the previous report only as a bounded handoff; confirm it against the workspace.',
    'Previous structured handoff:\n' + prior,
    'FINAL ANSWER REQUIREMENT: when you are done, you MUST call the structured_output tool with arguments { status, summary, evidence, nextSteps, blocker }. Do NOT finish with a plain-text reply — only the structured_output tool call counts as your result. status ∈ {continue, complete, blocked}. summary is a single non-empty line with no leading/trailing whitespace. evidence and nextSteps are arrays of non-empty normalized strings (no leading/trailing whitespace). blocker is "" unless status=blocked. complete requires len(evidence)≥1, len(nextSteps)=0, blocker="". continue requires len(nextSteps)≥1, blocker="".',
  ].join('\n\n');
  const rawReport = await agent(prompt, {
    label: 'Ralph round ' + round,
    phase: 'Fresh-agent rounds',
    schema: reportSchema,
  });
  if (rawReport === null) {
    return { status: 'round-failed', roundsStarted: round, lastReport: previous ?? null };
  }
  const report = validateReport(rawReport);
  if (report.status === 'complete') return { status: 'complete', roundsStarted: round, report: report };
  if (report.status === 'blocked') return { status: 'blocked', roundsStarted: round, report: report };
  previous = report;
}
return { status: 'budget-limited', roundsStarted: args.maxRounds, report: previous };
`
