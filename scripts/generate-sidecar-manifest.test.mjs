import assert from "node:assert/strict";
import crypto from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import {
  MANVI_BINARIES,
  MANVI_TARGETS,
  buildSignedManviManifest,
  canonicalSidecarManifestPayload,
  parseSigningKey,
} from "./generate-sidecar-manifest.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const GOLDEN_PATH = path.join(REPO_ROOT, "protocols", "sidecar-manifest", "golden.v1.json");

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

test("canonical golden fixture matches 6-line payload bytes, Ed25519 signatures, and MANVI_TARGETS", () => {
  const rawGolden = readFileSync(GOLDEN_PATH, "utf8");
  const siblingDevCouncilGolden = path.resolve(
    REPO_ROOT,
    "..",
    "DevCouncil",
    "protocols",
    "sidecar-manifest",
    "golden.v1.json",
  );
  if (existsSync(siblingDevCouncilGolden)) {
    assert.equal(
      rawGolden,
      readFileSync(siblingDevCouncilGolden, "utf8"),
      "Manvi golden fixture must match DevCouncil/protocols/sidecar-manifest/golden.v1.json byte-for-byte",
    );
  }

  const golden = JSON.parse(rawGolden);
  assert.equal(golden.schema_version, 1);

  const privateKey = parseSigningKey(golden.test_keypair.seed_hex);
  const publicKey = crypto.createPublicKey(privateKey);
  const spki = publicKey.export({ format: "der", type: "spki" });
  assert.equal(spki.subarray(spki.length - 32).toString("hex"), golden.test_keypair.public_key_hex);

  for (const key of ["devmap", "manvi"]) {
    const entry = golden[key];
    const payload = canonicalSidecarManifestPayload(entry.manifest);
    assert.equal(payload.toString("utf8"), entry.canonical_payload);
    assert.equal(
      crypto.createHash("sha256").update(payload).digest("hex"),
      entry.canonical_payload_sha256,
    );
    const sig = Buffer.from(entry.manifest.signature, "base64");
    assert.equal(sig.length, 64);
    assert.equal(crypto.verify(null, payload, publicKey, sig), true);
    assert.equal(crypto.sign(null, payload, privateKey).toString("base64"), entry.manifest.signature);

    const tampered = { ...entry.manifest, workbench_schema: entry.manifest.workbench_schema + 1 };
    assert.equal(crypto.verify(null, canonicalSidecarManifestPayload(tampered), publicKey, sig), false);
  }

  // Verify golden manvi targets & formats align with MANVI_TARGETS (4 Unix raw targets, no Windows).
  assert.deepEqual(
    golden.manvi.manifest.assets.map((a) => ({ target: a.target, format: a.format })),
    MANVI_TARGETS.map(({ target, format }) => ({ target, format })),
  );
  assert.ok(golden.manvi.manifest.assets.every((a) => !a.target.includes("windows")));
});

test("buildSignedManviManifest parses DevCouncil v1.json with sources, csr_graph_version, and resolution_reuse_epoch", () => {
  const dir = makeTempDir();
  try {
    const tag = "v0.1.4";
    writeAllFixtures(dir, tag);
    const { privateKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();

    const schemaFile = path.join(dir, "schema-v1-with-sources.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        schema_version: 1,
        devmap_store: { current_schema_version: 37, min_reader_schema_version: 25 },
        devmap_formats: {
          extraction_schema_version: "102",
          stack_lease_format: 2,
          csr_graph_version: 2,
          resolution_reuse_epoch: "33",
        },
        dc_store: { schema_version: 12, workbench_schema: 15 },
        sources: {
          "devmap_store.current_schema_version": {
            file: "devmap-store/src/schema.rs",
            constant: "CURRENT_SCHEMA_VERSION",
            label: "devmap store",
          },
          "devmap_formats.csr_graph_version": {
            file: "devmap-store/src/csr/graph.rs",
            constant: "DC_GRAPH_VERSION",
            label: "csr graph",
          },
        },
      }),
    );

    const manifest = buildSignedManviManifest({
      tag,
      artifactsDir: dir,
      signingKeyRaw: pem,
      schemaFile,
    });

    assert.equal(manifest.devmap_store_schema, 37);
    assert.equal(manifest.dc_store_schema, 12);
    assert.equal(manifest.workbench_schema, 15);

    const siblingSchemaV1 = path.resolve(
      REPO_ROOT,
      "..",
      "DevCouncil",
      "protocols",
      "schema-versions",
      "v1.json",
    );
    if (existsSync(siblingSchemaV1)) {
      const siblingManifest = buildSignedManviManifest({
        tag,
        artifactsDir: dir,
        signingKeyRaw: pem,
        schemaFile: siblingSchemaV1,
      });
      assert.ok(Number.isSafeInteger(siblingManifest.devmap_store_schema) && siblingManifest.devmap_store_schema > 0);
      assert.ok(Number.isSafeInteger(siblingManifest.dc_store_schema) && siblingManifest.dc_store_schema > 0);
      assert.ok(Number.isSafeInteger(siblingManifest.workbench_schema) && siblingManifest.workbench_schema > 0);
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
