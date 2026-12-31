#!/usr/bin/env node
/**
 * Policy check for Go module language floor (`go`) and pinned toolchain
 * (`toolchain`) directives.
 *
 * Non-fixture modules must never patch-pin the `go` directive (e.g. `go 1.27.5`),
 * because doing so breaks downstream consumers and sibling checkouts running an
 * earlier patch release under `GOTOOLCHAIN=local`. Instead, Go 1.27+ modules
 * declare a `.0` or minor-only `go` floor (e.g. `go 1.27.0`) paired with a
 * separate patch-pinned `toolchain` directive (e.g. `toolchain go1.27.5`) so
 * `actions/setup-go` and `go mod tidy` preserve both lines.
 *
 * A module cannot declare less than the modules it requires. One whose pinned
 * dependency patch-pins its own floor is listed in DEPENDENCY_FLOORS with that
 * exact version: it must declare it, and nothing newer. Its `toolchain` line is
 * optional, because `go mod tidy` drops one equal to the floor.
 *
 * Fixture modules under `bench/` are exempt. `hosttelemetry/go.mod` declares a
 * minor-only `go 1.27` floor and does not require a `toolchain` line unless it
 * adopts patch-specific CI builds (though any `toolchain` line it adds is still
 * validated).
 *
 * Exit codes: 0 holds · 1 policy violation · 2 the check could not run.
 */
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const DEFAULT_REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
export const DEFAULT_EXEMPT_PREFIXES = ["bench/"];
export const DEFAULT_OPTIONAL_TOOLCHAIN_MODULES = new Set(["hosttelemetry/go.mod"]);

/** Modules whose floor a dependency sets: the exact version, and who sets it. */
export const DEPENDENCY_FLOORS = new Map([
  ["manvi/go.mod", { go: "1.27.5", requiredBy: "github.com/bharathvbcr/gusset" }],
]);

