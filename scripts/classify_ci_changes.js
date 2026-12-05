#!/usr/bin/env node
'use strict';

/**
 * Expands either plain file paths or `git diff --name-status -M` lines
 * (accounting for both old and new paths on renames/copies, plus deletions).
 */
function expandDiffLines(lines) {
  const paths = [];
  for (const rawLine of lines) {
    const line = String(rawLine || '').trim();
    if (!line) continue;

    // `git diff --name-status` format: "<STATUS>\t<path1>[\t<path2>]"
    if (/^[AMDTRCU][0-9]*\t/.test(line)) {
      const parts = line.split('\t').slice(1).map((p) => p.trim()).filter(Boolean);
      if (parts.length === 0) {
        return null; // Malformed diff line -> trigger fail-closed full run
      }
      paths.push(...parts);
    } else {
      paths.push(line);
    }
  }
  return paths;
}

/**
 * Classifies changed repository file paths into required CI verification gates.
 * Conservative by design: shared contracts, module/workspace deps, CI/build config,
 * empty lists, or unknown/unclassified paths trigger all verification gates.
 */
function classifyChangedFiles(lines, options = {}) {
  const fullResult = {
    full: true,
    core: true,
    cloud: true,
    kiosk: true,
    emulator: true,
    frontend: true,
    reason: options.forceFull ? 'forced-full-verification' : 'conservative-full'
  };

  if (options.forceFull) {
    return fullResult;
  }

  if (!Array.isArray(lines) || lines.length === 0) {
    return { ...fullResult, reason: 'empty-or-missing-file-list' };
  }

  const files = expandDiffLines(lines);
  if (!files || files.length === 0) {
    return { ...fullResult, reason: 'malformed-or-empty-diff-entries' };
  }

  const result = {
    full: false,
    core: true, // Always run lightweight contracts baseline + CGO sqlite ban
    cloud: false,
    kiosk: false,
    emulator: false,
    frontend: false,
    reason: 'component-scoped'
  };

  const fullTriggers = [
    /^pkg\//,
    /^go\.work(\.sum)?$/,
    /(^|\/)go\.(mod|sum)$/,
    /^\.github\/workflows\//,
    /^scripts\/verify_gate\.sh$/,
    /^scripts\/classify_ci_changes\.js$/,
    /^scripts\/evaluate_ci_gates\.js$/,
    /^Dockerfile$/,
    /^render\.yaml$/
  ];

  const docOnlyTriggers = [
    /^docs\//,
    /^[^/]+\.md$/,
    /^deploy\/supabase\/DEPLOYMENT_RUNBOOK\.md$/,
    /^\.gitignore$/
  ];

  for (const filePath of files) {
    if (fullTriggers.some((re) => re.test(filePath))) {
      return { ...fullResult, reason: `shared-or-ci-trigger:${filePath}` };
    }

    if (/^(cloud-backend|deploy\/supabase)\//.test(filePath)) {
      result.cloud = true;
    } else if (/^(kiosk-daemon|deploy\/rpi-os)\//.test(filePath)) {
      // cloud-backend/cmd/server/multi_doc_e2e_test.go builds & runs kiosk-daemon
      result.kiosk = true;
      result.cloud = true;
    } else if (/^tools\/printer-emulator\//.test(filePath)) {
      // kiosk-daemon live IPP/SNMP tests and cloud-backend E2E tests execute printer-emulator
      result.emulator = true;
      result.kiosk = true;
      result.cloud = true;
    } else if (/^frontend\//.test(filePath)) {
      result.frontend = true;
    } else if (docOnlyTriggers.some((re) => re.test(filePath))) {
      // Docs-only changes still run `core` lightweight gate.
    } else {
      return { ...fullResult, reason: `unclassified-path:${filePath}` };
    }
  }

  return result;
}

function parseArgs(argv) {
  const opts = { forceFull: false, files: [] };
  for (const arg of argv) {
    if (arg === '--full') {
      opts.forceFull = true;
    } else if (arg !== '') {
      opts.files.push(arg);
    }
  }
  return opts;
}

if (require.main === module) {
  const fs = require('fs');
  const opts = parseArgs(process.argv.slice(2));
  let files = opts.files;
  if (files.length === 0 && !opts.forceFull) {
    const stdin = fs.readFileSync(0, 'utf8');
    files = stdin.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
  }
  const out = classifyChangedFiles(files, { forceFull: opts.forceFull });
  process.stdout.write(JSON.stringify(out) + '\n');
}

module.exports = { classifyChangedFiles, expandDiffLines };
