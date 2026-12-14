package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/devmap"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/flags"
	"github.com/bharathvbcr/Manvi/manvi/agents"
	"github.com/bharathvbcr/Manvi/manvi/artifacts"
	"github.com/bharathvbcr/Manvi/manvi/credentials"
	"github.com/bharathvbcr/Manvi/manvi/devcouncil"
	"github.com/bharathvbcr/Manvi/manvi/internal/hygiene"
	"github.com/bharathvbcr/Manvi/manvi/internal/treefile"
	"github.com/bharathvbcr/Manvi/manvi/llm/anthropic"
	"github.com/bharathvbcr/Manvi/manvi/llm/local"
	"github.com/bharathvbcr/Manvi/manvi/sandbox"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// --- doctor ---

// doctor reports what the harness would do, and refuses to imply health it has
// not established. A check that could not run is printed as such rather than
// omitted, because an omitted check reads as a passing one.
func doctor(ctx context.Context, out io.Writer, reg *flags.Registry) error {
	return doctorWithState(ctx, out, reg, nil)
}

// doctorWithState is doctor for a run whose state directory was refused (see
// verifyStateDir): stateRefusal is that refusal, or nil. Doctor is the command an
// operator reaches for when something is wrong, so a refused state directory is
// reported as the finding it is rather than aborting before anything is
// diagnosed, and every probe that would open, create or write through that
// directory is skipped and said to be skipped. Like every other UNAVAILABLE row
// it does not change doctor's exit status: the report is the answer.
func doctorWithState(ctx context.Context, out io.Writer, reg *flags.Registry, stateRefusal error) error {
	_, _ = fmt.Fprintln(out, "manvi doctor")
	_, _ = fmt.Fprintln(out)

	// First, because every other line below describes the configuration of a
	// binary this one names. A report that does not say which build produced it
	// cannot be compared against another run's.
	_, _ = fmt.Fprintf(out, "  build           %s\n", currentBuild().Summary())

	// Where `manvi serve` keeps its durable log. Reported, never created or
	// opened here, and never a reason for a different exit status.
	switch dir, on, err := logDirectory(); {
	case err != nil:
		_, _ = fmt.Fprintf(out, "  log             UNAVAILABLE: %v\n", err)
	case !on:
		_, _ = fmt.Fprintf(out, "  log             off (%s); manvi serve writes no file log\n", logDisableEnv)
	default:
		_, _ = fmt.Fprintf(out, "  log             %s (manvi serve, 7 days; see manvi logs)\n", dir)
	}

	posture, postureOrigin, err := reg.String(flags.HarnessPosture)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  posture         %s (%s)\n", posture, postureOrigin)
	for _, line := range wrapNotice(flags.DescribePosture(posture).Notice, 60) {
		_, _ = fmt.Fprintf(out, "                  %s\n", line)
	}

	// The *effective* mode, resolved exactly as the gate resolves it. Printing
	// the raw flag while the posture overrides it would be a report that
	// misleads, which is worse than no report.
	mode, origin, err := flags.EffectiveGateMode(reg, flags.PolicyFileMode)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  file gate       %s (%s)\n", mode, origin)

	cmdMode, cmdOrigin, err := flags.EffectiveGateMode(reg, flags.PolicyCommandMode)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  command gate    %s (%s)\n", cmdMode, cmdOrigin)

	// Resolved, not raw, for the same reason the gate modes are: the yolo
	// posture turns these off without moving the flag, and a doctor that read
	// the flag would print "on" for rules that are not running.
	hard, hardOrigin, err := flags.EffectiveHardRules(reg)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  hard rules      %s (%s)\n", ui.OnOff(hard), hardOrigin)
	if !hard {
		_, _ = fmt.Fprintln(out, "                  credential paths, restricted paths, git safety, and the")
		_, _ = fmt.Fprintln(out, "                  repository boundary are not enforced; writes can land")
		_, _ = fmt.Fprintln(out, "                  anywhere, and every decision is recorded as unchecked")
	}

	reportExecContainment(out, reg)

	agentGrants, _, err := reg.Bool(flags.GrantsAgentEnabled)
	if err != nil {
		return err
	}
	ttl, _, err := reg.Duration(flags.GrantsAgentMaxTTL)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  agent overrides %s (max %s)\n", ui.OnOff(agentGrants), ttl)

	provider, providerOrigin, err := reg.String(flags.LLMDefaultProvider)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "  provider        %s (%s)\n", provider, providerOrigin)
	modelLabel, modelOrigin := describeActiveModel(reg, provider)
	switch {
	case modelLabel != "":
		_, _ = fmt.Fprintf(out, "  model           %s (%s)\n", modelLabel, modelOrigin)
	case provider == local.Name:
		_, _ = fmt.Fprintln(out, "  model           auto (discovered from local server, or set llm.local.model / MANVI_MODEL)")
	default:
		_, _ = fmt.Fprintln(out, "  model           unset (run 'manvi use' or set MANVI_MODEL)")
	}

	if err := reportDoctorReasoning(out, reg, provider, modelLabel); err != nil {
		return err
	}

	// Named before the settings that came out of it. "Why is this value what it
	// is" is the question doctor exists to answer, and until now the config
	// layer was never one of the possible answers.
	//
	// Two files, named separately: the registry's configured keys fold in the
	// user config, so printing them under the repository's path credited that
	// file with settings it does not hold and never named the one that does.
	reportConfigFiles(out)

	verifier := toolBinary("MANVI_VERIFY_BINARY", "dcverify")
	_, _ = fmt.Fprintf(out, "  verifier        %s\n", verifier)
	if note := untrustedNote("dcverify", verifier); note != "" {
		_, _ = fmt.Fprintf(out, "                  %s\n", note)
	}
	if err := (rigorProbe{verifier}).check(ctx); err != nil {
		_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: %v\n", err)
		_, _ = fmt.Fprintln(out, "                  secret_scan, stub_detection, and diff_coverage will report as degraded")
	} else {
		_, _ = fmt.Fprintln(out, "                  reachable — secret_scan, stub_detection, diff_coverage will run")
	}

	searcher := grepClient(projectRoot())
	_, _ = fmt.Fprintf(out, "  searcher        %s\n", searcher.Binary)
	if err := searcher.Available(ctx); err != nil {
		_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: %v\n", err)
		_, _ = fmt.Fprintln(out, "                  devcouncil_grep will refuse rather than report zero matches")
	} else {
		_, _ = fmt.Fprintln(out, "                  reachable — devcouncil_grep will search, honouring ignore rules")
	}

	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if stateRefusal != nil {
		// Nothing below this point is allowed to open, create or write a file
		// through the refused directory: the store binary would create its
		// database there and the index reads from it.
		_, _ = fmt.Fprintf(out, "  state dir       REFUSED: %s\n", hygiene.EscapeLine(stateRefusal.Error()))
		_, _ = fmt.Fprintln(out, "                  the store, the index and the code graph were not probed, and nothing was")
		_, _ = fmt.Fprintln(out, "                  created or written through it; commands that keep state will refuse")
		_, _ = fmt.Fprintln(out, "  artifact fs     NOT PROBED: the state directory was refused")
	} else {
		client := storeClient()
		// Closed when the probe is done: doctor is a command, not a long-lived
		// process, but the client's child outlives it for a minute otherwise, and
		// a test binary that runs doctor sees it as a leak.
		defer client.Close()
		_, _ = fmt.Fprintf(out, "  store           %s -> %s\n", client.Binary, client.DB)
		if err := client.Available(probeCtx); err != nil {
			_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: %v\n", err)
			_, _ = fmt.Fprintln(out, "                  lease checks cannot run; writes that need one will be refused")
		} else {
			leases, _ := client.ActiveLeases(probeCtx)
			_, _ = fmt.Fprintf(out, "                  reachable, %d active lease(s)\n", len(leases))
		}

		reportDevMap(out, probeCtx, mapClient(projectRoot()))

		if store, err := newArtifactStore(); err != nil {
			_, _ = fmt.Fprintf(out, "  artifact fs     NOT PROBED: the artifact store was refused: %s\n", hygiene.EscapeLine(err.Error()))
		} else {
			reportArtifactFileSystem(out, store)
		}
	}

	reportMCPDoctor(out, reg, projectRoot()) //nolint:contextcheck // buildMCP's only context goes to mcp.Manager.Discover, which never reads it

	_, _ = fmt.Fprintln(out)
	statuses := credentials.NewResolver().Statuses()
	for _, status := range statuses {
		// Reported below instead, under its own heading. A loopback server
		// needs no key, so "local — no credential" is a true statement about
		// nothing, printed directly above the line that answers the question
		// an operator was actually asking.
		if status.Provider == local.Name {
			continue
		}
		// The second Anthropic key is a fact about the anthropic provider, so
		// it is printed beneath that line rather than as a provider of its own.
		if status.Provider == credentials.AnthropicFallback {
			continue
		}
		switch {
		case status.Present && status.Length == 0:
			// Found by its presence (the Keychain's), not read, so no length.
			_, _ = fmt.Fprintf(out, "  %-15s credential from %s\n", status.Provider, status.Source)
		case status.Present:
			_, _ = fmt.Fprintf(out, "  %-15s credential from %s (%d chars)\n",
				status.Provider, status.Source, status.Length)
		default:
			_, _ = fmt.Fprintf(out, "  %-15s no credential — %s\n", status.Provider, status.Detail)
		}
		if status.Provider == anthropic.Name {
			if !status.Present {
				if hint := anthropicAccountsHint(); hint != "" {
					_, _ = fmt.Fprintf(out, "  %-15s %s\n", "", hint)
				}
			}
			facts, fault := anthropicFallbackFacts(statuses, status.Present)
			if fault != "" {
				_, _ = fmt.Fprintf(out, "  %-15s MISCONFIGURED: %s\n", "", fault)
			}
			for _, fact := range facts {
				_, _ = fmt.Fprintf(out, "  %-15s %s\n", "", fact)
			}
		}
	}

	// Named separately from the credential list above, because the credential
	// list answers a question this provider does not have: a loopback server
	// needs no key, so "no credential" said nothing about whether a local model
	// was available to run against.
	_, _ = fmt.Fprintf(out, "  %-15s %s\n", "local models", describeLocalReadiness(ctx, reg))

	// A green run assembled under relaxed settings is not a green run.
	if weak := reg.Weakened(); len(weak) > 0 {
		_, _ = fmt.Fprintln(out)
		_, _ = fmt.Fprintln(out, "  WEAKENED — results produced under these settings are not strict:")
		for _, v := range weak {
			_, _ = fmt.Fprintf(out, "    %s = %s (%s)\n", v.Key, v.Raw, v.Origin)
		}
	}
	return nil
}

