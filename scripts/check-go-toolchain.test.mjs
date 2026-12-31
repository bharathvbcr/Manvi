import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import {
  DEFAULT_REPO_ROOT,
  checkGoModContent,
  checkGoToolchainRepo,
  findGoModFiles,
  parseGoModDirectives,
} from "./check-go-toolchain.mjs";

/**
 * Writes a synthetic repo tree for testing.
 * @param {Record<string, string>} files
 * @returns {string}
 */
function makeTempRepo(files) {
  const dir = mkdtempSync(path.join(tmpdir(), "manvi-go-toolchain-"));
  for (const [rel, content] of Object.entries(files)) {
    const full = path.join(dir, rel);
    mkdirSync(path.dirname(full), { recursive: true });
    writeFileSync(full, content, "utf8");
  }
  return dir;
}

describe("parseGoModDirectives", () => {
  it("parses go and toolchain directives while ignoring inline comments", () => {
    const mod = [
      "module example.com/app",
      "",
      "go 1.27.0 // language floor",
      "",
      "toolchain go1.27.5 // CI and release toolchain",
    ].join("\n");
    assert.deepEqual(parseGoModDirectives(mod), {
      goDirective: "1.27.0",
      toolchainDirective: "go1.27.5",
    });
  });
});

describe("checkGoModContent", () => {
  it("accepts go 1.27.0 with patch-pinned toolchain go1.27.5", () => {
    const mod = "module example.com/app\n\ngo 1.27.0\n\ntoolchain go1.27.5\n";
    assert.deepEqual(checkGoModContent(mod, "app/go.mod"), []);
  });

  it("accepts minor-only go 1.27 with patch-pinned toolchain go1.27.5", () => {
    const mod = "module example.com/app\n\ngo 1.27\n\ntoolchain go1.27.5\n";
    assert.deepEqual(checkGoModContent(mod, "app/go.mod"), []);
  });

  it("allows hosttelemetry/go.mod to declare minor-only go 1.27 without toolchain", () => {
    const mod = "module github.com/bharathvbcr/Manvi/hosttelemetry\n\ngo 1.27\n";
    assert.deepEqual(checkGoModContent(mod, "hosttelemetry/go.mod"), []);
  });

  it("rejects patch-pinned go directive in hosttelemetry/go.mod", () => {
    const mod = "module github.com/bharathvbcr/Manvi/hosttelemetry\n\ngo 1.27.5\n";
    const errors = checkGoModContent(mod, "hosttelemetry/go.mod");
    assert.equal(errors.length, 1);
    assert.match(errors[0], /must not patch-pin the language floor/);
  });

  it("rejects patch-pinned go directive without toolchain", () => {
    const mod = "module example.com/app\n\ngo 1.27.5\n";
    const errors = checkGoModContent(mod, "app/go.mod");
    assert.equal(errors.length, 2);
    assert.match(errors[0], /must not patch-pin the language floor/);
    assert.match(errors[1], /must declare a patch-pinned 'toolchain/);
  });

  it("rejects go 1.27.0 when toolchain directive is missing", () => {
    const mod = "module example.com/app\n\ngo 1.27.0\n";
    const errors = checkGoModContent(mod, "app/go.mod");
    assert.equal(errors.length, 1);
    assert.match(errors[0], /must declare a patch-pinned 'toolchain/);
  });

  it("holds manvi/go.mod to exactly the floor its gusset pin sets", () => {
    const mod = (go, rest = "") =>
      `module github.com/bharathvbcr/Manvi/manvi\n\ngo ${go}\n${rest}\nrequire github.com/bharathvbcr/gusset v0.0.4\n`;
    assert.deepEqual(checkGoModContent(mod("1.27.5"), "manvi/go.mod"), []);
    assert.deepEqual(checkGoModContent(mod("1.27.5", "\ntoolchain go1.27.6\n"), "manvi/go.mod"), []);
    for (const go of ["1.27.0", "1.27", "1.27.6"]) {
      assert.match(checkGoModContent(mod(go), "manvi/go.mod")[0], /must be 'go 1\.27\.5'/, go);
    }
    assert.match(
      checkGoModContent(mod("1.27.5", "\ntoolchain go1.27.5\n"), "manvi/go.mod")[0],
      /must be newer/,
    );
    assert.match(
      checkGoModContent("module m\n\ngo 1.27.5\n", "manvi/go.mod")[0],
      /no longer requires/,
    );
  });

  it("rejects non-patch-pinned or mismatched toolchain directives", () => {
    for (const tc of ["default", "local", "go1.27"]) {
      const mod = `module example.com/app\n\ngo 1.27.0\n\ntoolchain ${tc}\n`;
      const errors = checkGoModContent(mod, "app/go.mod");
      assert.equal(errors.length, 1, tc);
      assert.match(errors[0], /must be a patch-pinned Go release/);
    }

    const wrongMinor = "module example.com/app\n\ngo 1.27.0\n\ntoolchain go1.26.10\n";
    assert.match(checkGoModContent(wrongMinor, "app/go.mod")[0], /minor series/);

    const equalPatch = "module example.com/app\n\ngo 1.27.0\n\ntoolchain go1.27.0\n";
    assert.match(checkGoModContent(equalPatch, "app/go.mod")[0], /must be newer/);
  });
});

describe("checkGoToolchainRepo", () => {
  it("exempts bench/ fixture modules while checking production modules", () => {
    const dir = makeTempRepo({
      "manvi/go.mod": "module github.com/bharathvbcr/Manvi/manvi\n\ngo 1.27.5\n\nrequire github.com/bharathvbcr/gusset v0.0.4\n",
      "hosttelemetry/go.mod": "module github.com/bharathvbcr/Manvi/hosttelemetry\n\ngo 1.27\n",
      "bench/tasks_verify_gate/example/go.mod": "module fixture\n\ngo 1.22.4\n",
    });
    try {
      const files = findGoModFiles(dir);
      assert.deepEqual(files, ["hosttelemetry/go.mod", "manvi/go.mod"]);
      const res = checkGoToolchainRepo(dir);
      assert.deepEqual(res.errors, []);
      assert.equal(res.checked, 2);
    } finally {
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it("passes on the live Manvi repository", () => {
    const res = checkGoToolchainRepo(DEFAULT_REPO_ROOT);
    assert.deepEqual(res.errors, []);
    assert.ok(res.files.includes("manvi/go.mod"));
    assert.ok(res.files.includes("hosttelemetry/go.mod"));
    assert.ok(!res.files.some((f) => f.startsWith("bench/")));
  });
});
