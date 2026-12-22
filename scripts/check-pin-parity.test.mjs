import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";
import { checkGoToolchainRepo } from "./check-go-toolchain.mjs";
import { checkManviParity } from "./check-pin-parity.mjs";

function makeManviFixture(overrides = {}) {
  const dir = mkdtempSync(path.join(tmpdir(), "manvi-pin-parity-"));
  mkdirSync(path.join(dir, "scripts"), { recursive: true });
  mkdirSync(path.join(dir, "manvi"), { recursive: true });
  mkdirSync(path.join(dir, "hosttelemetry"), { recursive: true });
  writeFileSync(
    path.join(dir, "scripts", "module-pins.txt"),
    overrides.modulePins ??
      "DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t7a38ae6409e99254fa3d2cd7a2bef97f5f6d8131\n" +
        "gusset\thttps://github.com/bharathvbcr/gusset.git\t4bf426aeaa18a3f70908b87f7385835be553bd9a\n",
  );
  writeFileSync(
    path.join(dir, "manvi", "go.mod"),
    overrides.manviGoMod ??
      "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.0\n\ntoolchain go1.27.5\n\nrequire (\n" +
        "\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-7a38ae6409e9\n" +
        "\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18\n)\n",
  );
  writeFileSync(
    path.join(dir, "hosttelemetry", "go.mod"),
    overrides.hostGoMod ?? "module github.com/bharathvbcr/Manvi/hosttelemetry\n\ngo 1.27.5\n",
  );
  return dir;
}

describe("Manvi check-pin-parity", () => {
  // Two gates read this file. When their defaults disagreed no go.mod could pass both.
  it("accepts the go.mod this repository's toolchain policy requires", () => {
    const root = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
    assert.deepEqual(checkGoToolchainRepo(root).errors, []);
    assert.deepEqual(checkManviParity({ root }).errors, []);
  });

  it("passes when pins and toolchains are aligned", () => {
    const dir = makeManviFixture();
    try {
      const res = checkManviParity({ root: dir, lagOverrides: { DevCouncil: 0, gusset: 0 } });
      assert.equal(res.ok, true, res.errors.join("\n"));
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails on internal pin conflict between module-pins.txt and manvi/go.mod", () => {
    const dir = makeManviFixture({
      modulePins:
        "DevCouncil\thttps://github.com/bharathvbcr/DevCouncil.git\t1111111111111111111111111111111111111111\n" +
        "gusset\thttps://github.com/bharathvbcr/gusset.git\t4bf426aeaa18a3f70908b87f7385835be553bd9a\n",
    });
    try {
      const res = checkManviParity({ root: dir });
      assert.equal(res.ok, false);
      assert.match(res.errors.join("\n"), /internal pin conflict/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails when toolchain directive is removed when manifest requires go_toolchain > go", () => {
    const dir = makeManviFixture({
      manviGoMod:
        "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.0\n\nrequire (\n" +
        "\tgithub.com/bharathvbcr/DevCouncil/backend/go_orchestrator v0.0.0-20261219150459-7a38ae6409e9\n" +
        "\tgithub.com/bharathvbcr/gusset v0.0.4-0.20261205023559-4bf426aeaa18\n)\n",
    });
    const manifestPath = path.join(dir, "manifest.json");
    writeFileSync(
      manifestPath,
      JSON.stringify({
        toolchains: { go: "1.27.0", go_toolchain: "go1.27.5" },
        lag_limits: { max_commits: 50 },
      }),
    );
    try {
      const res = checkManviParity({ root: dir, manifestPath });
      assert.equal(res.ok, false);
      assert.match(res.errors.join("\n"), /missing toolchain directive/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails when lag exceeds configured ceiling", () => {
    const dir = makeManviFixture();
    try {
      const res = checkManviParity({ root: dir, lagOverrides: { DevCouncil: 75, gusset: 0 } });
      assert.equal(res.ok, false);
      assert.match(res.errors.join("\n"), /lags HEAD by 75 commits \(limit: 50\)/);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });
});
