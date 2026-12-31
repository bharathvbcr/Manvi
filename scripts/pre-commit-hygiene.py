#!/usr/bin/env python3
"""Fail-closed repository hygiene checks invoked by .pre-commit-config.yaml.

Supports:
  - merge-conflict: detects Git merge conflict markers
  - json: validates UTF-8 and JSON syntax
  - yaml: validates UTF-8 and YAML syntax
  - trailing-whitespace: detects trailing spaces or tabs (LF-split)
"""

from __future__ import annotations

import json
import os
import re
import shutil
import subprocess
import sys

# "=======" alone also underlines a heading, so only the other two are looked for.
CONFLICT_RE = re.compile(r"^(<{7}(?: |$)|>{7}(?: |$))")


def _read_text(path: str) -> str | None:
    if os.path.islink(path) or not os.path.isfile(path):
        return None
    with open(path, "rb") as fh:
        raw = fh.read()
    if b"\x00" in raw:
        return None
    return raw.decode("utf-8")


def check_merge_conflict(paths: list[str]) -> list[str]:
    errors: list[str] = []
    for path in paths:
        try:
            text = _read_text(path)
        except (OSError, UnicodeDecodeError) as exc:
            errors.append(f"{path}: {exc}")
            continue
        if text is None:
            continue
        for lineno, raw_line in enumerate(text.split("\n"), 1):
            line = raw_line.rstrip("\r")
            if CONFLICT_RE.match(line):
                errors.append(f"{path}:{lineno}: merge conflict marker found")
    return errors


def check_json(paths: list[str]) -> list[str]:
    errors: list[str] = []
    for path in paths:
        if os.path.islink(path) or not os.path.isfile(path):
            continue
        try:
            with open(path, "r", encoding="utf-8") as fh:
                json.load(fh)
        except (OSError, UnicodeDecodeError, json.JSONDecodeError) as exc:
            errors.append(f"{path}: invalid JSON: {exc}")
    return errors


def check_yaml(paths: list[str]) -> list[str]:
    regular = [p for p in paths if not os.path.islink(p) and os.path.isfile(p)]
    if not regular:
        return []

    try:
        import yaml  # type: ignore[import-not-found]
    except ImportError:
        yaml = None

    errors: list[str] = []
    if yaml is not None:
        for path in regular:
            try:
                with open(path, "r", encoding="utf-8") as fh:
                    list(yaml.safe_load_all(fh))
            except (OSError, UnicodeDecodeError, yaml.YAMLError) as exc:
                errors.append(f"{path}: invalid YAML: {exc}")
        return errors

    ruby = shutil.which("ruby")
    if ruby is not None:
        proc = subprocess.run(
            [
                ruby,
                "-ryaml",
                "-e",
                "ARGV.each { |f| YAML.load_stream(File.read(f, encoding: 'UTF-8')) }",
                *regular,
            ],
            capture_output=True,
            text=True,
        )
        if proc.returncode != 0:
            msg = (proc.stderr or proc.stdout).strip() or f"ruby YAML check exited {proc.returncode}"
            errors.append(msg)
        return errors

    # No parser means no answer, and guessing at the syntax line by line refuses
    # valid files (an apostrophe in a plain value) and passes broken ones.
    return ["no YAML parser: install PyYAML (pip install pyyaml) or ruby"]


def check_trailing_whitespace(paths: list[str]) -> list[str]:
    errors: list[str] = []
    for path in paths:
        try:
            text = _read_text(path)
        except (OSError, UnicodeDecodeError) as exc:
            errors.append(f"{path}: {exc}")
            continue
        if text is None:
            continue
        # Split strictly on '\n' rather than str.splitlines() so Unicode line
        # separators (e.g. U+2028 in Go string-encoding tests) are preserved.
        for lineno, raw_line in enumerate(text.split("\n"), 1):
            line = raw_line.rstrip("\r")
            if line.endswith((" ", "\t")):
                errors.append(f"{path}:{lineno}: trailing whitespace")
    return errors


def main(argv: list[str]) -> int:
    if len(argv) < 2:
        print(
            "usage: scripts/pre-commit-hygiene.py <merge-conflict|json|yaml|trailing-whitespace> [files...]",
            file=sys.stderr,
        )
        return 2

    mode = argv[1]
    files = argv[2:]
    handlers = {
        "merge-conflict": check_merge_conflict,
        "json": check_json,
        "yaml": check_yaml,
        "trailing-whitespace": check_trailing_whitespace,
    }
    handler = handlers.get(mode)
    if handler is None:
        print(f"pre-commit-hygiene.py: unknown check '{mode}'", file=sys.stderr)
        return 2

    errors = handler(files)
    if errors:
        for err in errors:
            print(err, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
