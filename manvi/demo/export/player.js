"use strict";
(() => {
  const data = JSON.parse(document.getElementById("demo-data").textContent);
  const capture = new URLSearchParams(location.search).get("capture") === "1";
  const [cw, ch] = data.cell;
  const captionH = 36;
  const el = (id) => document.getElementById(id);
  const canvas = el("screen");
  const ctx = canvas.getContext("2d");
  const playButton = el("play");
  const scrub = el("scrub");
  const paths = new Map(Object.entries(data.glyphs).map(([ch_, shapes]) =>
    [ch_, shapes.map((s) => ({ path: new Path2D(s.d), width: s.w || 0, alpha: s.a || 1 }))]));

  // The stage is as large as the largest frame, so a resize inside a tour does
  // not change the size of a video made from it.
  let maxCols = 1;
  let maxRows = 1;
  for (const f of data.frames) {
    if (f.size) {
      maxCols = Math.max(maxCols, f.size[0]);
      maxRows = Math.max(maxRows, f.size[1]);
    }
  }
  const hasCaption = data.frames.some((f) => f.cap);
  const stage = { width: maxCols * cw, height: maxRows * ch + (capture && hasCaption ? captionH : 0) };
  if (capture) document.body.classList.add("capture");

  let at = -1;
  let screen = null;
  let now = 0;
  let playing = false;
  let lastTick = 0;

  const blank = () => ({ cols: 0, rows: 0, lines: [], cur: [], cap: "", img: [], chrome: [] });

  function apply(f) {
    if (f.size) {
      [screen.cols, screen.rows] = f.size;
      screen.lines = new Array(f.size[1]).fill(null);
    }
    for (const [y, runs] of f.rows || []) screen.lines[y] = runs;
    if (f.cur) screen.cur = f.cur;
    if (f.cap !== undefined) screen.cap = f.cap;
    if (f.img) screen.img = f.img;
    if (f.chrome) screen.chrome = f.chrome;
  }

  // indexAt is the last frame at or before a time.
  function indexAt(ms) {
    let lo = 0;
    let hi = data.frames.length - 1;
    while (lo < hi) {
      const mid = (lo + hi + 1) >> 1;
      if (data.frames[mid].t <= ms) lo = mid;
      else hi = mid - 1;
    }
    return lo;
  }

  function resizeCanvas() {
    const shown = canvas.getBoundingClientRect().width || stage.width;
    const scale = Math.min(4, Math.max(1, (shown * (window.devicePixelRatio || 1)) / stage.width));
    const w = Math.round(stage.width * scale);
    const h = Math.round(stage.height * scale);
    if (canvas.width !== w || canvas.height !== h) {
      canvas.width = w;
      canvas.height = h;
    }
    ctx.setTransform(w / stage.width, 0, 0, h / stage.height, 0, 0);
  }

  function drawCell(text, x, y, span, style) {
    const [fg, , flags] = style;
    const shapes = paths.get(text);
    if (shapes) {
      ctx.save();
      ctx.translate(x, y);
      ctx.fillStyle = fg;
      ctx.strokeStyle = fg;
      for (const s of shapes) {
        ctx.globalAlpha = s.alpha;
        if (s.width) {
          ctx.lineWidth = s.width;
          ctx.stroke(s.path);
        } else {
          ctx.fill(s.path);
        }
      }
      ctx.restore();
      return;
    }
    if (text === " " || text === "") return;
    ctx.fillStyle = fg;
    ctx.font = (flags & 2 ? "italic " : "") + (flags & 1 ? "bold " : "") + data.font + "px " + data.family;
    ctx.textAlign = "center";
    ctx.fillText(text, x + (span * cw) / 2, y + data.baseline, span * cw);
  }

  function eachCell(runs, visit) {
    let x = 0;
    for (const [s, cells] of runs) {
      const list = typeof cells === "string" ? Array.from(cells) : cells;
      for (let i = 0; i < list.length; i++, x++) {
        const span = list[i + 1] === "" ? 2 : 1;
        visit(x, list[i], span, data.styles[s]);
      }
    }
  }

  // drawBackground fills each stretch of one colour as a single rectangle on
  // whole device pixels: one per cell leaves hairlines at fractional scales.
  function drawBackground(runs, row) {
    if (!runs) return;
    const sx = canvas.width / stage.width;
    const sy = canvas.height / stage.height;
    let from = 0;
    let to = 0;
    let color = "";
    const flush = () => {
      if (!color) return;
      const left = Math.round(from * cw * sx);
      const top = Math.round(row * ch * sy);
      ctx.fillStyle = color;
      ctx.fillRect(left, top, Math.round(to * cw * sx) - left, Math.round((row + 1) * ch * sy) - top);
    };
    ctx.save();
    ctx.setTransform(1, 0, 0, 1, 0, 0);
    eachCell(runs, (x, _, __, style) => {
      if (style[1] !== color) {
        flush();
        from = x;
        color = style[1];
      }
      to = x + 1;
    });
    flush();
    ctx.restore();
  }

  function draw() {
    // The surround follows the frame, so a theme switch carries it along.
    const [around, ink, bar, barInk] = screen.chrome;
    resizeCanvas();
    ctx.fillStyle = around;
    ctx.fillRect(0, 0, stage.width, stage.height);
    screen.lines.forEach(drawBackground);
    screen.lines.forEach((runs, row) => {
      if (runs) eachCell(runs, (x, text, span, style) => {
        drawCell(text, x * cw, row * ch, span, style);
        ctx.fillStyle = style[0];
        if (style[2] & 4) ctx.fillRect(x * cw, row * ch + data.baseline + 2, cw, 1);
        if (style[2] & 8) ctx.fillRect(x * cw, row * ch + ch / 2, cw, 1);
      });
    });
    for (const [x, y, w, h, name] of screen.img) {
      ctx.fillStyle = around;
      ctx.fillRect(x * cw, y * ch, w * cw, h * ch);
      ctx.strokeStyle = ink;
      ctx.lineWidth = 1;
      ctx.setLineDash([4, 3]);
      ctx.strokeRect(x * cw, y * ch, w * cw, h * ch);
      ctx.setLineDash([]);
      ctx.fillStyle = ink;
      ctx.textAlign = "center";
      ctx.fillText(name, (x + w / 2) * cw, (y + h / 2) * ch, w * cw);
    }
    if (screen.cur.length) {
      ctx.globalAlpha = 0.55;
      ctx.fillStyle = ink;
      ctx.fillRect(screen.cur[0] * cw, screen.cur[1] * ch, cw, ch);
      ctx.globalAlpha = 1;
    }
    if (capture) document.body.style.background = around;
    if (capture && hasCaption && screen.cap) {
      ctx.fillStyle = bar;
      ctx.fillRect(0, maxRows * ch + 4, stage.width, captionH - 4);
      ctx.fillStyle = barInk;
      ctx.font = data.font + "px " + data.family;
      ctx.textAlign = "center";
      ctx.fillText(screen.cap, stage.width / 2, maxRows * ch + 23, stage.width - 16);
    }
  }

  const clock = (ms) => Math.floor(ms / 60000) + ":" + String(Math.floor(ms / 1000) % 60).padStart(2, "0");

  function describe() {
    el("text").textContent = screen.lines.map((runs) => {
      let line = "";
      if (runs) eachCell(runs, (_, text) => { line += text; });
      return line.trimEnd();
    }).join("\n").trimEnd();
  }

  function chapterAt(ms) {
    let found = -1;
    data.marks.forEach((m, i) => { if (m.t <= ms) found = i; });
    return found;
  }

  function seek(ms) {
    now = Math.min(data.duration, Math.max(0, Number(ms) || 0));
    const want = indexAt(now);
    if (screen === null || want < at) {
      screen = blank();
      at = -1;
    }
    const moved = want !== at;
    while (at < want) apply(data.frames[++at]);
    if (moved) {
      draw();
      const caption = el("caption");
      caption.textContent = screen.cap;
      caption.style.background = screen.cap ? screen.chrome[2] : "";
      caption.style.color = screen.cap ? screen.chrome[3] : "";
      if (!playing && !capture) describe();
    }
    scrub.value = String(now);
    scrub.setAttribute("aria-valuetext", clock(now) + " of " + clock(data.duration));
    el("time").textContent = clock(now) + " / " + clock(data.duration);
    const current = chapterAt(now);
    document.querySelectorAll("#chapters button").forEach((b, i) =>
      b.setAttribute("aria-current", String(i === current)));
  }

  function setPlaying(on) {
    playing = on;
    playButton.textContent = on ? "Pause" : "Play";
    playButton.setAttribute("aria-label", on ? "Pause" : "Play");
    playButton.setAttribute("aria-pressed", String(on));
    if (on) {
      if (now >= data.duration) seek(0);
      lastTick = performance.now();
      requestAnimationFrame(tick);
    } else {
      describe();
    }
  }

  function tick(stamp) {
    if (!playing) return;
    seek(now + Math.max(0, stamp - lastTick));
    lastTick = stamp;
    if (now >= data.duration) setPlaying(false);
    else requestAnimationFrame(tick);
  }

  function step(by) {
    const current = chapterAt(now);
    const next = data.marks[by > 0 ? current + 1 : now > (data.marks[current] || { t: 0 }).t + 500 ? current : current - 1];
    seek(next ? next.t : by > 0 ? data.duration : 0);
  }

  scrub.max = String(data.duration);
  scrub.addEventListener("input", () => seek(scrub.value));
  playButton.addEventListener("click", () => setPlaying(!playing));
  const list = document.querySelector("#chapters ol");
  for (const m of data.marks) {
    const item = document.createElement("li");
    const button = document.createElement("button");
    button.type = "button";
    button.textContent = clock(m.t) + " " + m.name;
    button.addEventListener("click", () => seek(m.t));
    item.appendChild(button);
    list.appendChild(item);
  }
  if (!data.marks.length) el("chapters").hidden = true;

  document.addEventListener("keydown", (e) => {
    if (e.altKey || e.ctrlKey || e.metaKey) return;
    const onControl = e.target instanceof HTMLButtonElement;
    const onRange = e.target === scrub;
    const jump = e.shiftKey ? 5000 : 1000;
    if ((e.key === " " && !onControl) || e.key === "k") setPlaying(!playing);
    else if (e.key === "ArrowLeft" && !onRange) seek(now - jump);
    else if (e.key === "ArrowRight" && !onRange) seek(now + jump);
    else if (e.key === "[") step(-1);
    else if (e.key === "]") step(1);
    else if (e.key === "Home" && !onRange) seek(0);
    else if (e.key === "End" && !onRange) seek(data.duration);
    else return;
    e.preventDefault();
  });
  window.addEventListener("resize", () => draw());

  seek(0);
  const ready = document.fonts.ready.then(() => { draw(); return true; });
  window.manviDemo = Object.freeze({ duration: data.duration, stage: Object.freeze(stage), seek, ready });
})();
