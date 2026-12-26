#!/usr/bin/env node
// Renders a demo player (the HTML that manvi/demo/export writes) to an mp4 or a
// gif. It drives a headless Chrome over the DevTools pipe, seeks the player one
// frame at a time and hands the pictures to ffmpeg. It needs no npm packages.
//
//   node scripts/demo/render-video.mjs demo.html --out demo.mp4 [--fps 30]
//        [--width 1280] [--chrome PATH] [--ffmpeg PATH]
//
// Exit codes: 1 the render failed, 2 the arguments are wrong, 3 Chrome or
// ffmpeg is missing. The output is written under a temporary name and renamed
// only when it is complete, so a failure leaves no file that looks finished.

import { spawn } from "node:child_process";
import { constants } from "node:fs";
import { access, mkdtemp, rename, rm, stat } from "node:fs/promises";
import { tmpdir } from "node:os";
import { delimiter, extname, join, resolve } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const MAX_FPS = 60;
export const MIN_WIDTH = 160;
export const MAX_WIDTH = 3840;
export const MAX_HEIGHT = 4320;
// The longest recording the exporter writes is ten minutes.
export const MAX_DURATION_MS = 10 * 60 * 1000;
const CALL_TIMEOUT_MS = 30_000;
// The first answer waits for the browser to start, which takes far longer than
// any later call on a loaded machine.
const START_TIMEOUT_MS = 120_000;
const FFMPEG_TIMEOUT_MS = 10 * 60 * 1000;
const MAX_MESSAGE = 64 << 20;

export class UsageError extends Error {}
export class MissingToolError extends Error {}

export function parseArgs(argv) {
  const opts = { input: "", out: "", fps: 30, width: 0, chrome: "", ffmpeg: "" };
  const flags = { "--out": "out", "--fps": "fps", "--width": "width", "--chrome": "chrome", "--ffmpeg": "ffmpeg" };
  const seen = new Set();
  for (let i = 0; i < argv.length; i++) {
    const arg = argv[i];
    if (!arg.startsWith("-")) {
      if (opts.input) throw new UsageError(`one player file, not also ${arg}`);
      opts.input = arg;
      continue;
    }
    const eq = arg.indexOf("=");
    const flag = eq < 0 ? arg : arg.slice(0, eq);
    if (!Object.hasOwn(flags, flag)) throw new UsageError(`unknown flag ${flag}`);
    if (seen.has(flag)) throw new UsageError(`${flag} is given twice`);
    seen.add(flag);
    const value = eq < 0 ? argv[++i] : arg.slice(eq + 1);
    if (value === undefined || value === "" || (eq < 0 && value.startsWith("--"))) {
      throw new UsageError(`${flag} needs a value`);
    }
    opts[flags[flag]] = value;
  }
  if (!opts.input) throw new UsageError("name the player HTML file");
  if (!opts.out) throw new UsageError("--out file.mp4 or file.gif is required");
  if (![".mp4", ".gif"].includes(extname(opts.out).toLowerCase())) {
    throw new UsageError(`--out must end in .mp4 or .gif, not ${opts.out}`);
  }
  opts.fps = integer("--fps", opts.fps, 1, MAX_FPS);
  if (seen.has("--width")) opts.width = integer("--width", opts.width, MIN_WIDTH, MAX_WIDTH);
  return opts;
}

function integer(flag, value, min, max) {
  const text = String(value);
  const n = Number(text);
  if (!/^\d+$/.test(text) || n < min || n > max) {
    throw new UsageError(`${flag} must be a whole number from ${min} to ${max}, not ${text}`);
  }
  return n;
}

// frameTimes is the moment, in milliseconds, each video frame shows. It starts
// at zero and always ends on the recording's last moment.
export function frameTimes(durationMs, fps) {
  if (!Number.isFinite(durationMs) || durationMs < 0 || durationMs > MAX_DURATION_MS) {
    throw new Error(`the player states a duration of ${durationMs}ms`);
  }
  if (!Number.isInteger(fps) || fps < 1 || fps > MAX_FPS) throw new Error(`fps ${fps}`);
  const count = Math.floor((durationMs * fps) / 1000) + 1;
  const times = Array.from({ length: count }, (_, i) => Math.floor((i * 1000) / fps));
  if (times[times.length - 1] < durationMs) times.push(durationMs);
  return times;
}

