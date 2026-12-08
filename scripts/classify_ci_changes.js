#!/usr/bin/env node
'use strict';

const { execFileSync } = require('node:child_process');

/**
 * Expands either plain file paths or `git diff --name-status -M` lines
 * (accounting for both old and new paths on renames/copies, plus deletions).
 * Returns null on malformed diff records (e.g. rename/copy missing either path).
 */
function expandDiffLines(lines) {
  const paths = [];
  for (const rawLine of lines) {
    const line = String(rawLine || '').trimEnd();
    if (!line.trim()) continue;

    if (/^[RC][0-9]*\t/.test(line)) {
      const parts = line.split('\t');
      if (parts.length !== 3 || !parts[1].trim() || !parts[2].trim()) {
        return null;
      }
      paths.push(parts[1].trim(), parts[2].trim());
    } else if (/^[AMDTU][0-9]*\t/.test(line)) {
      const parts = line.split('\t');
      if (parts.length !== 2 || !parts[1].trim()) {
        return null;
      }
      paths.push(parts[1].trim());
    } else if (/^[AMDTRCU][0-9]*(\s|$)/.test(line)) {
      // Status-like prefix without valid tab-separated path(s)
      return null;
    } else {
      paths.push(line.trim());
    }
  }
  return paths;
}

/**
 * Classifies changes between baseSha and testedSha in a git repository,
 * falling back to comprehensive verification if the comparison cannot be established.
 */
function classifyGitRevisionRange(repoDir, baseSha, testedSha, options = {}) {
  const fullFallback = (reason) => ({
    full: true,
    core: true,
    cloud: true,
    kiosk: true,
    emulator: true,
    frontend: true,
    reason
  });

  if (options.forceFull) {
    return fullFallback('forced-full-verification');
  }
  if (!baseSha || !testedSha) {
    return fullFallback('missing-base-or-tested-sha');
  }

  try {
    execFileSync('git', ['cat-file', '-e', `${baseSha}^{commit}`], { cwd: repoDir, stdio: 'pipe' });
    execFileSync('git', ['cat-file', '-e', `${testedSha}^{commit}`], { cwd: repoDir, stdio: 'pipe' });
    const mergeBase = execFileSync('git', ['merge-base', baseSha, testedSha], { cwd: repoDir, encoding: 'utf8', stdio: ['pipe', 'pipe', 'pipe'] }).trim();
    if (!mergeBase) {
      return fullFallback('empty-merge-base');
    }
    const diffOut = execFileSync('git', ['diff', '--name-status', '-M', mergeBase, testedSha], { cwd: repoDir, encoding: 'utf8', stdio: ['pipe', 'pipe', 'pipe'] });
    const lines = diffOut.split(/\r?\n/).filter((l) => l.trim().length > 0);
    if (lines.length === 0) {
      return fullFallback('empty-git-diff');
    }
    const result = classifyChangedFiles(lines);
    result.mergeBase = mergeBase;
    return result;
  } catch (_) {
    return fullFallback('git-revision-comparison-failed');
  }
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
      if (/^cloud-backend\/(.*(staff_auth|availability)|cmd\/server\/(main|session_handler)\.go$|internal\/ws\/hub\.go$)/.test(filePath)) {
        result.frontend = true;
      }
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
      if (/^frontend\/(login\.html|admin\.html|attendant\.html|(js|css)\/(staff_|login\.|admin\.|attendant\.))/.test(filePath)) {
        result.cloud = true;
      }
    } else if (/^tests\//.test(filePath)) {
      result.frontend = true;
      result.cloud = true;
    } else if (docOnlyTriggers.some((re) => re.test(filePath))) {
      // Docs-only changes still run `core` lightweight gate.
    } else {
      return { ...fullResult, reason: `unclassified-path:${filePath}` };
    }
  }

  return result;
}

function parseArgs(argv) {
  const opts = { forceFull: false, gitDiff: false, baseSha: '', testedSha: '', files: [] };
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (arg === '--full') {
      opts.forceFull = true;
    } else if (arg === '--git-diff') {
      opts.gitDiff = true;
      opts.baseSha = argv[i + 1] || '';
      opts.testedSha = argv[i + 2] || '';
      i += 2;
    } else if (arg !== '') {
      opts.files.push(arg);
    }
  }
  return opts;
}

if (require.main === module) {
  const fs = require('fs');
  const opts = parseArgs(process.argv.slice(2));
  let out;
  if (opts.gitDiff) {
    out = classifyGitRevisionRange(process.cwd(), opts.baseSha, opts.testedSha, { forceFull: opts.forceFull });
  } else {
    let files = opts.files;
    if (files.length === 0 && !opts.forceFull) {
      const stdin = fs.readFileSync(0, 'utf8');
      files = stdin.split(/\r?\n/).map((s) => s.trim()).filter(Boolean);
    }
    out = classifyChangedFiles(files, { forceFull: opts.forceFull });
  }
  process.stdout.write(JSON.stringify(out) + '\n');
}

module.exports = { classifyChangedFiles, classifyGitRevisionRange, expandDiffLines };
