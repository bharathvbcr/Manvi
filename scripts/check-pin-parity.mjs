#!/usr/bin/env node
/**
 * Pin parity and lag gate for Manvi.
 *
 * Verifies:
 *   1. scripts/module-pins.txt and manvi/go.mod agree on DevCouncil & gusset pins.
 *   2. manvi/go.mod declares `go 1.27.0` and `toolchain go1.27.5`
 *      (or the active release-train manifest's target Go toolchain).
 *   3. When an active release-train manifest is supplied (--manifest or sibling
 *      ../DevCouncil/release-train.json), local pins agree with the manifest.
 *   4. When local upstream checkouts or lag overrides are available, no pin
 *      lags upstream HEAD past the configured commit limit.
 */
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

const DEFAULT_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
// The language floor and the toolchain are pinned apart: CONTRIBUTING.md and
// scripts/check-go-toolchain.mjs forbid a patch release on the `go` line.
const DEFAULT_GO = "1.27.0";
const DEFAULT_TOOLCHAIN = "go1.27.5";
const DEFAULT_MAX_LAG = 50;
const SHA40_RE = /^[0-9a-f]{40}$/;

/**
 * Parse scripts/module-pins.txt.
 * @param {string} text
 * @returns {Record<string, string>}
 */
export function parseModulePins(text) {
  /** @type {Record<string, string>} */
  const pins = {};
  for (const raw of text.split("\n")) {
    const line = raw.trim();
    if (!line || line.startsWith("#")) continue;
    const [name, , sha] = line.split("\t");
    if (name && sha) pins[name] = sha.trim();
  }
  return pins;
}

/**
 * Parse go directive, toolchain directive, and module requirements from go.mod.
 * @param {string} text
 */
export function parseGoMod(text) {
  const goVersion = /^go\s+(\S+)\s*$/m.exec(text)?.[1] ?? null;
  const toolchain = /^toolchain\s+(\S+)\s*$/m.exec(text)?.[1] ?? null;
  /** @type {Record<string, string>} */
  const requires = {};
  for (const m of text.matchAll(/^\s*(?:require\s+)?(github\.com\/bharathvbcr\/\S+)\s+(\S+)/gm)) {
    requires[m[1]] = m[2];
  }
  return { goVersion, toolchain, requires };
}

/**
 * Extract 12-char commit from a Go pseudo-version.
 * @param {string | undefined} ver
 * @returns {string | null}
 */
export function pseudoCommit12(ver) {
  if (!ver) return null;
  const m = /-([0-9a-f]{12})$/.exec(ver);
  return m ? m[1] : null;
}

/**
 * @param {string} repoDir
 * @param {string} pinnedSha
 * @returns {number | null}
 */