// outputSize keeps the player's shape and makes both sides even, which yuv420p
// requires. With no width asked for it draws at twice the player's own pixels.
export function outputSize(stage, width) {
  const { width: w, height: h } = stage ?? {};
  if (!(w > 0 && h > 0)) throw new Error("the player states no stage size");
  const even = (n) => Math.max(2, Math.round(n / 2) * 2);
  let outW = even(width || Math.min(MAX_WIDTH, Math.max(MIN_WIDTH, w * 2)));
  let outH = even((outW * h) / w);
  if (outH > MAX_HEIGHT) {
    throw new Error(`a width of ${outW} makes the picture ${outH} high; the limit is ${MAX_HEIGHT}`);
  }
  return { width: outW, height: outH };
}

export function ffmpegArgs(fps, format, out) {
  const input = ["-hide_banner", "-loglevel", "error", "-y", "-f", "image2pipe", "-c:v", "png", "-framerate", String(fps), "-i", "pipe:0"];
  if (format === "gif") {
    return [...input, "-vf", "split[a][b];[a]palettegen=stats_mode=diff[p];[b][p]paletteuse=dither=none", "-loop", "0", "-f", "gif", out];
  }
  return [...input, "-c:v", "libx264", "-preset", "medium", "-crf", "18", "-pix_fmt", "yuv420p", "-movflags", "+faststart", "-f", "mp4", out];
}

async function executable(path) {
  try {
    await access(path, constants.X_OK);
    return (await stat(path)).isFile();
  } catch {
    return false;
  }
}

async function onPath(name) {
  for (const dir of (process.env.PATH ?? "").split(delimiter)) {
    if (dir && (await executable(join(dir, name)))) return join(dir, name);
  }
  return "";
}

export async function findTool(label, given, names, places) {
  if (given) {
    const path = given.endsWith(".app") ? join(given, "Contents/MacOS/Google Chrome") : resolve(given);
    if (await executable(path)) return path;
    throw new MissingToolError(`${label} is not an executable at ${given}`);
  }
  for (const place of places) if (await executable(place)) return place;
  for (const name of names) {
    const found = await onPath(name);
    if (found) return found;
  }
  throw new MissingToolError(`${label} was not found; name it with --${label.toLowerCase()} PATH`);
}

function exited(child) {
  return new Promise((done) => {
    if (child.exitCode !== null || child.signalCode !== null) return done();
    child.once("exit", done);
    child.once("error", done);
  });
}

// stop ends a child this script started, and waits until it has.
async function stop(child) {
  if (!child?.pid || child.exitCode !== null || child.signalCode !== null) return;
  const gone = exited(child);
  child.kill("SIGTERM");
  const force = setTimeout(() => child.kill("SIGKILL"), 3000);
  await gone;
  clearTimeout(force);
}

