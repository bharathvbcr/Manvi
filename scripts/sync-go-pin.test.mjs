import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { describe, it } from "node:test";
import { applyGoPinSync, validateGoVersion } from "./sync-go-pin.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

describe("Manvi sync-go-pin", () => {
  it("validates exact X.Y.Z Go patch versions", () => {
    assert.doesNotThrow(() => validateGoVersion("1.27.5"));
    assert.throws(() => validateGoVersion("1.27"), /invalid Go patch version/);
    assert.throws(() => validateGoVersion("go1.27.5"), /invalid Go patch version/);
  });

  it("updates manvi/go.mod idempotently", () => {
    const dir = mkdtempSync(path.join(tmpdir(), "manvi-go-sync-"));
    try {
      mkdirSync(path.join(dir, "manvi"), { recursive: true });
      writeFileSync(
        path.join(dir, "manvi", "go.mod"),
        readFileSync(path.join(REPO_ROOT, "manvi", "go.mod"), "utf8"),
      );

      const first = applyGoPinSync({ root: dir, goVersion: "1.27.6" });
      assert.deepEqual(first.updated, ["manvi/go.mod"]);
      assert.match(readFileSync(path.join(dir, "manvi", "go.mod"), "utf8"), /^go 1\.27\.6$/m);

      const second = applyGoPinSync({ root: dir, goVersion: "1.27.6" });
      assert.deepEqual(second.updated, []);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("sync-go-pin.yml follows least-privilege permissions and opens PRs without pushing to main", () => {
    const yaml = readFileSync(path.join(REPO_ROOT, ".github", "workflows", "sync-go-pin.yml"), "utf8");
    const jobsAt = yaml.search(/^jobs\s*:/m);
    assert.ok(jobsAt > 0);
    assert.match(yaml.slice(0, jobsAt), /^permissions:\n\s+contents: read$/m);
    assert.match(yaml, /devcouncil-go-pin-bump/);
    assert.match(yaml, /gh pr create --base main/);
    assert.doesNotMatch(yaml, /push.*origin\s+main/);
  });
});
