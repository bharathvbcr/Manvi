import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import {
  checkHardeningLedger,
  isValidAffectedTags,
  isValidFixedIn,
} from "./check-hardening-ledger.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

describe("hardening ledger tag validators", () => {
  it("accepts valid Affected Tags expressions", () => {
    for (const value of [
      "`<v0.0.1`",
      "`<=v0.0.5`",
      "`v0.0.1–v0.0.2`",
      "`v0.1.0-v0.1.2`",
      "`v0.1.0..v0.1.2`",
      "`v0.1.x`",
      "`v0.1.0`, `v0.2.0`",
      "v0.1.0–v0.1.1, v0.2.0",
    ]) {
      assert.equal(isValidAffectedTags(value), true, value);
    }
  });

  it("rejects empty or non-semver Affected Tags values", () => {
    for (const value of ["", "   ", "TBD", "main", "0.1.0", "v0.1", "latest", "v0.01.0"]) {
      assert.equal(isValidAffectedTags(value), false, value);
    }
  });

  it("accepts valid Fixed In expressions", () => {
    for (const value of ["`v0.0.1`", "`v0.0.3`", "`v0.1.2`, `v0.2.1`", "v0.1.2, v0.2.1", "`unreleased`", "unreleased"]) {
      assert.equal(isValidFixedIn(value), true, value);
    }
  });

  it("rejects empty or non-semver Fixed In values", () => {
    for (const value of ["", " ", "main", "next", "v0.1", "0.1.2", "<v0.1.0", "v0.1.x"]) {
      assert.equal(isValidFixedIn(value), false, value);
    }
  });
});

describe("checkHardeningLedger", () => {
  it("fails when Affected Tags or Fixed In columns are missing", () => {
    const md = [
      "| Defect Pattern | Failure Mode & Consequence | Resolution & Hardened Invariant | Verified In |",
      "|---|---|---|---|",
      "| **Example** | Bad | Fixed | `test.go` |",
    ].join("\n");
    const res = checkHardeningLedger(md, "fixture.md");
    assert.ok(res.errors.some((e) => e.includes("Affected Tags")));
    assert.ok(res.errors.some((e) => e.includes("Fixed In")));
  });

  it("fails when a row has invalid tag metadata", () => {
    const md = [
      "| Defect Pattern | Failure Mode & Consequence | Resolution & Hardened Invariant | Verified In | Affected Tags | Fixed In |",
      "|---|---|---|---|---|---|",
      "| **Example** | Bad | Fixed | `test.go` | `unknown` | `main` |",
    ].join("\n");
    const res = checkHardeningLedger(md, "fixture.md");
    assert.equal(res.errors.length, 2, JSON.stringify(res.errors));
    assert.ok(res.errors[0].includes("invalid Affected Tags"));
    assert.ok(res.errors[1].includes("invalid Fixed In"));
  });

  it("passes on docs/HARDENING_LEDGER.md", () => {
    const content = readFileSync(path.join(REPO_ROOT, "docs", "HARDENING_LEDGER.md"), "utf8");
    const res = checkHardeningLedger(content, "docs/HARDENING_LEDGER.md");
    assert.deepEqual(res.errors, []);
    assert.ok(res.tables >= 20, `expected >= 20 tables, got ${res.tables}`);
    assert.ok(res.rows >= 200, `expected >= 200 rows, got ${res.rows}`);
  });
});
