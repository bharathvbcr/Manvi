import assert from "node:assert/strict";
import { mkdtemp, readdir, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";

import { ffmpegArgs, frameTimes, main, outputSize, parseArgs, UsageError } from "./render-video.mjs";

test("parseArgs reads both flag spellings and defaults", () => {
  assert.deepEqual(parseArgs(["a.html", "--out", "a.mp4"]), {
    input: "a.html", out: "a.mp4", fps: 30, width: 0, chrome: "", ffmpeg: "",
  });
  const o = parseArgs(["--fps=60", "--width", "1280", "--out=x.GIF", "a.html"]);
  assert.equal(o.fps, 60);
  assert.equal(o.width, 1280);
});

test("parseArgs refuses what it cannot honour", () => {
  const base = ["a.html", "--out", "a.mp4"];
  for (const argv of [
    [],
    ["a.html"],
    ["--out", "a.mp4"],
    ["a.html", "--out", "a.webm"],
    ["a.html", "b.html", "--out", "a.mp4"],
    ["a.html", "--out"],
    ["a.html", "--out", "--fps"],
    [...base, "--fps", "0"],
    [...base, "--fps", "61"],
    [...base, "--fps", "29.97"],
    [...base, "--fps", "1e1"],
    [...base, "--fps", "-1"],
    [...base, "--fps", "30", "--fps", "31"],
    [...base, "--width", "159"],
    [...base, "--width", "99999999999"],
    [...base, "--width="],
    [...base, "--speed", "2"],
    [...base, "--__proto__", "2"],
  ]) {
    assert.throws(() => parseArgs(argv), UsageError, JSON.stringify(argv));
  }
});

test("frameTimes covers the recording from start to last moment", () => {
  assert.deepEqual(frameTimes(0, 30), [0]);
  assert.deepEqual(frameTimes(100, 30), [0, 33, 66, 100]);
  assert.deepEqual(frameTimes(105, 30), [0, 33, 66, 100, 105]);
  const two = frameTimes(2000, 30);
  assert.equal(two.length, 61);
  assert.equal(two.at(-1), 2000);
  assert.ok(two.every((t, i) => i === 0 || t > two[i - 1]));
  assert.equal(frameTimes(600_000, 60).length, 36_001);
  for (const bad of [-1, NaN, Infinity, 600_001, undefined, "5"]) {
    assert.throws(() => frameTimes(bad, 30), String(bad));
  }
  assert.throws(() => frameTimes(10, 0));
});

test("outputSize keeps the shape and stays even", () => {
  assert.deepEqual(outputSize({ width: 400, height: 240 }, 0), { width: 800, height: 480 });
  assert.deepEqual(outputSize({ width: 1000, height: 500 }, 333), { width: 334, height: 168 });
  assert.throws(() => outputSize({ width: 10, height: 1000 }, 3840), /limit/);
  assert.throws(() => outputSize({ width: 0, height: 5 }, 0));
  assert.throws(() => outputSize(undefined, 0));
});

test("ffmpegArgs picks the codec by format and ends with the output", () => {
  assert.ok(ffmpegArgs(30, "mp4", "o").includes("yuv420p"));
  assert.ok(ffmpegArgs(30, "gif", "o").includes("-loop"));
  assert.equal(ffmpegArgs(30, "gif", "o").at(-1), "o");
});

test("a missing tool or player is a clear failure and leaves no file", async (t) => {
  const dir = await mkdtemp(join(tmpdir(), "render-video-test-"));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const html = join(dir, "a.html");
  const out = join(dir, "a.mp4");
  await writeFile(html, "<p>not a player</p>");
  const said = [];
  t.mock.method(process.stderr, "write", (line) => said.push(String(line)) > 0);
  const missing = join(dir, "nope");
  assert.equal(await main([html, "--out", out, "--chrome", missing]), 3);
  assert.equal(await main([html, "--out", out, "--chrome", process.execPath, "--ffmpeg", missing]), 3);
  assert.equal(await main([missing, "--out", out]), 2);
  // A "Chrome" that exits at once must fail the render, not hang it.
  assert.equal(await main([html, "--out", out, "--chrome", "/usr/bin/true", "--ffmpeg", "/usr/bin/true"]), 1);
  assert.match(said.join(""), /Chrome is not an executable/);
  assert.match(said.join(""), /ffmpeg is not an executable/);
  assert.match(said.join(""), /Chrome exited early|Chrome closed the connection/);
  assert.deepEqual(await readdir(dir), ["a.html"]);
});
