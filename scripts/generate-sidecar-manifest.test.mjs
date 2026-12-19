import assert from "node:assert/strict";
import crypto from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  MANVI_BINARIES,
  MANVI_TARGETS,
  buildSignedManviManifest,
  canonicalSidecarManifestPayload,
} from "./generate-sidecar-manifest.mjs";

function makeTempDir() {
  return mkdtempSync(path.join(os.tmpdir(), "manvi-manifest-test-"));
}

function writeAllFixtures(dir, tag) {
  for (const { suffix, ext } of MANVI_TARGETS) {
    for (const binary of MANVI_BINARIES) {
      writeFileSync(path.join(dir, `${binary}-${tag}-${suffix}${ext}`), `${binary}-binary-${suffix}`);
    }
  }
}

test("buildSignedManviManifest signs manvi, manvi-desktop, and anthropic-account across Unix and Windows x86_64", () => {
  const dir = makeTempDir();
  try {
    const tag = "v0.1.3";
    writeAllFixtures(dir, tag);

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
    assert.equal(manifest.assets.length, 15);
    assert.ok(
      manifest.assets.every((a) => a.format === "raw"),
      "all Manvi binaries should have raw format",
    );
    for (const binary of MANVI_BINARIES) {
      assert.ok(
        manifest.assets.some((a) => a.target === "x86_64-pc-windows-msvc" && a.asset_name === `${binary}-${tag}-windows-amd64.exe`),
        `expected Windows x86_64 asset for ${binary}`,
      );
      assert.ok(
        manifest.assets.some((a) => a.target === "x86_64-unknown-linux-musl" && a.asset_name === `${binary}-${tag}-linux-amd64`),
        `expected Linux x86_64 musl asset for ${binary}`,
      );
    }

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
    writeAllFixtures(dir, tag);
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

test("buildSignedManviManifest fails closed when any required artifact is missing", () => {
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