const SKIP_DIRS = new Set([".git", "node_modules", "target", ".devmap", ".worktrees"]);
const GO_VERSION_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)(?:\.(0|[1-9]\d*))?$/;
const TOOLCHAIN_VERSION_RE = /^go(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/;

/**
 * Strips a trailing `// ...` comment from a go.mod line.
 * @param {string} line
 * @returns {string}
 */
function stripLineComment(line) {
  const idx = line.indexOf("//");
  return (idx === -1 ? line : line.slice(0, idx)).trim();
}

/**
 * Extracts `go` and `toolchain` directives from a go.mod file's text.
 * @param {string} content
 * @returns {{ goDirective: string | null, toolchainDirective: string | null }}
 */
export function parseGoModDirectives(content) {
  let goDirective = null;
  let toolchainDirective = null;
  for (const rawLine of content.split(/\r?\n/)) {
    const line = stripLineComment(rawLine);
    if (!line) continue;
    const goMatch = /^go\s+(\S+)$/.exec(line);
    if (goMatch) {
      goDirective = goMatch[1];
      continue;
    }
    const tcMatch = /^toolchain\s+(\S+)$/.exec(line);
    if (tcMatch) {
      toolchainDirective = tcMatch[1];
    }
  }
  return { goDirective, toolchainDirective };
}

/**
 * Parses a `go` directive version (`X.Y` or `X.Y.Z`).
 * @param {string} raw
 * @returns {{ major: number, minor: number, patch: number, hasPatch: boolean } | null}
 */
export function parseGoVersion(raw) {
  const m = GO_VERSION_RE.exec(raw);
  if (!m) return null;
  return {
    major: Number(m[1]),
    minor: Number(m[2]),
    patch: m[3] === undefined ? 0 : Number(m[3]),
    hasPatch: m[3] !== undefined,
  };
}

/**
 * Parses a patch-pinned `toolchain` directive (`goX.Y.Z`).
 * @param {string} raw
 * @returns {{ major: number, minor: number, patch: number } | null}
 */
export function parseToolchainVersion(raw) {
  const m = TOOLCHAIN_VERSION_RE.exec(raw);
  if (!m) return null;
  return {
    major: Number(m[1]),
    minor: Number(m[2]),
    patch: Number(m[3]),
  };
}

/**
 * Checks whether a Go version requires a separate patch-pinned toolchain (1.27+).
 * @param {{ major: number, minor: number }} ver
 * @returns {boolean}
 */
function requiresToolchain(ver) {
  return ver.major > 1 || (ver.major === 1 && ver.minor >= 27);
}

/**
 * Validates the `go` and `toolchain` directives of a single go.mod file.
 * @param {string} content
 * @param {string} relPath
 * @param {{ optionalToolchainModules?: Set<string>, dependencyFloors?: Map<string, { go: string, requiredBy: string }> }} [options]
 * @returns {string[]}
 */
export function checkGoModContent(content, relPath, options = {}) {
  const dependencyFloor = (options.dependencyFloors ?? DEPENDENCY_FLOORS).get(relPath);
  const optionalToolchainModules =
    options.optionalToolchainModules ?? DEFAULT_OPTIONAL_TOOLCHAIN_MODULES;
  const errors = [];
  const { goDirective, toolchainDirective } = parseGoModDirectives(content);

  if (!goDirective) {
    errors.push(`${relPath}: missing 'go' directive`);
    return errors;
  }

  const goVer = parseGoVersion(goDirective);
  if (!goVer) {
    errors.push(`${relPath}: invalid 'go' directive '${goDirective}'`);
    return errors;
  }

  if (dependencyFloor) {
    if (goDirective !== dependencyFloor.go) {
      errors.push(
        `${relPath}: 'go ${goDirective}' must be 'go ${dependencyFloor.go}', the floor the pinned ` +
          `${dependencyFloor.requiredBy} sets; if that pin moved, update DEPENDENCY_FLOORS`,
      );
    }
    if (!content.includes(dependencyFloor.requiredBy)) {
      errors.push(
        `${relPath}: no longer requires ${dependencyFloor.requiredBy}; remove its DEPENDENCY_FLOORS entry`,
      );
    }
  } else if (goVer.hasPatch && goVer.patch > 0) {
    errors.push(
      `${relPath}: 'go ${goDirective}' must not patch-pin the language floor; ` +
        `use 'go ${goVer.major}.${goVer.minor}.0' with 'toolchain go${goDirective}'`,
    );
  }

  const needsToolchain = 
    requiresToolchain(goVer) && !dependencyFloor && !optionalToolchainModules.has(relPath);
  if (!toolchainDirective) {
    if (needsToolchain) {
      errors.push(
        `${relPath}: Go ${goVer.major}.${goVer.minor} module must declare a patch-pinned ` +
          `'toolchain go${goVer.major}.${goVer.minor}.<patch>' directive`,
      );
    }
    return errors;
  }

  const tcVer = parseToolchainVersion(toolchainDirective);
  if (!tcVer) {
    errors.push(
      `${relPath}: 'toolchain ${toolchainDirective}' must be a patch-pinned Go release ` +
        `(expected 'toolchain go${goVer.major}.${goVer.minor}.<patch>')`,
    );
    return errors;
  }

  if (tcVer.major !== goVer.major || tcVer.minor !== goVer.minor) {
    errors.push(
      `${relPath}: 'toolchain ${toolchainDirective}' must match 'go ${goVer.major}.${goVer.minor}' minor series`,
    );
  } else if (tcVer.patch <= goVer.patch) {
    errors.push(
      `${relPath}: 'toolchain ${toolchainDirective}' must be newer than 'go ${goDirective}' ` +
        `so 'go mod tidy' preserves both directives`,
    );
  }

  return errors;
}

/**
 * Recursively locates non-exempt go.mod files under repoRoot.
 * @param {string} repoRoot
 * @param {{ exemptPrefixes?: string[] }} [options]
 * @returns {string[]}
 */
export function findGoModFiles(repoRoot, options = {}) {
  const exemptPrefixes = options.exemptPrefixes ?? DEFAULT_EXEMPT_PREFIXES;
  /** @type {string[]} */
  const found = [];

  /** @param {string} dir @param {string} relPrefix */
  function walk(dir, relPrefix) {
    const entries = readdirSync(dir, { withFileTypes: true });
    for (const entry of entries) {
      const rel = relPrefix ? `${relPrefix}/${entry.name}` : entry.name;
      if (entry.isDirectory()) {
        if (SKIP_DIRS.has(entry.name)) continue;
        if (exemptPrefixes.some((p) => `${rel}/`.startsWith(p))) continue;
        walk(path.join(dir, entry.name), rel);
      } else if (entry.isFile() && entry.name === "go.mod") {
        if (exemptPrefixes.some((p) => rel.startsWith(p))) continue;
        found.push(rel);
      }
    }
  }

  walk(repoRoot, "");
  found.sort();
  return found;
}

/**
 * Runs the Go language floor / toolchain policy across a repository.
 * @param {string} [repoRoot]
 * @param {{ exemptPrefixes?: string[], optionalToolchainModules?: Set<string> }} [options]
 * @returns {{ checked: number, files: string[], errors: string[] }}
 */
export function checkGoToolchainRepo(repoRoot = DEFAULT_REPO_ROOT, options = {}) {
  const files = findGoModFiles(repoRoot, options);
  /** @type {string[]} */
  const errors = [];
  if (files.length === 0) {
    errors.push(`no non-exempt go.mod files found under ${repoRoot}`);
    return { checked: 0, files, errors };
  }
  for (const rel of files) {
    const content = readFileSync(path.join(repoRoot, rel), "utf8");
    errors.push(...checkGoModContent(content, rel, options));
  }
  return { checked: files.length, files, errors };
}

function main() {
  let root = DEFAULT_REPO_ROOT;
  const args = process.argv.slice(2);
  for (let i = 0; i < args.length; i += 1) {
    if (args[i] === "--root" && args[i + 1]) {
      root = path.resolve(args[i + 1]);
      i += 1;
    } else {
      console.error(`check-go-toolchain: unexpected argument '${args[i]}'`);
      process.exit(2);
    }
  }

  let result;
  try {
    result = checkGoToolchainRepo(root);
  } catch (err) {
    console.error(
      `check-go-toolchain: could not scan ${root}: ${err instanceof Error ? err.message : String(err)}`,
    );
    process.exit(2);
  }

  if (result.errors.length > 0) {
    for (const err of result.errors) {
      console.error(`check-go-toolchain: ${err}`);
    }
    process.exit(1);
  }

  console.log(
    `check-go-toolchain: ok (${result.checked} module(s) checked: ${result.files.join(", ")})`,
  );
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  main();
}
