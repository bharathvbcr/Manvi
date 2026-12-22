import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import crypto from "node:crypto";
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath, pathToFileURL } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const GOLDEN_PATH = path.join(REPO_ROOT, "protocols", "sidecar-manifest", "golden.v1.json");
const DEVCOUNCIL_ROOT = process.env.DEVCOUNCIL_DIR
  ? path.resolve(process.env.DEVCOUNCIL_DIR)
  : path.resolve(REPO_ROOT, "..", "DevCouncil");
const CANONICAL_GENERATOR_PATH = path.join(DEVCOUNCIL_ROOT, "scripts", "generate-sidecar-manifest.mjs");
const CANONICAL_GOLDEN_PATH = path.join(DEVCOUNCIL_ROOT, "protocols", "sidecar-manifest", "golden.v1.json");

const EXPECTED_MANVI_TARGETS = [
  { target: "aarch64-apple-darwin", suffix: "darwin-arm64", format: "raw" },
  { target: "x86_64-apple-darwin", suffix: "darwin-amd64", format: "raw" },
  { target: "x86_64-unknown-linux-musl", suffix: "linux-amd64", format: "raw" },
  { target: "aarch64-unknown-linux-musl", suffix: "linux-arm64", format: "raw" },
];

function makeTempDir() {
  return mkdtempSync(path.join(os.tmpdir(), "manvi-manifest-test-"));
}

function writeManviFixtures(dir, tag, contentForSuffix = (suffix) => `manvi-binary-${suffix}`) {
  for (const { suffix } of EXPECTED_MANVI_TARGETS) {
    writeFileSync(path.join(dir, `manvi-${tag}-${suffix}`), contentForSuffix(suffix));
  }
}

async function loadCanonicalGenerator(t) {
  if (!existsSync(CANONICAL_GENERATOR_PATH)) {
    t.skip("sibling DevCouncil checkout not present");
    return null;
  }
  const generator = await import(pathToFileURL(CANONICAL_GENERATOR_PATH).href);
  if (typeof generator.buildSignedSidecarManifest !== "function") {
    t.skip("pinned DevCouncil checkout does not yet export buildSignedSidecarManifest");
    return null;
  }
  return generator;
}

test("forked signing script is removed and release-publish.sh delegates to DevCouncil --tool manvi", () => {
  assert.equal(
    existsSync(path.join(REPO_ROOT, "scripts", "generate-sidecar-manifest.mjs")),
    false,
    "Manvi must not maintain a forked scripts/generate-sidecar-manifest.mjs",
  );
  const publishScript = readFileSync(path.join(REPO_ROOT, "scripts", "release-publish.sh"), "utf8");
  assert.match(
    publishScript,
    /scripts\/generate-sidecar-manifest\.mjs/,
    "release-publish.sh must invoke DevCouncil's canonical scripts/generate-sidecar-manifest.mjs",
  );
  assert.match(
    publishScript,
    /--tool\s+manvi/,
    "release-publish.sh must pass --tool manvi to the canonical generator",
  );
});

test("canonical golden fixture matches DevCouncil byte-for-byte, 6-line payload bytes, Ed25519 signatures, and Unix-only MANVI targets", async () => {
  const rawGolden = readFileSync(GOLDEN_PATH, "utf8");
  if (existsSync(CANONICAL_GOLDEN_PATH)) {
    assert.equal(
      rawGolden,
      readFileSync(CANONICAL_GOLDEN_PATH, "utf8"),
      "Manvi golden fixture must match DevCouncil/protocols/sidecar-manifest/golden.v1.json byte-for-byte",
    );
  }

  const golden = JSON.parse(rawGolden);
  assert.equal(golden.schema_version, 1);

  if (!existsSync(CANONICAL_GENERATOR_PATH)) {
    // Sibling DevCouncil checkout is absent; still verify target list & golden structure.
    assert.deepEqual(
      golden.manvi.manifest.assets.map((a) => ({ target: a.target, format: a.format })),
      EXPECTED_MANVI_TARGETS.map(({ target, format }) => ({ target, format })),
    );
    assert.ok(golden.manvi.manifest.assets.every((a) => !a.target.includes("windows")));
    return;
  }

  const generator = await import(pathToFileURL(CANONICAL_GENERATOR_PATH).href);

  // Strictly rejects non-Ed25519 PEM keys.
  const { privateKey: ed448Key } = crypto.generateKeyPairSync("ed448");
  const ed448Pem = ed448Key.export({ type: "pkcs8", format: "pem" }).toString();
  assert.throws(
    () => generator.parseSigningKey(ed448Pem),
    /must be an Ed25519 key \(got ed448\)/,
  );

  const privateKey = generator.parseSigningKey(golden.test_keypair.seed_hex);
  const publicKey = crypto.createPublicKey(privateKey);
  const spki = publicKey.export({ format: "der", type: "spki" });
  assert.equal(spki.subarray(spki.length - 32).toString("hex"), golden.test_keypair.public_key_hex);

  for (const key of ["devmap", "manvi"]) {
    const entry = golden[key];
    const payload = generator.canonicalSidecarManifestPayload(entry.manifest);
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
    assert.equal(crypto.verify(null, generator.canonicalSidecarManifestPayload(tampered), publicKey, sig), false);
  }

  assert.deepEqual(
    golden.manvi.manifest.assets.map((a) => ({ target: a.target, format: a.format })),
    EXPECTED_MANVI_TARGETS.map(({ target, format }) => ({ target, format })),
  );
  assert.ok(golden.manvi.manifest.assets.every((a) => !a.target.includes("windows")));
});

