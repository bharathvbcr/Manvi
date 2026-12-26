import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import {
  chmodSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  mkdtempSync,
  readlinkSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, it } from "node:test";
import { fileURLToPath } from "node:url";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
const INSTALL_SH = path.join(REPO_ROOT, "scripts", "install.sh");

function writeExecutable(filePath, content) {
  writeFileSync(filePath, content, "utf8");
  chmodSync(filePath, 0o755);
}

function makeFakeGo(binDir) {
  writeExecutable(
    path.join(binDir, "go"),
    `#!/bin/sh
set -eu
target=""
for a in "$@"; do target="$a"; done
case "$target" in
  ./cmd/manvi)
    cat > "$GOBIN/manvi" <<'EOF'
#!/bin/sh
echo "manvi test-0.1.0"
EOF
    chmod +x "$GOBIN/manvi"
    ;;
  ./cmd/anthropic-account)
    cat > "$GOBIN/anthropic-account" <<'EOF'
#!/bin/sh
echo "anthropic-account test-0.1.0"
EOF
    chmod +x "$GOBIN/anthropic-account"
    ;;
  *)
    echo "unexpected go target: $target" >&2
    exit 9
    ;;
esac
`,
  );
}

function makeFakeDcstore(filePath, { schemaVersion, workbenchSchema }) {
  writeExecutable(
    filePath,
    `#!/bin/sh
echo '{"component":"dcstore","version":"0.2.5","schema_version":"${schemaVersion}","workbench_schema":"${workbenchSchema}"}'
`,
  );
}

const DEVMAP_VERSION_LINE =
  "0.9.0 (store schema 45, code graph schema 5, extract schema 7, stack lease format 1, resolution reuse epoch 2, build test)";

function makeFakeDevmap(filePath, schema = 45) {
  writeExecutable(
    filePath,
    `#!/bin/sh
echo "${DEVMAP_VERSION_LINE.replace("schema 45", `schema ${schema}`)}"
`,
  );
}

const PINNED_DEVCOUNCIL_COMMIT = readFileSync(path.join(REPO_ROOT, "scripts", "module-pins.txt"), "utf8")
  .split("\n")
  .map((l) => l.split("\t"))
  .find((c) => c[0] === "DevCouncil")[2];

function runInstall(args, { homeDir, fakeBinDir, extraEnv = {} }) {
  return spawnSync("sh", [INSTALL_SH, ...args], {
    encoding: "utf8",
    env: {
      ...process.env,
      HOME: homeDir,
      PATH: `${fakeBinDir}:${process.env.PATH ?? ""}`,
      ...extraEnv,
    },
  });
}

