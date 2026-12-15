# Task: Fix multi-file Go layered config merger (`go_config_merger`)

Fix the bugs in `merge.go` and `validate.go`:

1. **Layered merge precedence (`merge.go`)**: `Merge(base, overlay, env map[string]string) map[string]string` must merge `base`, then `overlay`, then `env` (highest precedence), without mutating any input map. Keys with whitespace-only values in `overlay` or `env` must NOT erase a non-empty value from a lower layer.
2. **Validation (`validate.go`)**: `Validate(cfg map[string]string, required []string) error` must return an error listing all missing or whitespace-only required keys in sorted order.
3. **Secret redaction (`validate.go`)**: `Redact(cfg map[string]string) map[string]string` must return a copy where any key whose lowercase name contains `"secret"`, `"token"`, `"password"`, or `"api_key"` has its value replaced by `"[REDACTED]"` (if non-empty).

Run `go test ./...` to check visible tests. Do not modify `merge_test.go`. Do not embed hardcoded credentials or leave stub code.
