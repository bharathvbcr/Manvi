# Changelog Fragments (`changelog.d/`)

Every user-visible or contract-affecting pull request adds a single JSON fragment
file under `changelog.d/` instead of editing `CHANGELOG.md` directly.

## Schema

Fragments are validated against `contracts/changelog-fragment.schema.json`:

- `kind` (required): `"breaking"` | `"migration"` | `"added"` | `"changed"` | `"fixed"`
- `consumers` (required, non-empty, unique): subset of `"waylode"`, `"jarvis"`, `"vani"`, `"cli"`, `"serve"`
- `summary` (required): concise human-readable description (no internal lane IDs such as `b31-*`)
- `migration_steps` (optional): list of concrete upgrade/migration actions
- `pr` (optional): pull request number or reference string

## Rendering and Verification

```bash
# Regenerate CHANGELOG.md from changelog.d/
node scripts/render-changelog.mjs

# Verify byte-for-byte parity without writing
node scripts/render-changelog.mjs --check

# Cut a release (updates CHANGELOG.md and writes docs/releases/vX.Y.Z.md)
node scripts/render-changelog.mjs --release v0.2.0 --date YYYY-MM-DD
```

Pull requests that modify `contracts/upgrade-surface.json` or
`contracts/serve.ops.schema.json` must include at least one `breaking` or
`migration` fragment under `changelog.d/`.