// devtools speaks the protocol over fds 3 and 4: JSON messages ended by NUL.
function devtools(child) {
  const [, , , toChrome, fromChrome] = child.stdio;
  const calls = new Map();
  const waiters = new Set();
  let nextId = 0;
  let buffered = [];
  let size = 0;
  let dead = null;
  const fail = (error) => {
    dead ??= error;
    for (const call of [...calls.values(), ...waiters]) call.reject(dead);
    calls.clear();
    waiters.clear();
  };
  const receive = (message) => {
    answered = true;
    if (message.id !== undefined) {
      const call = calls.get(message.id);
      calls.delete(message.id);
      if (message.error) call?.reject(new Error(`Chrome: ${message.error.message}`));
      else call?.resolve(message.result);
      return;
    }
    for (const waiter of waiters) {
      if (waiter.method === message.method) {
        waiters.delete(waiter);
        waiter.resolve(message.params);
      }
    }
  };
  fromChrome.on("data", (chunk) => {
    let from = 0;
    for (let end = chunk.indexOf(0); end >= 0; end = chunk.indexOf(0, from)) {
      buffered.push(chunk.subarray(from, end));
      from = end + 1;
      const text = Buffer.concat(buffered).toString("utf8");
      buffered = [];
      size = 0;
      try {
        receive(JSON.parse(text));
      } catch (error) {
        fail(new Error(`Chrome sent an unreadable message: ${error.message}`));
      }
    }
    if (from < chunk.length) {
      buffered.push(chunk.subarray(from));
      size += chunk.length - from;
      if (size > MAX_MESSAGE) fail(new Error("Chrome sent an oversized message"));
    }
  });
  // When Chrome dies, a pipe can fail before the exit event arrives, as EPIPE or
  // ECONNRESET depending on timing.
  const disconnected = (error) => fail(new Error(`Chrome closed the connection (${error.message})`));
  fromChrome.on("error", disconnected);
  toChrome.on("error", disconnected);
  child.on("exit", (code, signal) => fail(new Error(`Chrome exited early (${signal ?? code})`)));
  child.on("error", fail);

  let answered = false;
  const timed = (register, what) => {
    if (dead) return Promise.reject(dead);
    const limit = answered ? CALL_TIMEOUT_MS : START_TIMEOUT_MS;
    let timer;
    return new Promise((resolve_, reject) => {
      timer = setTimeout(() => reject(new Error(`Chrome did not answer ${what} within ${limit}ms`)), limit);
      register(resolve_, reject);
    }).finally(() => clearTimeout(timer));
  };
  return {
    call(method, params = {}, sessionId) {
      const id = ++nextId;
      return timed((resolve_, reject) => {
        calls.set(id, { resolve: resolve_, reject });
        toChrome.write(JSON.stringify({ id, method, params, sessionId }) + "\0");
      }, method);
    },
    event(method) {
      return timed((resolve_, reject) => waiters.add({ method, resolve: resolve_, reject }), method);
    },
  };
}

