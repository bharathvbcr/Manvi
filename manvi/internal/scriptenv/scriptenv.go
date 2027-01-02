// Package scriptenv declares the MANVI_* variables that Manvi's own scripts and
// CI workflows set for themselves, and those the module reads that the pinned
// flags registry does not list, so that the registry accepts them.
//
// They configure the script, not the harness, but the script runs `go test` and
// the manvi binary with them still in its environment, and the registry refuses
// a MANVI_* name it does not know: under CI every manvi binary a test started,
// and every test that built a registry itself, failed at startup with "unknown
// MANVI_ environment variable(s): MANVI_FOOTPRINT_SUMMARY". The pinned flags
// package lists the script variables it knew of when it was pinned;
// DeclareRuntimeEnv is its seam for the names a consumer adds after that.
//
// The declaration is process-wide, so it holds wherever this package is linked.
// Every Manvi package that builds a registry imports it for that effect, and
// TestEveryRegistryBuilderLinksTheDeclarations fails when one does not;
// TestEveryVariableTheScriptsExportIsAcceptedByTheRegistry fails when a script
// gains a MANVI_* name that is in neither list.
package scriptenv

import "github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"

// Names are the declared variables, each with the files that set or read it.
var Names = []string{
	// verify.yml, for every leg: where check-footprint-perf.sh writes its
	// Markdown summary.
	"MANVI_FOOTPRINT_SUMMARY",
	// verify.yml (bench leg) and verify.sh: path to the external DevCouncil
	// ergonomics CLI binary used by the replay ergonomics regression gate.
	"MANVI_ERGONOMICS_CLI",
	// verify.yml: where the host-plane fault harness writes its report and summary.
	"MANVI_FAULT_REPORT_JSON",
	"MANVI_FAULT_SUMMARY_MD",
	// verify.sh, around the serve host-plane doc generator's test.
	"MANVI_SERVE_DOCS_OUT",
	"MANVI_UPDATE_SERVE_DOCS",
	// release.yml and release-consumer-gate.sh: the release run and the
	// candidate binary it hands to the consumer gate.
	"MANVI_ARTIFACT_NAME",
	"MANVI_BINARY_SHA256",
	"MANVI_BINARY_URL",
	"MANVI_CONSUMER_DISPATCH_TOKEN",
	// The same per platform. MANVI_LINUX and MANVI_MACOS are only the prefixes
	// release-consumer-gate.sh names its inputs by.
	"MANVI_LINUX",
	"MANVI_LINUX_ARTIFACT_NAME",
	"MANVI_LINUX_BINARY_SHA256",
	"MANVI_LINUX_BINARY_URL",
	"MANVI_MACOS",
	"MANVI_MACOS_ARTIFACT_NAME",
	"MANVI_MACOS_BINARY_SHA256",
	"MANVI_MACOS_BINARY_URL",
	"MANVI_RUN_ATTEMPT",
	"MANVI_RUN_ID",
	// check-consumers.sh: the sibling checkouts it builds against this tree.
	"MANVI_CONSUMER_DEVCOUNCIL",
	"MANVI_CONSUMER_GITPULSE",
	"MANVI_SMOKE_JARVIS_ROOT",
	// nightly-verify.yml and go-race-shard.sh: one shard of the race run.
	"MANVI_RACE_JSON_DIR",
	"MANVI_RACE_PACKAGES_FILE",
	"MANVI_RACE_TIMEOUT",
	// coherence-replay-ci.sh: this checkout, for forge-sched's replay script.
	"MANVI_DIR",

	// Read by the module itself (TestEveryVariableTheModuleReadsIsAcceptedByTheRegistry
	// finds each read). Undeclared, setting one stopped Manvi at startup: Waylode
	// sets MANVI_HOST_BUDGET_RPC for its sidecar, and Manvi exited at hello.
	"MANVI_HOST_BUDGET_RPC",                   // cmd/manvi/budget.go; set by Waylode
	"MANVI_HOST_RESOURCE_DISK_PATH",           // cmd/manvi/serve_host_resource.go
	"MANVI_HOST_RESOURCE_STATE_FILE",          // cmd/manvi/serve_host_resource.go
	"MANVI_MEMGUARD_SOCKET",                   // cmd/manvi/serve.go
	"MANVI_SERVE_SOCKET",                      // cmd/manvi/serve_client.go
	"MANVI_SERVE_MODULES",                     // cmd/manvi/serve.go
	"MANVI_PR_REVIEW_ALLOW_BUILTIN_REDACTION", // cmd/manvi/serve.go
	"MANVI_PR_REVIEW_ALLOW_EGRESS",            // cmd/manvi/review.go
	"MANVI_PR_REVIEW_PROVIDER",                // cmd/manvi/serve.go
	"MANVI_PR_REVIEW_SIGNING_KEY_FILE",        // cmd/manvi/serve.go
	"MANVI_REVIEW_PROGRESS_FILE",              // cmd/manvi/review_progress.go
	"MANVI_LABS_PROXY_SOCKET",                 // cmd/manvibench/protocol.go
	"MANVI_FORGE_MAX_WAIT_ETA",                // serve/forge_status.go
	"MANVI_FORGE_OFFLOAD",                     // devcouncil/forge_offload.go
	"MANVI_FORGE_OFFLOAD_SSH_AGENT",           // devcouncil/forge_offload.go
	"MANVI_FORGE_OFFLOAD_TIMEOUT",             // devcouncil/forge_offload.go
	"MANVI_FORGE_ROUTE_BIN",                   // devcouncil/forge_offload.go
	"MANVI_LEASE_PRIORITY",                    // devcouncil/mac_lease.go
	"MANVI_EXP_CLAIM_VERIFY",                  // tools/claim_verify.go
	"MANVI_EXP_LOCAL_CONSTRAINED_TOOLS",       // llm/local/constrained.go
	"MANVI_EXP_REVIEW_DEPENDENT_CODE",         // serve/pr_review_dependents.go
	"MANVI_EXP_TASK_ROUTER",                   // agents/research_task_router.go
	"MANVI_WAYLODE_PR_ACTIVE",                 // internal/waylodepr/waylodepr.go
	"MANVI_CLAUDE_HOME",                       // codingagent/claude_seat.go
	"MANVI_PROXY_BRIDGE_BIN",                  // sandbox/container_bridge.go
	"MANVI_PROXY_BRIDGE_SHA256",               // sandbox/container_bridge.go
	"MANVI_CRED_BROKER_FD_ONLY",               // credentials/brokersource_unix.go
	"MANVI_ALLOW_UNLOCKED_CREDENTIALS",        // credentials/credentials.go
	"MANVI_BWRAP_PATH",                        // sandbox/policy.go
	"MANVI_PASTA_PATH",                        // sandbox/policy.go
	"MANVI_RELAY_URL",                         // cmd/manvi-review-worker/main.go
	"MANVI_RELAY_WORKER_SECRET",               // cmd/manvi-review-worker/main.go
	"MANVI_MIRROR_ROOT",                       // cmd/manvi-review-worker/main.go
	"MANVI_GIT_CLONE_BASE_URL",                // cmd/manvi-review-worker/main.go
	"MANVI_REPO_CACHE_URL",                    // cmd/manvi-review-worker/main.go
	"MANVI_REPO_CACHE_REDEEM_PATH",            // cmd/manvi-review-worker/main.go
	"MANVI_REPO_CACHE_WORKER_SECRET",          // cmd/manvi-review-worker/main.go
	"MANVI_GRAPHICS",                          // ui/term/terminal.go
	"MANVI_GRAPHICS_PASSTHROUGH",              // ui/term/terminal.go
}

func init() {
	if err := flags.DeclareRuntimeEnv(Names...); err != nil {
		panic("declaring the scripts' environment variables: " + err.Error())
	}
}
