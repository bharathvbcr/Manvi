import assert from "node:assert/strict";
import crypto from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  MANVI_TARGETS,
  buildSignedManviManifest,
  canonicalSidecarManifestPayload,
} from "./generate-sidecar-manifest.mjs";

function makeTempDir() {
  return mkdtempSync(path.join(os.tmpdir(), "manvi-manifest-test-"));
}

test("buildSignedManviManifest signs 4 Unix targets, omits Windows, and verifies with Ed25519", () => {
  const dir = makeTempDir();
  try {
    const tag = "v0.1.3";
    for (const { suffix } of MANVI_TARGETS) {
      writeFileSync(path.join(dir, `manvi-${tag}-${suffix}`), `manvi-binary-${suffix}`);
    }
    // Windows binary may exist in dist/ alongside Unix binaries but must NOT enter the manifest.
    writeFileSync(path.join(dir, `manvi-${tag}-windows-amd64.exe`), "windows-binary");

    const schemaFile = path.join(dir, "schema-v1.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        devmap_store: { current_schema_version: 42 },
        dc_store: { schema_version: 11, workbench_schema: 19 },
      }),
    );

    const { privateKey, publicKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();

    const manifest = buildSignedManviManifest({
      tag,
      artifactsDir: dir,
      signingKeyRaw: pem,
      schemaFile,
    });

    assert.equal(manifest.schema_version, 1);
    assert.equal(manifest.tool, "manvi");
    assert.equal(manifest.version, tag);
    assert.equal(manifest.devmap_store_schema, 42);
    assert.equal(manifest.dc_store_schema, 11);
    assert.equal(manifest.workbench_schema, 19);
    assert.equal(manifest.assets.length, 4);
    assert.ok(
      manifest.assets.every((a) => !a.target.includes("windows") && a.format === "raw"),
      "only Unix raw binaries should be included",
    );

    const payload = canonicalSidecarManifestPayload(manifest);
    const sig = Buffer.from(manifest.signature, "base64");
    assert.equal(sig.length, 64);
    assert.equal(crypto.verify(null, payload, publicKey, sig), true);

    // Tampering with workbench_schema or any digest invalidates the signature.
    const tampered = { ...manifest, workbench_schema: 99 };
    assert.equal(
      crypto.verify(null, canonicalSidecarManifestPayload(tampered), publicKey, sig),
      false,
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("buildSignedManviManifest falls back to scripts/install.sh when DevCouncil checkout is absent", () => {
  const dir = makeTempDir();
  try {
    const tag = "v0.1.3";
    for (const { suffix } of MANVI_TARGETS) {
      writeFileSync(path.join(dir, `manvi-${tag}-${suffix}`), `manvi-binary-${suffix}`);
    }
    const { privateKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();

    const manifest = buildSignedManviManifest({
      tag,
      artifactsDir: dir,
      signingKeyRaw: pem,
      schemaFile: path.join(dir, "does-not-exist.json"),
    });

    assert.ok(Number.isSafeInteger(manifest.devmap_store_schema) && manifest.devmap_store_schema > 0);
    assert.ok(Number.isSafeInteger(manifest.dc_store_schema) && manifest.dc_store_schema > 0);
    assert.ok(Number.isSafeInteger(manifest.workbench_schema) && manifest.workbench_schema > 0);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("buildSignedManviManifest fails closed when any Unix artifact is missing", () => {
  const dir = makeTempDir();
  try {
    const { privateKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();
    assert.throws(
      () =>
        buildSignedManviManifest({
          tag: "v0.1.3",
          artifactsDir: dir,
          signingKeyRaw: pem,
        }),
      /missing required manvi release artifact/,
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("canonicalSidecarManifestPayload includes workbench_schema and reproduces golden contract signature", () => {
  const dir = makeTempDir();
  try {
    const tag = "v0.1.0";
    for (const { suffix } of MANVI_TARGETS) {
      writeFileSync(path.join(dir, `manvi-${tag}-${suffix}`), `golden-manvi-fixture:${suffix}\n`);
    }
    const schemaFile = path.join(dir, "v1.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        devmap_store: { current_schema_version: 45 },
        dc_store: { schema_version: 11, workbench_schema: 19 },
      }),
    );
    // Test-only Ed25519 seed (never used in production); matches Waylode Rust golden test.
    const testOnlySeedHex = "42".repeat(32);
    const manifest = buildSignedManviManifest({
      tag,
      artifactsDir: dir,
      signingKeyRaw: testOnlySeedHex,
      schemaFile,
    });
    const payloadText = canonicalSidecarManifestPayload(manifest).toString("utf8");
    assert.ok(
      payloadText.startsWith(
        "waylode-sidecar-manifest-v1\ntool=manvi\nversion=v0.1.0\ndevmap_store_schema=45\ndc_store_schema=11\nworkbench_schema=19\n",
      ),
      `unexpected canonical header:\n${payloadText}`,
    );
    assert.equal(
      manifest.signature,
      "HInyLVvbh79fwW5EZ4Lnk9t2uUJ9CPB8BJ4q63ezvJ52ydhkY+y4yWMCeJ8dlslFFR9DAm/D+YRBR2Mg/n3oCw==",
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
