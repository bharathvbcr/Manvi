import assert from "node:assert/strict";
import { cpSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { loadContractText, verifyPinnedConsumer } from "./contracts-package.mjs";

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

describe("Manvi pinned contract packages", () => {
  it("loads devmap.mcp.schema.json with devmap_repo_map from pinned @bharathvbcr/devcouncil-contracts", () => {
    const schemaText = loadContractText("@bharathvbcr/devcouncil-contracts", "contracts/devmap.mcp.schema.json", ROOT);
    assert.ok(schemaText.includes("devmap_repo_map"), "pinned devmap.mcp.schema.json must include devmap_repo_map");
    assert.equal(
      schemaText,
      readFileSync(path.join(ROOT, "contracts", "devmap.mcp.schema.json"), "utf8"),
      "materialized contracts/devmap.mcp.schema.json must match pinned package",
    );
  });

  it("verifies all pinned packages and materialized contracts cleanly", () => {
    const result = verifyPinnedConsumer(ROOT);
    assert.equal(result.ok, true, result.errors.join("\n"));
    assert.ok(result.verifiedFiles >= 1);
  });

  it("fails closed when a materialized contract file is manually altered or unpinned", () => {
    const clone = mkdtempSync(path.join(tmpdir(), "manvi-contracts-tamper-"));
    try {
      cpSync(path.join(ROOT, "contracts"), path.join(clone, "contracts"), { recursive: true });
      assert.equal(verifyPinnedConsumer(clone).ok, true);

      // Manually altering a materialized contract file must fail verification.
      writeFileSync(path.join(clone, "contracts", "devmap.mcp.schema.json"), "{}\n");
      const altered = verifyPinnedConsumer(clone);
      assert.equal(altered.ok, false);
      assert.ok(altered.errors.some((e) => e.includes("was altered or drifted")));

      // Requesting an unpinned file must throw.
      assert.throws(
        () => loadContractText("@bharathvbcr/devcouncil-contracts", "protocols/does-not-exist.json", clone),
        /unpinned contract file/,
      );
    } finally {
      rmSync(clone, { recursive: true, force: true });
    }
  });
});
