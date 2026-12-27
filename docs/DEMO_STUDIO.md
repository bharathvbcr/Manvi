# Demo Studio

`manvi demo` controls and records Manvi for demos, screenshots and videos. A
person can run a shipped tour with one command, and an agent can drive the app
one step at a time.

## What is shown, and what is real

| Part | What runs | What you see |
|---|---|---|
| TUI segments | The real TUI code (state, layout, painter), headless, on a virtual clock | Fictional sessions in an invented project called `lantern` |
| CLI segments (`cli:*`) | This `manvi` binary, in a throwaway workspace with an environment built from nothing | The command's real output, with the temporary path shown as `~/lantern` |
| Labs segments (`labs:*`) | The real TUI code | Scripted data, labelled as such on screen |

A recording reads no session, credential or setting of yours. The settings
picker shows shipped defaults. TUI segments run no model, no tool and no
network request, so a demo costs nothing and two runs of a TUI tour give the
same bytes. CLI output can differ between builds, because it is real.

Slash commands typed in the TUI answer with scripted text too. Some of it only
resembles what the command prints; the `cli:*` segments show the real output.

`cli:lease` needs `dcstore`, and `cli:map` and `cli:map-build` need `devmap`.
Without them those segments are left out, and `manvi demo` says so on stderr.

There is no way to point `manvi demo` at a running session. That is deliberate:
a channel that can press keys in a live session could also answer its approvals.

## Commands

```bash
manvi demo tours                              # what ships
manvi demo segments --json                    # everything that can be shown
manvi demo play overview                      # in this terminal; space pauses, q quits
manvi demo record overview --out demo/        # .cast, .html, .svg stills, .txt
manvi demo shoot labs --out shots/ --theme light
manvi demo check my-tour.json                 # validate and play, write nothing
```

Existing files are never replaced without `--force`. `--size 120x34`,
`--theme`, `--fps` and `--still` override the tour. `manvi demo --help` has the
full list.

For video, render the HTML player. This needs Node 22, Chrome and ffmpeg:

```bash
node scripts/demo/render-video.mjs demo/overview.html --out demo/overview.mp4
node scripts/demo/render-video.mjs demo/overview.html --out demo/overview.gif --fps 15
```

## Driving it from an agent

`manvi demo drive --out demo/` reads one JSON object per line on stdin and
answers each with one JSON object on stdout.

```json
{"read":"segments"}
{"do":"goto","segment":"overlay:palette"}
{"do":"type","text":"theme"}
{"do":"expect","text":"theme"}
{"do":"mark","name":"palette"}
{"read":"screen"}
{"save":"my-demo"}
```

A step answers with a `receipt` and the `screen` as text. When a step did not do
what it says, the receipt has `"ok": false`, a `code` and a `message`, and the
session goes on. `save` writes the recording and `my-demo.tour.json`, which
`manvi demo record` plays again. A session holds at most 1000 steps; the next one
is refused, and what came before can still be saved.

| Step | Fields | What it does |
|---|---|---|
| `goto` | `segment` | Open a segment from whatever is on screen |
| `key` | `key` | Press one key, spelled as `manvi` shows it: `ctrl+p`, `f1`, `enter` |
| `type` | `text` | Type text into whatever has focus |
| `wait` | `ms` | Let virtual time pass, up to 30 s |
| `caption` | `text` | Show a caption; no text clears it |
| `mark` | `name` | Name this moment: a chapter, and a still |
| `expect` | `text` | Fail unless the screen contains the text |
| `resize` | `cols`, `rows` | Change the terminal size |
| `theme` | `name` | `dark`, `light`, `terminal` or `plain` |

## Tour files

```json
{
  "version": 1,
  "id": "palette",
  "title": "The command palette",
  "summary": "Open the palette and pick a theme.",
  "cols": 120,
  "rows": 34,
  "steps": [
    {"do": "goto", "segment": "overlay:palette"},
    {"do": "caption", "text": "Every command, one key away"},
    {"do": "mark", "name": "palette"},
    {"do": "wait", "ms": 1500}
  ]
}
```

Unknown fields, unknown segments and fields a step does not read are errors.
Tour ids and marks are lowercase letters, digits and dashes, because they name
files.

## Keeping it complete

Segments come from the tables the app itself uses: overlays, slash commands,
event kinds, policy outcomes, themes and CLI commands. A new feature with no
segment fails `manvi/demo/studio` or `manvi/demo/shell` tests, which name it.
A CLI command that cannot be shown offline is listed with its reason in
`manvi/demo/shell`.

| Package | Owns |
|---|---|
| `manvi/ui/tui` (`Stage`) | The real TUI without a terminal, on a virtual clock |
| `manvi/demo/spec` | Tours, steps, receipts, recordings |
| `manvi/demo/studio` | The fictional host, the segments and the shipped tours |
| `manvi/demo/shell` | Real CLI commands in a throwaway workspace |
| `manvi/demo/export` | asciicast, HTML player, SVG and text |