export async function render(opts, log = () => {}) {
  const input = resolve(opts.input);
  const out = resolve(opts.out);
  const format = extname(out).toLowerCase().slice(1);
  if (input === out) throw new UsageError("--out is the player file");
  try {
    if (!(await stat(input)).isFile()) throw new Error("not a file");
  } catch (error) {
    throw new UsageError(`cannot read the player ${opts.input}: ${error.message}`);
  }
  const chrome = await findTool("Chrome", opts.chrome, ["google-chrome", "chromium", "chromium-browser", "chrome"], [
    "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
  ]);
  const ffmpeg = await findTool("ffmpeg", opts.ffmpeg, ["ffmpeg"], []);

  const partial = `${out}.partial-${process.pid}`;
  let profile = "";
  let browser;
  let encoder;
  const cleanup = async () => {
    await Promise.all([stop(browser), stop(encoder)]);
    await rm(partial, { force: true });
    // Chrome's helpers can hold the profile for a moment after it has gone.
    if (profile) await rm(profile, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 });
  };
  const interrupted = (signal) => {
    cleanup().finally(() => process.exit(signal === "SIGINT" ? 130 : 143));
  };
  process.once("SIGINT", interrupted);
  process.once("SIGTERM", interrupted);
  try {
    profile = await mkdtemp(join(tmpdir(), "manvi-demo-video-"));
    browser = spawn(chrome, [
      "--headless=new",
      "--remote-debugging-pipe",
      `--user-data-dir=${profile}`,
      "--no-first-run",
      "--no-default-browser-check",
      "--disable-background-networking",
      "--disable-component-update",
      "--disable-extensions",
      "--disable-sync",
      "--use-mock-keychain",
      "--password-store=basic",
      "--hide-scrollbars",
      "--mute-audio",
      "about:blank",
    ], { stdio: ["ignore", "ignore", "ignore", "pipe", "pipe"] });
    const cdp = devtools(browser);

    const { targetId } = await cdp.call("Target.createTarget", { url: "about:blank" });
    const { sessionId } = await cdp.call("Target.attachToTarget", { targetId, flatten: true });
    const page = (method, params) => cdp.call(method, params, sessionId);
    const evaluate = async (expression) => {
      const reply = await page("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
      if (reply.exceptionDetails) {
        throw new Error(`the player failed: ${reply.exceptionDetails.exception?.description ?? reply.exceptionDetails.text}`);
      }
      return reply.result.value;
    };
    await page("Page.enable");
    const url = pathToFileURL(input);
    url.search = "capture=1";
    const loaded = cdp.event("Page.loadEventFired");
    // Should navigation fail, this promise must not reject unheard.
    loaded.catch(() => {});
    const navigation = await page("Page.navigate", { url: url.href });
    if (navigation.errorText) throw new Error(`cannot open the player: ${navigation.errorText}`);
    await loaded;

    const info = await evaluate(
      "window.manviDemo ? window.manviDemo.ready.then(() => ({ duration: window.manviDemo.duration, stage: window.manviDemo.stage })) : null",
    );
    if (!info) throw new Error(`${opts.input} is not a demo player (no window.manviDemo)`);
    const size = outputSize(info.stage, opts.width);
    const times = frameTimes(info.duration, opts.fps);
    await page("Emulation.setDeviceMetricsOverride", { ...size, deviceScaleFactor: 1, mobile: false });

    encoder = spawn(ffmpeg, ffmpegArgs(opts.fps, format, partial), { stdio: ["pipe", "ignore", "pipe"] });
    let complaint = "";
    encoder.stderr.on("data", (chunk) => {
      complaint = (complaint + chunk).slice(-4000);
    });
    let encoderFailed = null;
    encoder.on("error", (error) => (encoderFailed = error));
    encoder.stdin.on("error", (error) => (encoderFailed = error));
    const encoded = exited(encoder);

    log(`rendering ${times.length} frames at ${size.width}x${size.height}`);
    for (const ms of times) {
      // The second animation frame is after the seek has been painted.
      await evaluate(`window.manviDemo.seek(${ms}), new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)))`);
      const shot = await page("Page.captureScreenshot", { format: "png", clip: { x: 0, y: 0, ...size, scale: 1 } });
      if (encoderFailed || encoder.exitCode !== null) throw new Error(`ffmpeg stopped: ${complaint || encoderFailed?.message}`);
      if (!encoder.stdin.write(Buffer.from(shot.data, "base64"))) {
        await within(Promise.race([new Promise((r) => encoder.stdin.once("drain", r)), encoded]), "ffmpeg to take a frame");
      }
    }
    encoder.stdin.end();
    await within(encoded, "ffmpeg to finish");
    if (encoder.exitCode !== 0) {
      throw new Error(`ffmpeg failed (${encoder.signalCode ?? encoder.exitCode}): ${complaint.trim()}`);
    }
    if ((await stat(partial)).size === 0) throw new Error("ffmpeg wrote an empty file");
    await rename(partial, out);
    return { out, frames: times.length, ...size };
  } finally {
    process.removeListener("SIGINT", interrupted);
    process.removeListener("SIGTERM", interrupted);
    await cleanup();
  }
}

function within(promise, what) {
  let timer;
  const late = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(`timed out waiting for ${what}`)), FFMPEG_TIMEOUT_MS);
  });
  return Promise.race([promise, late]).finally(() => clearTimeout(timer));
}

export async function main(argv) {
  try {
    const done = await render(parseArgs(argv), (line) => process.stderr.write(line + "\n"));
    process.stdout.write(`wrote ${done.out} (${done.frames} frames, ${done.width}x${done.height})\n`);
    return 0;
  } catch (error) {
    process.stderr.write(`render-video: ${error.message}\n`);
    if (error instanceof UsageError) return 2;
    if (error instanceof MissingToolError) return 3;
    return 1;
  }
}

if (process.argv[1] && resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  process.exitCode = await main(process.argv.slice(2));
}
