import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import {
  chmodSync,
  existsSync,
  mkdirSync,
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

      // Seed active release with a stale schema-17 dcstore (Manvi expects 19).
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
        schemaVersion: 11,
        workbenchSchema: 19,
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
printf '#!/bin/sh\necho "{\\"schema_version\\":\\"11\\",\\"workbench_schema\\":\\"19\\"}"\n' > "$out/bin/dcstore"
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

  it("removes all seven legacy binaries from ~/.local/bin, ~/.cargo/bin, and ~/go/bin under --clean-legacy", () => {
    const tmp = mkdtempSync(path.join(tmpdir(), "manvi-install-legacy-"));
    try {
      const homeDir = path.join(tmp, "home");
      const fakeBinDir = path.join(tmp, "fakebin");
      const prefix = path.join(homeDir, ".devcouncil");
      mkdirSync(fakeBinDir, { recursive: true });
      makeFakeGo(fakeBinDir);

      const legacyDirs = [
        path.join(homeDir, ".local", "bin"),
        path.join(homeDir, ".cargo", "bin"),
        path.join(homeDir, "go", "bin"),
      ];
      const allSeven = [
        "manvi",
        "anthropic-account",
        "devmap",
        "dcstore",
        "dcverify",
        "dcgrep",
        "dcredact",
      ];
      for (const dir of legacyDirs) {
        mkdirSync(dir, { recursive: true });
        for (const bin of allSeven) {
          writeExecutable(path.join(dir, bin), "#!/bin/sh\n");
        }
      }

      const res = runInstall(["--prefix", prefix, "--clean-legacy"], { homeDir, fakeBinDir });
      assert.equal(res.status, 0, `expected exit 0:\n${res.stdout}\n${res.stderr}`);

      for (const dir of legacyDirs) {
        for (const bin of allSeven) {
          assert.equal(existsSync(path.join(dir, bin)), false, `expected ${path.join(dir, bin)} to be removed`);
        }
      }
    } finally {
      rmSync(tmp, { recursive: true, force: true });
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
            commit: "0123456789abcdef0123456789abcdef01234567",
            schemas: {
              devmap_store: { current_schema_version: 39, min_reader_schema_version: 30 },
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
for b in devmap dcverify dcgrep dcredact; do
  printf '#!/bin/sh\necho ok\n' > "$out/bin/$b"
  chmod +x "$out/bin/$b"
done
printf '#!/bin/sh\necho "{\\"schema_version\\":\\"11\\",\\"workbench_schema\\":\\"19\\"}"\n' > "$out/bin/dcstore"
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
