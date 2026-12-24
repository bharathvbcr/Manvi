---
name: manvi-demo
description: Control and record Manvi's TUI and CLI for demos, screenshots, videos and docs with `manvi demo`. Use when asked to show, capture, record or script any part of Manvi, including Labs surfaces.
---

# Manvi Demo Studio

Full reference: `docs/DEMO_STUDIO.md`.

## Pick the shortest path

- **A shipped tour covers it**: `manvi demo tours`, then `manvi demo record ID --out DIR`.
- **Stills only**: `manvi demo shoot ID --out DIR`.
- **Something new**: drive it, save it, then record the saved tour.
- **Video**: record, then `node scripts/demo/render-video.mjs DIR/ID.html --out DIR/ID.mp4` (Node 22, Chrome, ffmpeg).

## Drive

Start `manvi demo drive --out DIR` and write one JSON object per line.

1. `{"read":"segments"}` first. Use those ids in `goto`; do not guess them.
2. Send a step and read the reply's `receipt` and `screen` before the next one.
3. Add `{"do":"expect","text":"..."}` after anything the demo depends on.
4. `{"do":"mark","name":"..."}` at each moment worth a still or a chapter.
5. `{"save":"name"}` writes the recording and a replayable `name.tour.json`.

`"ok": false` means the step did not happen. Read `code` and `message`, fix the
step and resend it; never carry on as if it had worked.

## Rules

- Keep captions short and factual. Leave each screen up for at least 1500 ms.
- TUI and Labs segments are scripted data. Do not present their numbers, people
  or results as real, and keep the Labs label in anything published.
- CLI segments (`cli:*`) are the binary's real output.
- Look at the result before saying it is done: read the `.txt` file or open a still.
- `manvi demo` cannot attach to a live session. Do not work around that.
