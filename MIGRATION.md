# Migration Guide: Moving from `bharathvbcr/Manvi` to `bharathvbcr/DevCouncil`

`bharathvbcr/Manvi` has been consolidated into the unified [`bharathvbcr/DevCouncil`](https://github.com/bharathvbcr/DevCouncil) monorepo (under `manvi/`) alongside `gusset` (under `gusset/`). Full Git commit history was preserved during consolidation.

## Why?

Previously, `Manvi/manvi/go.mod` committed local `replace` directives to sibling checkouts (`../../DevCouncil/backend/go_orchestrator` and `../../gusset`), and `Manvi/crates/` symlinked seven `dc-*` crates into `../../DevCouncil/rust/`. This prevented standalone `go install ...@latest` and required sibling-checkout scripts (`scripts/fetch-modules.sh` and `scripts/module-pins.txt`).

Under the unified `github.com/bharathvbcr/DevCouncil` module and root `Cargo.toml` workspace:
- `go.mod` has **zero** `replace` or `exclude` directives.
- `go install` works on a clean machine with no local clone.
- All Go packages and Rust crates build from a single checkout without symlinks or pin-sync scripts.

## How to Migrate

### 1. CLI Installation
```bash
# Old (broken without sibling checkouts)
go install github.com/bharathvbcr/Manvi/manvi/cmd/manvi@latest

# New
go install github.com/bharathvbcr/DevCouncil/manvi/manvi/cmd/manvi@latest
```

### 2. Source Checkout & Installer
```bash
# Old
git clone https://github.com/bharathvbcr/Manvi.git
cd Manvi
bash scripts/fetch-modules.sh
bash scripts/install.sh

# New (single clone, no fetch-modules.sh needed)
git clone https://github.com/bharathvbcr/DevCouncil.git
cd DevCouncil
bash manvi/scripts/install.sh
```

### 3. Go Imports
Replace:
- `github.com/bharathvbcr/Manvi/manvi/...` → `github.com/bharathvbcr/DevCouncil/manvi/manvi/...`
- `github.com/bharathvbcr/gusset` → `github.com/bharathvbcr/DevCouncil/gusset`

Update `go.mod` to depend on a tagged release of `github.com/bharathvbcr/DevCouncil` and remove all local `replace` directives.