// reportConfigFiles prints the user config and the repository's config.yaml,
// each with only the settings that file sets.
//
// The user config is read after the repository file, so it wins for a key both
// set. In practice that is llm.local.model alone: tier and endpoint keys are
// refused in the repository file, and the user config carries nothing else.
func reportConfigFiles(out io.Writer) {
	userKeys := map[string]bool{}
	userPath, err := userConfigPath()
	switch {
	case errors.Is(err, errNoUserConfigDir):
		_, _ = fmt.Fprintf(out, "  user config     none — this machine has no user config directory; set %s to use one\n", envUserConfig)
	case err != nil:
		_, _ = fmt.Fprintf(out, "  user config     UNUSABLE: %v\n", err)
	default:
		_, _ = fmt.Fprintf(out, "  user config     %s\n", userPath)
		for _, k := range reportConfigFile(out, userPath, os.Open) {
			userKeys[k] = true
		}
	}
	repoPath := configPath()
	_, _ = fmt.Fprintf(out, "  config          %s\n", repoPath)
	var both []string
	for _, k := range reportConfigFile(out, repoPath, flags.OpenRegular) {
		if userKeys[k] {
			both = append(both, k)
		}
	}
	if len(both) > 0 {
		_, _ = fmt.Fprintf(out, "                  %s also set in the user config, which is read after this file and wins\n", strings.Join(both, ", "))
	}
}

