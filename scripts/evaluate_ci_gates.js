#!/usr/bin/env node
'use strict';

/**
 * Evaluates aggregate CI verification gate outcomes.
 * Enforces:
 * - detect-changes must succeed
 * - `full` and all `req_*` outputs must be strictly `'true'` or `'false'`
 * - `core` must always be required (`'true'`)
 * - when `full === 'true'`, every component must be required (`'true'`)
 * - every required component must have result `'success'` (not failure, cancelled, or skipped)
 * - non-required components must have result `'skipped'` or `'success'`
 */
function evaluateAggregateGates(env) {
  const errors = [];
  const components = ['core', 'cloud', 'kiosk', 'emulator', 'frontend'];

  if (env.DETECT_RESULT !== 'success') {
    errors.push(`detect-changes did not succeed (result=${env.DETECT_RESULT || '<missing>'})`);
  }

  if (env.IS_FULL !== 'true' && env.IS_FULL !== 'false') {
    errors.push(`missing or invalid full output (${env.IS_FULL || '<missing>'})`);
  }

  if (env.REQ_CORE !== 'true') {
    errors.push(`core gate must always be required (REQ_CORE=${env.REQ_CORE || '<missing>'})`);
  }

  for (const comp of components) {
    const key = comp.toUpperCase();
    const req = env[`REQ_${key}`];
    const res = env[`RES_${key}`];

    if (req !== 'true' && req !== 'false') {
      errors.push(`missing or invalid required flag for ${comp} (REQ_${key}=${req || '<missing>'})`);
      continue;
    }

    if (env.IS_FULL === 'true' && req !== 'true') {
      errors.push(`comprehensive run must require ${comp} (REQ_${key}=${req})`);
    }

    if (req === 'true' && res !== 'success') {
      errors.push(`required gate '${comp}' did not succeed (result=${res || '<missing>'})`);
    }

    if (req === 'false' && res !== 'skipped' && res !== 'success') {
      errors.push(`non-required gate '${comp}' ended in unexpected state (result=${res || '<missing>'})`);
    }
  }

  return {
    ok: errors.length === 0,
    errors
  };
}

if (require.main === module) {
  const out = evaluateAggregateGates(process.env);
  if (!out.ok) {
    for (const err of out.errors) {
      console.error(`ERROR: ${err}`);
    }
    process.exit(1);
  }
  console.log('All required verification gates succeeded.');
}

module.exports = { evaluateAggregateGates };