test("canonical DevCouncil generator signs 4 Unix MANVI targets, omits Windows, and verifies with Ed25519", async (t) => {
  const generator = await loadCanonicalGenerator(t);
  if (!generator) return;

  const dir = makeTempDir();
  try {
    const tag = "v0.1.3";
    writeManviFixtures(dir, tag);
    // Windows binary may exist in dist/ alongside Unix binaries but must NOT enter the manifest.
    writeFileSync(path.join(dir, `manvi-${tag}-windows-amd64.exe`), "windows-binary");

    const schemaFile = path.join(dir, "schema-v1.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        devmap_store: { current_schema_version: 42 },
        dc_store: { schema_version: 12, workbench_schema: 20 },
      }),
    );

    const { privateKey, publicKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();

    const manifest = generator.buildSignedSidecarManifest({
      tool: "manvi",
      tag,
      artifactsDir: dir,
      signingKeyRaw: pem,
      schemaFile,
    });

    assert.equal(manifest.schema_version, 1);
    assert.equal(manifest.tool, "manvi");
    assert.equal(manifest.version, tag);
    assert.equal(manifest.devmap_store_schema, 42);
    assert.equal(manifest.dc_store_schema, 12);
    assert.equal(manifest.workbench_schema, 20);
    assert.equal(manifest.assets.length, 4);
    assert.ok(
      manifest.assets.every((a) => a.format === "raw"),
      "all Manvi binaries should have raw format",
    );
    assert.ok(
      manifest.assets.every((a) => !a.target.includes("windows")),
      "Windows binary must not appear in MANVI sidecar manifest",
    );

    const payload = generator.canonicalSidecarManifestPayload(manifest);
    const sig = Buffer.from(manifest.signature, "base64");
    assert.equal(sig.length, 64);
    assert.equal(crypto.verify(null, payload, publicKey, sig), true);

    // CLI invocation with --tool manvi produces the same signed structure.
    const outPath = path.join(dir, "waylode-sidecar-manifest.json");
    execFileSync(
      process.execPath,
      [
        CANONICAL_GENERATOR_PATH,
        "--tool",
        "manvi",
        "--tag",
        tag,
        "--artifacts",
        dir,
        "--out",
        outPath,
        "--schema-file",
        schemaFile,
      ],
      {
        env: {
          ...process.env,
          WAYLODE_RELEASE_MANIFEST_SIGNING_KEY: pem,
        },
      },
    );
    const fromCli = JSON.parse(readFileSync(outPath, "utf8"));
    assert.deepEqual(fromCli, manifest);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("canonical DevCouncil generator fails closed when any required artifact is missing", async (t) => {
  const generator = await loadCanonicalGenerator(t);
  if (!generator) return;

  const dir = makeTempDir();
  try {
    const { privateKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();
    assert.throws(
      () =>
        generator.buildSignedSidecarManifest({
          tool: "manvi",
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

test("canonicalSidecarManifestPayload includes workbench_schema and reproduces golden contract signature", async (t) => {
  const generator = await loadCanonicalGenerator(t);
  if (!generator) return;

  const dir = makeTempDir();
  try {
    const tag = "v0.1.0";
    writeManviFixtures(dir, tag, (suffix) => `golden-manvi-fixture:${suffix}\n`);
    const schemaFile = path.join(dir, "v1.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        devmap_store: { current_schema_version: 45 },
        dc_store: { schema_version: 12, workbench_schema: 20 },
      }),
    );
    // Test-only Ed25519 seed (never used in production); matches Waylode Rust golden test.
    const testOnlySeedHex = "42".repeat(32);
    const manifest = generator.buildSignedSidecarManifest({
      tool: "manvi",
      tag,
      artifactsDir: dir,
      signingKeyRaw: testOnlySeedHex,
      schemaFile,
    });
    const payloadText = generator.canonicalSidecarManifestPayload(manifest).toString("utf8");
    assert.ok(
      payloadText.startsWith(
        "waylode-sidecar-manifest-v1\ntool=manvi\nversion=v0.1.0\ndevmap_store_schema=45\ndc_store_schema=12\nworkbench_schema=20\n",
      ),
      `unexpected canonical header:\n${payloadText}`,
    );
    assert.equal(
      manifest.signature,
      "l8PyfvTBshO+j8fXIMxCVR9dGj90QyZPYjcQVA426wOjFog4oF4JO5SbhPDNLeTER2tE0yxNjU5S99Ibdm8PDg==",
    );
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("canonical DevCouncil generator parses DevCouncil v1.json with sources, csr_graph_version, and resolution_reuse_epoch", async (t) => {
  const generator = await loadCanonicalGenerator(t);
  if (!generator) return;

  const dir = makeTempDir();
  try {
    const tag = "v0.1.4";
    writeManviFixtures(dir, tag);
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

    const manifest = generator.buildSignedSidecarManifest({
      tool: "manvi",
      tag,
      artifactsDir: dir,
      signingKeyRaw: pem,
      schemaFile,
    });

    assert.equal(manifest.devmap_store_schema, 37);
    assert.equal(manifest.dc_store_schema, 12);
    assert.equal(manifest.workbench_schema, 15);

    const siblingSchemaV1 = path.resolve(
      DEVCOUNCIL_ROOT,
      "protocols",
      "schema-versions",
      "v1.json",
    );
    if (existsSync(siblingSchemaV1)) {
      const siblingManifest = generator.buildSignedSidecarManifest({
        tool: "manvi",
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

test("canonical DevCouncil generator rejects malformed tags and signs valid semver prerelease tags", async (t) => {
  const generator = await loadCanonicalGenerator(t);
  if (!generator) return;

  const dir = makeTempDir();
  try {
    const schemaFile = path.join(dir, "schema-v1.json");
    writeFileSync(
      schemaFile,
      JSON.stringify({
        devmap_store: { current_schema_version: 42 },
        dc_store: { schema_version: 12, workbench_schema: 20 },
      }),
    );
    const { privateKey, publicKey } = crypto.generateKeyPairSync("ed25519");
    const pem = privateKey.export({ type: "pkcs8", format: "pem" }).toString();

    for (const badTag of ["0.2.5", "v0.2", "v0.2.5-", "v0.2.5-.1", "v0.2.5-rc..1", "v0.2.5+build", "latest"]) {
      assert.throws(
        () =>
          generator.buildSignedSidecarManifest({
            tool: "manvi",
            tag: badTag,
            artifactsDir: dir,
            signingKeyRaw: pem,
            schemaFile,
          }),
        /release tag must be vMAJOR\.MINOR\.PATCH/,
        `expected ${badTag} to be rejected`,
      );
    }

    for (const tag of ["v0.2.5-rc.1", "v0.3.0-beta.2", "v1.0.0-alpha-1.0"]) {
      writeManviFixtures(dir, tag, (suffix) => `manvi-binary-${tag}-${suffix}`);
      let manifest;
      try {
        manifest = generator.buildSignedSidecarManifest({
          tool: "manvi",
          tag,
          artifactsDir: dir,
          signingKeyRaw: pem,
          schemaFile,
        });
      } catch (err) {
        if (err instanceof Error && /release tag must be vMAJOR\.MINOR\.PATCH, got/.test(err.message)) {
          t.skip("pinned DevCouncil checkout does not yet accept SemVer prerelease tags");
          return;
        }
        throw err;
      }
      assert.equal(manifest.version, tag);
      assert.ok(manifest.assets.every((a) => a.asset_url.includes(`/releases/download/${tag}/`)));
      const payload = generator.canonicalSidecarManifestPayload(manifest);
      const sig = Buffer.from(manifest.signature, "base64");
      assert.equal(crypto.verify(null, payload, publicKey, sig), true);
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