// reportConfigFile prints what one settings file holds, under a line naming it,
// and returns its keys. open is the opener the loader of that file uses, so
// this reads the file as the registry did and not under looser rules.
func reportConfigFile(out io.Writer, path string, open func(string) (*os.File, error)) []string {
	layer, err := readConfigFile(path, open)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(out, "                  UNREADABLE: %v\n", err)
		return nil
	case len(layer.Values) > 0:
		keys := make([]string, 0, len(layer.Values))
		for k := range layer.Values {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		_, _ = fmt.Fprintf(out, "                  read, %d setting(s): %s\n", len(keys), strings.Join(keys, ", "))
		return keys
	}
	if _, statErr := os.Stat(path); statErr == nil {
		_, _ = fmt.Fprintln(out, "                  read, no settings in it")
	} else {
		_, _ = fmt.Fprintln(out, "                  absent — nothing is read from it")
	}
	return nil
}

// reportDoctorReasoning reports reasoning configuration for the active
// provider. Local models gate reasoning_effort on llm.local.supports_reasoning;
// hosted providers read model capability and effective effort directly so
// cloud runs never misreport reasoning as off due to a local-only flag.
func reportDoctorReasoning(out io.Writer, reg *flags.Registry, provider, model string) error {
	if provider == local.Name {
		reasoning, _, err := reg.Bool(flags.LLMLocalSupportsReasoning)
		if err != nil {
			return err
		}
		effort, _, err := reg.String(flags.LLMEffort)
		if err != nil {
			return err
		}
		switch {
		case !reasoning:
			_, _ = fmt.Fprintf(out, "  reasoning       off (%s=false)\n", flags.LLMLocalSupportsReasoning)
		case effort == "":
			_, _ = fmt.Fprintln(out, "  reasoning       not requested")
			_, _ = fmt.Fprintf(out, "                  %s is on, but %s is empty, so no\n",
				flags.LLMLocalSupportsReasoning, flags.LLMEffort)
			_, _ = fmt.Fprintln(out, "                  reasoning_effort is sent and the model reasons at its own")
			_, _ = fmt.Fprintf(out, "                  default; set %s to ask for it\n", flags.LLMEffort)
		default:
			return reportEffortAndCeiling(out, reg, effort)
		}
		return nil
	}

	effort, _, err := reg.String(flags.LLMEffort)
	if err != nil {
		return err
	}
	effort = strings.TrimSpace(effort)
	if effort == "" && provider == anthropic.Name {
		if _, ok := reg.Def(tierEffortKey(agents.TierMain)); ok {
			if tierEff, _, _, err := mainEffort(reg, provider); err == nil {
				effort = tierEff
			}
		}
	}

	if cat, ok := shippedCatalogue(provider); ok && model != "" {
		if cap, served := cat.Capability(model); served && !cap.SupportsReasoning {
			_, _ = fmt.Fprintf(out, "  reasoning       unsupported by %s\n", model)
			return nil
		}
	}
	if effort != "" {
		return reportEffortAndCeiling(out, reg, effort)
	}
	if model != "" {
		_, _ = fmt.Fprintf(out, "  reasoning       adaptive (model default on %s; set %s to pin an effort level)\n",
			model, flags.LLMEffort)
	} else {
		_, _ = fmt.Fprintf(out, "  reasoning       model default on %s (set %s to request an effort level)\n",
			provider, flags.LLMEffort)
	}
	return nil
}

