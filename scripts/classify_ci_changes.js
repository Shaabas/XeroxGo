#!/usr/bin/env node
'use strict';

/**
 * Classifies changed repository file paths into required CI verification gates.
 * Conservative by design: shared contracts, build/CI config, dependencies, empty lists,
 * or unknown/unclassified paths trigger all verification gates.
 */
function classifyChangedFiles(files, options = {}) {
  const fullResult = {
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

  if (!Array.isArray(files) || files.length === 0) {
    return { ...fullResult, reason: 'empty-or-missing-file-list' };
  }

  const result = {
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
    /^\.github\/workflows\//,
    /^scripts\/verify_gate\.sh$/,
    /^scripts\/classify_ci_changes\.js$/,
    /^Dockerfile$/,
    /^render\.yaml$/
  ];

  const docOnlyTriggers = [
    /^docs\//,
    /^[^/]+\.md$/,
    /^\.gitignore$/
  ];

  for (const rawPath of files) {
    const filePath = String(rawPath || '').trim();
    if (!filePath) {
      return { ...fullResult, reason: 'blank-path-entry' };
    }

    if (fullTriggers.some((re) => re.test(filePath))) {
      return { ...fullResult, reason: `shared-or-ci-trigger:${filePath}` };
    }

    if (/^(cloud-backend|deploy\/supabase)\//.test(filePath)) {
      result.cloud = true;
    } else if (/^(kiosk-daemon|deploy\/rpi-os)\//.test(filePath)) {
      result.kiosk = true;
    } else if (/^tools\/printer-emulator\//.test(filePath)) {
      result.emulator = true;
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

module.exports = { classifyChangedFiles };