function measureLocalCommitLag(repoDir, pinnedSha) {
  if (!existsSync(path.join(repoDir, ".git"))) return null;
  try {
    const out = execFileSync("git", ["-C", repoDir, "rev-list", "--count", `${pinnedSha}..HEAD`], {
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
    const n = Number.parseInt(out, 10);
    return Number.isNaN(n) ? null : n;
  } catch {
    return null;
  }
}

/**
 * Run Manvi pin parity and lag checks.
 * @param {object} [opts]
 * @param {string} [opts.root]
 * @param {string} [opts.manifestPath]
 * @param {string} [opts.localWorkspace]
 * @param {number} [opts.maxLag]
 * @param {Record<string, number>} [opts.lagOverrides]
 */
export function checkManviParity({
  root = DEFAULT_ROOT,
  manifestPath = "",
  localWorkspace = "",
  maxLag,
  lagOverrides = {},
} = {}) {
  /** @type {string[]} */
  const errors = [];

  let manifest = null;
  const resolvedManifest = manifestPath || (localWorkspace ? path.join(localWorkspace, "DevCouncil", "release-train.json") : "");
  if (resolvedManifest && existsSync(resolvedManifest)) {
    try {
      manifest = JSON.parse(readFileSync(resolvedManifest, "utf8"));
    } catch (err) {
      errors.push(`failed to parse manifest ${resolvedManifest}: ${err instanceof Error ? err.message : String(err)}`);
    }
  }

  const expectedGo = manifest?.toolchains?.go ?? DEFAULT_GO;
  const expectedToolchain = manifest?.toolchains?.go_toolchain ?? DEFAULT_TOOLCHAIN;
  const ceiling = Number.isInteger(maxLag) ? maxLag : (manifest?.lag_limits?.max_commits ?? DEFAULT_MAX_LAG);

  const pinsPath = path.join(root, "scripts", "module-pins.txt");
  if (!existsSync(pinsPath)) {
    return { ok: false, errors: ["missing scripts/module-pins.txt"] };
  }
  const modulePins = parseModulePins(readFileSync(pinsPath, "utf8"));

  for (const upstream of ["DevCouncil", "gusset"]) {
    if (!SHA40_RE.test(modulePins[upstream] ?? "")) {
      errors.push(`scripts/module-pins.txt: ${upstream} pin must be a 40-char lowercase SHA`);
    }
  }

  const needsExplicitToolchain = expectedToolchain !== `go${expectedGo}`;
  for (const rel of ["manvi/go.mod"]) {
    const full = path.join(root, rel);
    if (!existsSync(full)) continue;
    const parsed = parseGoMod(readFileSync(full, "utf8"));
    if (parsed.goVersion !== expectedGo) {
      errors.push(`${rel}: declares go ${parsed.goVersion ?? "(missing)"}, expected go ${expectedGo}`);
    }
    if (needsExplicitToolchain) {
      if (!parsed.toolchain) {
        errors.push(`${rel}: missing toolchain directive (expected toolchain ${expectedToolchain})`);
      } else if (parsed.toolchain !== expectedToolchain) {
        errors.push(`${rel}: declares toolchain ${parsed.toolchain}, expected toolchain ${expectedToolchain}`);
      }
    } else if (parsed.toolchain && parsed.toolchain !== expectedToolchain) {
      errors.push(`${rel}: declares toolchain ${parsed.toolchain}, expected toolchain ${expectedToolchain}`);
    }

    if (rel === "manvi/go.mod") {
      const dcVer = parsed.requires["github.com/bharathvbcr/DevCouncil/backend/go_orchestrator"];
      const dcRev12 = pseudoCommit12(dcVer);
      if (!dcRev12 || !modulePins.DevCouncil?.startsWith(dcRev12)) {
        errors.push(
          `internal pin conflict: manvi/go.mod pins DevCouncil at ${dcVer ?? "(missing)"} while scripts/module-pins.txt pins ${modulePins.DevCouncil ?? "(missing)"}`,
        );
      }
      const gusVer = parsed.requires["github.com/bharathvbcr/gusset"];
      const gusRev12 = pseudoCommit12(gusVer);
      if (!gusRev12 || !modulePins.gusset?.startsWith(gusRev12)) {
        errors.push(
          `internal pin conflict: manvi/go.mod pins gusset at ${gusVer ?? "(missing)"} while scripts/module-pins.txt pins ${modulePins.gusset ?? "(missing)"}`,
        );
      }
    }
  }

  if (manifest?.upstreams) {
    for (const upstream of ["DevCouncil", "gusset"]) {
      const expectedSha = manifest.upstreams[upstream]?.commit;
      if (expectedSha && modulePins[upstream] !== expectedSha) {
        errors.push(
          `manifest mismatch: scripts/module-pins.txt pins ${upstream} at ${modulePins[upstream]} but active release-train manifest expects ${expectedSha}`,
        );
      }
    }
  }

  for (const upstream of ["DevCouncil", "gusset"]) {
    const pinnedSha = modulePins[upstream];
    if (!pinnedSha) continue;
    let commitsBehind = null;
    if (Object.prototype.hasOwnProperty.call(lagOverrides, upstream)) {
      commitsBehind = lagOverrides[upstream];
    } else if (localWorkspace) {
      commitsBehind = measureLocalCommitLag(path.join(localWorkspace, upstream), pinnedSha);
    }
    if (commitsBehind !== null && commitsBehind > ceiling) {
      errors.push(
        `upstream ${upstream} pin ${pinnedSha.slice(0, 12)} lags HEAD by ${commitsBehind} commits (limit: ${ceiling})`,
      );
    }
  }

  return { ok: errors.length === 0, errors };
}

function main(argv) {
  let root = DEFAULT_ROOT;
  let manifestPath = "";
  let localWorkspace = "";
  let maxLag;

  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--root") root = path.resolve(argv[++i] ?? "");
    else if (arg === "--manifest") manifestPath = path.resolve(argv[++i] ?? "");
    else if (arg === "--local-workspace") localWorkspace = path.resolve(argv[++i] ?? "");
    else if (arg === "--max-lag") maxLag = Number.parseInt(argv[++i] ?? "", 10);
    else {
      console.error(`check-pin-parity: unknown argument: ${arg}`);
      return 2;
    }
  }

  const res = checkManviParity({ root, manifestPath, localWorkspace, maxLag });
  if (res.ok) {
    console.log("check-pin-parity: OK (Manvi pins and toolchains aligned)");
    return 0;
  }
  for (const err of res.errors) {
    console.error(`check-pin-parity: FAIL: ${err}`);
  }
  return 1;
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exit(main(process.argv.slice(2)));
}