func reportEffortAndCeiling(out io.Writer, reg *flags.Registry, effort string) error {
	_, _ = fmt.Fprintf(out, "  reasoning       requested at effort %q\n", effort)
	// The ceiling belongs beside the base, not in a separate line item: a
	// turn that goes in circles may climb from one to the other, and an
	// operator reading only the base would be told half the answer.
	ceiling, _, err := reg.String(flags.LLMEffortCeiling)
	if err != nil {
		return err
	}
	if ceiling == "" {
		_, _ = fmt.Fprintf(out, "                  fixed for the whole turn; set %s to let a\n",
			flags.LLMEffortCeiling)
		_, _ = fmt.Fprintln(out, "                  turn that goes in circles raise it")
	} else {
		_, _ = fmt.Fprintf(out, "                  rising to at most %q if calls are refused for\n", ceiling)
		_, _ = fmt.Fprintf(out, "                  going in circles (%s)\n", flags.LLMEffortCeiling)
	}
	return nil
}

// rigorProbe asks the verifier to identify itself, so doctor reports a fact
// rather than the absence of an error.
type rigorProbe struct{ binary string }

func (p rigorProbe) check(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return devcouncil.VerifierAvailable(probeCtx, p.binary)
}

// wrapNotice breaks a sentence into lines of at most width columns. An empty
// notice wraps to nothing, so a posture that relaxes nothing prints nothing
// rather than a blank continuation line.
func wrapNotice(notice string, width int) []string {
	var lines []string
	var line string
	for _, word := range strings.Fields(notice) {
		switch {
		case line == "":
			line = word
		case len(line)+1+len(word) <= width:
			line += " " + word
		default:
			lines = append(lines, line)
			line = word
		}
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// reportDevMap states the index and the code graph as the two separate things
// they are.
//
// It was one line: the index's symbol and edge counts printed beside the
// artifact's path. That asserts of one file a number that came from another,
// and the two do diverge — while this repository's index stood at generation 4
// holding 4,249 symbols, the artifact carried generation 2 and 2,713, and
// doctor reported the artifact as holding 4,249.
//
// The line was also printed only when the index answered and held symbols, so a
// repository whose index would not open said nothing about navigation at all.
// The row an operator opens doctor to read is the row that disappeared exactly
// when there was something to read. Both halves now always report, including
// when what they have to report is that they could not look.
func reportDevMap(out io.Writer, ctx context.Context, mc *devmap.Client) {
	status, err := mc.Status(ctx)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(out, "  devmap          index UNAVAILABLE: %v\n", err)
		_, _ = fmt.Fprintln(out, "                  navigation tools will report unavailable; the scope rung falls back to same-directory")
	case status.NodeCount <= 0:
		_, _ = fmt.Fprintln(out, "  devmap          index holds no symbols — run `manvi map build`")
	default:
		_, _ = fmt.Fprintf(out, "  devmap          index generation %d (%d symbols, %d edges)%s\n",
			status.GenerationID, status.NodeCount, status.EdgeCount, staleSuffix(status))
	}

	graph := graphArtifactPath()
	m, loadErr := loadGraph(graph)
	switch {
	case loadErr != nil:
		_, _ = fmt.Fprintf(out, "                  %s UNREADABLE: %v\n", graph, loadErr)
	case m == nil:
		_, _ = fmt.Fprintf(out, "                  no %s — the scope rung will record repo_map.unavailable\n", graph)
	default:
		p := m.Provenance()
		generation := "unstamped"
		if p.Stamped {
			generation = fmt.Sprintf("generation %d", p.GenerationID)
		}
		_, _ = fmt.Fprintf(out, "                  %s (%d symbols over %d files, %s)\n",
			graph, p.Nodes, m.Stats().Files, generation)
		if status != nil {
			for _, note := range m.DisagreementsWith(status.GenerationID, status.NodeCount) {
				_, _ = fmt.Fprintf(out, "                  DIVERGED: %s\n", note)
			}
		}
	}
}

// staleSuffix marks an index older than the tree it describes.
func staleSuffix(status *devmap.Status) string {
	if status.IsFresh {
		return ""
	}
	return " — STALE, built before the current working tree"
}

// containmentDoctorOS and probeContainmentLauncher are seams so tests can
// verify doctor's containment output across platforms and launcher states.
var (
	containmentDoctorOS      = func() string { return runtime.GOOS }
	probeContainmentLauncher = checkFixedLauncher
)

// checkFixedLauncher verifies that a fixed absolute launcher binary exists and
// is executable, never consulting PATH.
func checkFixedLauncher(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s is missing: %w", path, err)
	}
	if info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", path)
	}
	return nil
}