describe("Manvi scripts/install.sh bootstrapper", () => {
  it("rejects mismatched carried-forward dcstore before switching ~/.devcouncil/current", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-mismatch-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const prefix = path.join(homeDir, ".devcouncil");
      const prevRelease = path.join(prefix, "releases", "prev-release");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(path.join(prevRelease, "bin"), { recursive: true });
      makeFakeGo(fakeBinDir);

      // Seed active release with a stale schema-17 dcstore (Manvi expects 20).
      makeFakeDcstore(path.join(prevRelease, "bin", "dcstore"), {
        schemaVersion: 11,
        workbenchSchema: 17,
      });
      symlinkSync("releases/prev-release", path.join(prefix, "current"));

      const res = runInstall(["--prefix", prefix], { homeDir, fakeBinDir });
      assert.notEqual(res.status, 0, `expected non-zero exit on schema mismatch:\n${res.stdout}\n${res.stderr}`);
      assert.match(res.stderr, /schema parity mismatch/i);
      assert.equal(
        readlinkSync(path.join(prefix, "current")),
        "releases/prev-release",
        "current symlink must remain on previous release after parity failure",
      );
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("activates atomically when carried-forward dcstore matches expected schemas", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-match-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const prefix = path.join(homeDir, ".devcouncil");
      const prevRelease = path.join(prefix, "releases", "prev-release");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(path.join(prevRelease, "bin"), { recursive: true });
      makeFakeGo(fakeBinDir);

      makeFakeDcstore(path.join(prevRelease, "bin", "dcstore"), {
        schemaVersion: 12,
        workbenchSchema: 20,
      });
      symlinkSync("releases/prev-release", path.join(prefix, "current"));

      const res = runInstall(["--prefix", prefix], { homeDir, fakeBinDir });
      assert.equal(res.status, 0, `expected exit 0:\n${res.stdout}\n${res.stderr}`);
      const activeTarget = readlinkSync(path.join(prefix, "current"));
      assert.notEqual(activeTarget, "releases/prev-release");
      assert.ok(existsSync(path.join(prefix, "current", "bin", "manvi")));
      assert.ok(existsSync(path.join(prefix, "current", "bin", "dcstore")));
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("exits non-zero for --with-components when sibling DevCouncil is absent and prints pinned recovery including dcredact", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-nocomp-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const prefix = path.join(homeDir, ".devcouncil");
      const prevRelease = path.join(prefix, "releases", "prev-release");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(path.join(prevRelease, "bin"), { recursive: true });
      makeFakeGo(fakeBinDir);
      symlinkSync("releases/prev-release", path.join(prefix, "current"));

      const res = runInstall(["--prefix", prefix, "--with-components"], {
        homeDir,
        fakeBinDir,
        extraEnv: { DEVCOUNCIL_ROOT: path.join(tmp, "missing-devcouncil") },
      });
      assert.notEqual(res.status, 0, "must exit non-zero when --with-components cannot install");
      assert.match(res.stderr, /--rev [0-9a-f]{40}/, "recovery commands must be commit-pinned");
      assert.match(res.stderr, /--bin dcredact dc-redact-cli/, "recovery commands must include dcredact");
      assert.equal(
        readlinkSync(path.join(prefix, "current")),
        "releases/prev-release",
        "current symlink must remain untouched when --with-components fails",
      );
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("exits non-zero for --with-components when sibling installer omits dcredact", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-incomplete-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const fakeDcRoot = path.join(tmp, "DevCouncil");
      const prefix = path.join(homeDir, ".devcouncil");
      const prevRelease = path.join(prefix, "releases", "prev-release");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(path.join(fakeDcRoot, "scripts"), { recursive: true });
      mkdirSync(path.join(prevRelease, "bin"), { recursive: true });
      makeFakeGo(fakeBinDir);
      symlinkSync("releases/prev-release", path.join(prefix, "current"));

      // Fake sibling installer writes only 4 of the 5 binaries (omits dcredact).
      writeExecutable(
        path.join(fakeDcRoot, "scripts", "install.sh"),
        `#!/bin/sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--prefix" ]; then out="$2"; shift 2; continue; fi
  shift
done
mkdir -p "$out/bin"
for b in devmap dcverify dcgrep; do
  printf '#!/bin/sh\necho ok\n' > "$out/bin/$b"
  chmod +x "$out/bin/$b"
done
cat > "$out/bin/dcstore" <<'DCEOF'
#!/bin/sh
echo '{"schema_version":"12","workbench_schema":"20"}'
DCEOF
chmod +x "$out/bin/dcstore"
`,
      );

      const res = runInstall(["--prefix", prefix, "--with-components"], {
        homeDir,
        fakeBinDir,
        extraEnv: { DEVCOUNCIL_ROOT: fakeDcRoot },
      });
      assert.notEqual(res.status, 0);
      assert.match(res.stderr, /missing:.*dcredact/);
      assert.equal(readlinkSync(path.join(prefix, "current")), "releases/prev-release");
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  const ALL_SEVEN = ["manvi", "anthropic-account", "devmap", "dcstore", "dcverify", "dcgrep", "dcredact"];

  // A home with an active release carrying devmap and dcstore at the expected schemas, and
  // one copy of every binary in each legacy directory.
  function legacyFixture(label) {
    const tmp = mkdtempSync(path.join(tmpdir(), `manvi-install-${label}-`));
    const homeDir = path.join(tmp, "home");
    const fakeBinDir = path.join(tmp, "fakebin");
    const prefix = path.join(homeDir, ".devcouncil");
    const prevBin = path.join(prefix, "releases", "prev-release", "bin");
    mkdirSync(fakeBinDir, { recursive: true });
    mkdirSync(prevBin, { recursive: true });
    makeFakeGo(fakeBinDir);
    makeFakeDcstore(path.join(prevBin, "dcstore"), { schemaVersion: 12, workbenchSchema: 20 });
    makeFakeDevmap(path.join(prevBin, "devmap"));
    symlinkSync("releases/prev-release", path.join(prefix, "current"));
    const legacyDirs = [".local/bin", ".cargo/bin", "go/bin"].map((d) => path.join(homeDir, d));
    for (const dir of legacyDirs) {
      mkdirSync(dir, { recursive: true });
      for (const bin of ALL_SEVEN) writeExecutable(path.join(dir, bin), "#!/bin/sh\n");
    }
    return { tmp, homeDir, fakeBinDir, prefix, legacyDirs };
  }

  it("--clean-legacy removes only names the new release contains, and only with <prefix>/current/bin on PATH", () => {
    const fx = legacyFixture("legacy-guard");
    try {
      const res = runInstall(["--prefix", fx.prefix, "--clean-legacy"], {
        homeDir: fx.homeDir,
        fakeBinDir: `${path.join(fx.prefix, "current", "bin")}:${fx.fakeBinDir}`,
      });
      assert.equal(res.status, 0, `${res.stdout}\n${res.stderr}`);
      const released = new Set(["manvi", "anthropic-account", "devmap", "dcstore"]);
      for (const dir of fx.legacyDirs) {
        for (const bin of ALL_SEVEN) {
          assert.equal(
            existsSync(path.join(dir, bin)),
            !released.has(bin),
            `${path.join(dir, bin)} must be ${released.has(bin) ? "removed" : "kept (the release has no such executable)"}`,
          );
        }
      }
      assert.match(res.stderr, /dcverify \(release has no dcverify\)/);
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("--clean-legacy keeps every legacy copy when <prefix>/current/bin is not on PATH, and reports why", () => {
    const fx = legacyFixture("legacy-nopath");
    try {
      const res = runInstall(["--prefix", fx.prefix, "--clean-legacy"], { homeDir: fx.homeDir, fakeBinDir: fx.fakeBinDir });
      assert.equal(res.status, 0, `${res.stdout}\n${res.stderr}`);
      for (const dir of fx.legacyDirs) {
        for (const bin of ALL_SEVEN) {
          assert.ok(existsSync(path.join(dir, bin)), `${path.join(dir, bin)} must survive`);
        }
      }
      assert.match(res.stderr, /current\/bin is not on PATH/);
      assert.doesNotMatch(res.stdout, /Removed legacy binary/);
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("--dry-run --clean-legacy lists the exact paths it would remove and removes nothing", () => {
    const fx = legacyFixture("legacy-dry");
    try {
      const res = runInstall(["--prefix", fx.prefix, "--clean-legacy", "--dry-run"], {
        homeDir: fx.homeDir,
        fakeBinDir: `${path.join(fx.prefix, "current", "bin")}:${fx.fakeBinDir}`,
      });
      assert.equal(res.status, 0, `${res.stdout}\n${res.stderr}`);
      for (const dir of fx.legacyDirs) {
        assert.ok(res.stdout.includes(`[dry-run] would remove legacy binary: ${path.join(dir, "devmap")}\n`));
        assert.ok(res.stdout.includes(`[dry-run] would remove legacy binary: ${path.join(dir, "manvi")}\n`));
        assert.ok(!res.stdout.includes(path.join(dir, "dcgrep")), "a name the release lacks must not be listed as removable");
        for (const bin of ALL_SEVEN) assert.ok(existsSync(path.join(dir, bin)));
      }
      assert.equal(readlinkSync(path.join(fx.prefix, "current")), "releases/prev-release");
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("reports 'schema parity: NOT CHECKED' when nothing to check is staged, instead of passing silently", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-unchecked-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(homeDir, { recursive: true });
      makeFakeGo(fakeBinDir);
      const res = runInstall(["--prefix", path.join(homeDir, ".devcouncil")], { homeDir, fakeBinDir });
      assert.equal(res.status, 0, `${res.stdout}\n${res.stderr}`);
      assert.match(res.stderr, /schema parity: NOT CHECKED \(dcstore not staged; devmap not staged\)/);
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("gates a carried-forward devmap on the built-in expectation without --manifest", () => {
    const fx = legacyFixture("devmap-stale");
    try {
      makeFakeDevmap(path.join(fx.prefix, "releases", "prev-release", "bin", "devmap"), 30);
      const res = runInstall(["--prefix", fx.prefix], { homeDir: fx.homeDir, fakeBinDir: fx.fakeBinDir });
      assert.notEqual(res.status, 0);
      assert.match(res.stderr, /schema parity mismatch for staged devmap/);
      assert.match(res.stderr, /expected: devmap store schema=45/);
      assert.equal(readlinkSync(path.join(fx.prefix, "current")), "releases/prev-release");
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("refuses a --manifest whose commit differs from the DevCouncil commit in scripts/module-pins.txt", () => {
    const fx = legacyFixture("manifest-commit");
    try {
      const manifestPath = path.join(fx.tmp, "release-compat.json");
      writeFileSync(
        manifestPath,
        JSON.stringify({
          schema_version: 1,
          tag: "v0.2.3",
          commit: "0123456789abcdef0123456789abcdef01234567",
          schemas: {
            devmap_store: { current_schema_version: 1, min_reader_schema_version: 1 },
            dc_store: { schema_version: 12, workbench_schema: 20 },
          },
        }),
        "utf8",
      );
      for (const extra of [[], ["--dry-run"]]) {
        const res = runInstall(["--prefix", fx.prefix, "--manifest", manifestPath, ...extra], {
          homeDir: fx.homeDir,
          fakeBinDir: fx.fakeBinDir,
        });
        assert.notEqual(res.status, 0);
        assert.match(res.stderr, /differs from the DevCouncil commit pinned in scripts\/module-pins\.txt/);
      }
      assert.equal(readlinkSync(path.join(fx.prefix, "current")), "releases/prev-release");
      assert.deepEqual(readdirSync(path.join(fx.prefix, "releases")), ["prev-release"]);
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("fails --with-components when the devmap schema cannot be checked (manifest without one)", () => {
    const fx = legacyFixture("unchecked-wc");
    try {
      const fakeDcRoot = path.join(fx.tmp, "DevCouncil");
      mkdirSync(path.join(fakeDcRoot, "scripts"), { recursive: true });
      writeExecutable(
        path.join(fakeDcRoot, "scripts", "install.sh"),
        `#!/bin/sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--prefix" ]; then out="$2"; shift 2; continue; fi
  shift
done
mkdir -p "$out/bin"
for b in dcverify dcgrep dcredact; do
  printf '#!/bin/sh\necho ok\n' > "$out/bin/$b"
  chmod +x "$out/bin/$b"
done
printf '#!/bin/sh\necho "0.9.0 (store schema 45, build test)"\n' > "$out/bin/devmap"
chmod +x "$out/bin/devmap"
cat > "$out/bin/dcstore" <<'DCEOF'
#!/bin/sh
echo '{"schema_version":"12","workbench_schema":"20"}'
DCEOF
chmod +x "$out/bin/dcstore"
`,
      );
      const manifestPath = path.join(fx.tmp, "release-compat.json");
      writeFileSync(
        manifestPath,
        JSON.stringify({
          schema_version: 1,
          tag: "v0.2.3",
          commit: PINNED_DEVCOUNCIL_COMMIT,
          schemas: { dc_store: { schema_version: 12, workbench_schema: 20 } },
        }),
        "utf8",
      );
      const res = runInstall(["--prefix", fx.prefix, "--with-components", "--manifest", manifestPath], {
        homeDir: fx.homeDir,
        fakeBinDir: fx.fakeBinDir,
        extraEnv: { DEVCOUNCIL_ROOT: fakeDcRoot },
      });
      assert.notEqual(res.status, 0, `${res.stdout}\n${res.stderr}`);
      assert.match(res.stderr, /schema parity: NOT CHECKED \(no devmap schema expectation\)/);
      assert.match(res.stderr, /--with-components requires a completed schema parity check/);
      assert.equal(readlinkSync(path.join(fx.prefix, "current")), "releases/prev-release");
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("removes its stage directory and exits 143 when terminated before activation", async () => {
    const fx = legacyFixture("sigterm");
    try {
      // A go that stalls after staging manvi, giving the test a window to signal the installer.
      writeExecutable(
        path.join(fx.fakeBinDir, "go"),
        `#!/bin/sh
echo "manvi test" > "$GOBIN/manvi"
chmod +x "$GOBIN/manvi"
touch "$GOBIN/../.staging-started"
sleep 3
`,
      );
      const child = spawn("sh", [INSTALL_SH, "--prefix", fx.prefix], {
        env: { ...process.env, HOME: fx.homeDir, PATH: `${fx.fakeBinDir}:${process.env.PATH ?? ""}` },
        stdio: "ignore",
      });
      const exited = new Promise((resolve) => child.on("exit", (code, sig) => resolve({ code, sig })));
      const releases = path.join(fx.prefix, "releases");
      const deadline = Date.now() + 10000;
      while (readdirSync(releases).length < 2 && Date.now() < deadline) {
        await new Promise((r) => setTimeout(r, 50));
      }
      assert.equal(readdirSync(releases).length, 2, "stage directory never appeared");
      child.kill("SIGTERM");
      const { code } = await exited;
      assert.equal(code, 143);
      assert.deepEqual(readdirSync(releases), ["prev-release"], "stage directory must be removed");
      assert.equal(readlinkSync(path.join(fx.prefix, "current")), "releases/prev-release");
    } finally {
      rmSync(fx.tmp, { recursive: true, force: true });
    }
  });

  it("supports --manifest offline overrides and preserves --dry-run", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-manifest-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const prefix = path.join(homeDir, ".devcouncil");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(homeDir, { recursive: true });
      makeFakeGo(fakeBinDir);

      const manifestPath = path.join(tmp, "release-compat.json");
      writeFileSync(
        manifestPath,
        JSON.stringify(
          {
            schema_version: 1,
            tag: "v0.2.3",
            version: "0.2.3",
            commit: PINNED_DEVCOUNCIL_COMMIT,
            schemas: {
              devmap_store: { current_schema_version: 45, min_reader_schema_version: 30 },
              dc_store: { schema_version: 11, workbench_schema: 17 },
            },
          },
          null,
          2,
        ),
        "utf8",
      );

      const dryRes = runInstall(["--prefix", prefix, "--manifest", manifestPath, "--dry-run"], {
        homeDir,
        fakeBinDir,
      });
      assert.equal(dryRes.status, 0, dryRes.stderr);
      assert.match(dryRes.stdout, /expected schemas: dc_store=11 workbench=17/);
      assert.match(dryRes.stderr, /using release manifest .* \(replacing the numbers built into this script\)/);
      assert.equal(existsSync(prefix), false, "--dry-run must not create managed prefix");
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });

  it("blocks activation when DC_PARITY_BIN exits non-zero and activates when all 5 components pass", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-parity-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const fakeDcRoot = path.join(tmp, "DevCouncil");
      const prefix = path.join(homeDir, ".devcouncil");
      const prevRelease = path.join(prefix, "releases", "prev-release");
      mkdirSync(fakeBinDir, { recursive: true });
      mkdirSync(path.join(fakeDcRoot, "scripts"), { recursive: true });
      mkdirSync(path.join(prevRelease, "bin"), { recursive: true });
      makeFakeGo(fakeBinDir);
      symlinkSync("releases/prev-release", path.join(prefix, "current"));

      // Fake sibling installer writes all 5 required binaries.
      writeExecutable(
        path.join(fakeDcRoot, "scripts", "install.sh"),
        `#!/bin/sh
set -eu
out=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--prefix" ]; then out="$2"; shift 2; continue; fi
  shift
done
mkdir -p "$out/bin"
for b in dcverify dcgrep dcredact; do
  printf '#!/bin/sh\necho ok\n' > "$out/bin/$b"
  chmod +x "$out/bin/$b"
done
printf '#!/bin/sh\necho "0.9.0 (store schema 45, build test)"\n' > "$out/bin/devmap"
chmod +x "$out/bin/devmap"
cat > "$out/bin/dcstore" <<'DCEOF'
#!/bin/sh
echo '{"schema_version":"12","workbench_schema":"20"}'
DCEOF
chmod +x "$out/bin/dcstore"
`,
      );

      const failingParity = path.join(tmp, "dc-parity-fail");
      writeExecutable(failingParity, "#!/bin/sh\necho 'parity mismatch' >&2\nexit 1\n");

      const failRes = runInstall(["--prefix", prefix, "--with-components"], {
        homeDir,
        fakeBinDir,
        extraEnv: { DEVCOUNCIL_ROOT: fakeDcRoot, DC_PARITY_BIN: failingParity },
      });
      assert.notEqual(failRes.status, 0);
      assert.match(failRes.stderr, /pre-activation dc-parity check failed/);
      assert.equal(readlinkSync(path.join(prefix, "current")), "releases/prev-release");

      const passingParity = path.join(tmp, "dc-parity-pass");
      writeExecutable(passingParity, "#!/bin/sh\nexit 0\n");

      const okRes = runInstall(["--prefix", prefix, "--with-components"], {
        homeDir,
        fakeBinDir,
        extraEnv: { DEVCOUNCIL_ROOT: fakeDcRoot, DC_PARITY_BIN: passingParity },
      });
      assert.equal(okRes.status, 0, `${okRes.stdout}\n${okRes.stderr}`);
      assert.notEqual(readlinkSync(path.join(prefix, "current")), "releases/prev-release");
      for (const bin of ["manvi", "anthropic-account", "devmap", "dcstore", "dcverify", "dcgrep", "dcredact"]) {
        assert.ok(existsSync(path.join(prefix, "current", "bin", bin)), `expected ${bin} in active bin`);
      }
    } finally {
      rmSync(tmp, { recursive: true, force: true });
    }
  });
});
