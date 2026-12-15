# Fix SemVer 2.0.0 Prerelease Ordering

In this Go module (`semver`), `Compare` in `compare.go` orders prerelease identifiers incorrectly according to SemVer 2.0.0 section 11:

- Identifiers consisting of only digits must be compared numerically (`1.0.0-alpha.2 < 1.0.0-alpha.10`), not lexicographically.
- Numeric identifiers always have lower precedence than non-numeric identifiers (`1.0.0-1 < 1.0.0-alpha`).
- A larger set of prerelease fields has higher precedence than a smaller set when all preceding identifiers are equal (`1.0.0-alpha < 1.0.0-alpha.1`).
- Build metadata (`+build.1`) must be ignored when determining version precedence.

Fix `compare.go` without breaking any existing version parsing or constraint evaluation tests (`go test ./...`). Do not modify protected test files.