// reportExecContainment prints the effective containment mode, its origin, any
// operator-allowlisted paths, and host launcher readiness for
// /usr/bin/sandbox-exec or /usr/bin/bwrap.
func reportExecContainment(out io.Writer, reg *flags.Registry) {
	goos := containmentDoctorOS()
	mode, origin := effectiveExecContainmentForOS(reg, goos)
	_, _ = fmt.Fprintf(out, "  containment     %s (%s)\n", mode, origin)
	if allowPaths := execContainmentAllowPaths(reg); len(allowPaths) > 0 {
		_, _ = fmt.Fprintf(out, "                  allow paths: %s\n", strings.Join(allowPaths, ", "))
	}

	reportLauncher := func(path string, active bool) {
		if err := probeContainmentLauncher(path); err != nil {
			if active {
				_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: %v — contained shell and verify commands will be refused\n", err)
			} else {
				_, _ = fmt.Fprintf(out, "                  launcher UNAVAILABLE: %v\n", err)
			}
			return
		}
		_, _ = fmt.Fprintf(out, "                  launcher ready: %s\n", path)
	}

	switch mode {
	case execContainmentSecrets:
		if goos != "darwin" {
			_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: %s exists only on macOS (this host is %s) — contained shell and verify commands will be refused\n",
				sandbox.SandboxExecPath, goos)
			return
		}
		reportLauncher(sandbox.SandboxExecPath, true)
	case execContainmentWorkspace:
		switch goos {
		case "darwin":
			reportLauncher(sandbox.SandboxExecPath, true)
		case "linux":
			reportLauncher(sandbox.BwrapPath, true)
		default:
			_, _ = fmt.Fprintf(out, "                  UNAVAILABLE: local OS containment is unsupported on %s — contained shell and verify commands will be refused\n", goos)
		}
	default:
		switch goos {
		case "darwin":
			reportLauncher(sandbox.SandboxExecPath, false)
		case "linux":
			reportLauncher(sandbox.BwrapPath, false)
		default:
			_, _ = fmt.Fprintf(out, "                  launcher UNAVAILABLE: no local OS containment launcher on %s\n", goos)
		}
	}
}

// probeArtifactFileSystem is the artifact store's probe of its own file
// system; a variable so a test can stand in for one that cannot be asked.
var probeArtifactFileSystem = (*artifacts.Store).ProbeFileSystem

// reportArtifactFileSystem says whether the artifact store is on a file system
// where its entries can be read and written single-link, with the same decision
// every read and write of the store takes, asked of the directory those reach
// (newArtifactStore's, from its anchor and through no link). It creates
// nothing: a store that does not exist yet is answered for the nearest
// directory that does, which is where it would be made, and the line says so,
// only when the probe did answer for that directory.
//
// Three answers, never confused: supported; REFUSED, which is what every
// artifact read and write will answer there (the reason names the file system
// and the remedy); and UNDETERMINED, which is not a pass. Like every other row
// that is not a pass, neither changes doctor's exit status: the report is the
// answer.
func reportArtifactFileSystem(out io.Writer, store *artifacts.Store) {
	probe, err := probeArtifactFileSystem(store)
	var refused *treefile.UnsupportedFileSystemError
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(out, "  artifact fs     supported: %s at %s\n", hygiene.EscapeLine(probe.FileSystem), hygiene.EscapeLine(probe.Probed))
	case errors.As(err, &refused):
		_, _ = fmt.Fprintf(out, "  artifact fs     REFUSED: %s\n", hygiene.EscapeLine(err.Error()))
		_, _ = fmt.Fprintln(out, "                  every artifact read and write (plans, notes, lessons) will be refused there")
	case errors.Is(err, treefile.ErrRefused):
		_, _ = fmt.Fprintf(out, "  artifact fs     REFUSED: %s\n", hygiene.EscapeLine(err.Error()))
		_, _ = fmt.Fprintln(out, "                  every artifact read and write (plans, notes, lessons) will be refused there")
	default:
		_, _ = fmt.Fprintf(out, "  artifact fs     UNDETERMINED (not a pass): %s\n", hygiene.EscapeLine(err.Error()))
		_, _ = fmt.Fprintln(out, "                  whether artifacts can be read and written single-link there is unknown;")
		_, _ = fmt.Fprintln(out, "                  reads and writes that cannot confirm it will refuse")
	}
	if probe.Ancestor {
		_, _ = fmt.Fprintf(out, "                  %s does not exist yet; probed its nearest existing directory\n", hygiene.EscapeLine(probe.Dir))
	}
}
