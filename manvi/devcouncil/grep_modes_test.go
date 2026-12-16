package devcouncil

import (
	"context"
	json "encoding/json/v2"
	"strings"
	"testing"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/dcgrep"
	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/testsupport"
)

// forcePartitioned makes every devcouncil_grep in the test take the partitioned
// path, as it does against a dcgrep that does not advertise exclude_paths.
func forcePartitioned(t *testing.T) {
	t.Helper()
	prev := grepExcludeProbe
	grepExcludeProbe = func(context.Context, *dcgrep.Client) bool { return false }
	t.Cleanup(func() { grepExcludeProbe = prev })
}

// The withheld-file suites run against the real dcgrep, which advertises
// exclude_paths, so on their own they cover the single excluded search. These
// run the same tests again on the partitioned path, so both ways of keeping a
// refused file out of the engine are held to the same oracle.
var grepGateSuites = []struct {
	name string
	fn   func(*testing.T)
}{
	{"TestGrepOutputDoesNotDependOnMatchesInAWithheldEnvFile", TestGrepOutputDoesNotDependOnMatchesInAWithheldEnvFile},
	{"TestGrepStillSaysWhichFilesTheReadGateWithholds", TestGrepStillSaysWhichFilesTheReadGateWithholds},
	{"TestGrepOutputDoesNotDependOnMatchesInAHardLinkedFile", TestGrepOutputDoesNotDependOnMatchesInAHardLinkedFile},
	{"TestGrepTruncationCannotBeInfluencedByWithheldMatches", TestGrepTruncationCannotBeInfluencedByWithheldMatches},
	{"TestGrepStillReportsATruncationVisibleMatchesCause", TestGrepStillReportsATruncationVisibleMatchesCause},
	{"TestGrepFilesSearchedDoesNotDependOnAWithheldFile", TestGrepFilesSearchedDoesNotDependOnAWithheldFile},
	{"TestGrepSearchesAroundAWithheldFileInANestedDirectory", TestGrepSearchesAroundAWithheldFileInANestedDirectory},
	{"TestGrepRefusesAFanOutPastTheSubsearchBound", TestGrepRefusesAFanOutPastTheSubsearchBound},
	{"TestAdvGrepWholeReplyIndependentOfRefusedFileContent", TestAdvGrepWholeReplyIndependentOfRefusedFileContent},
	{"TestAdvGrepMatchingAndNonMatchingPatternsAreIndistinguishable", TestAdvGrepMatchingAndNonMatchingPatternsAreIndistinguishable},
	{"TestAdvGrepInvalidPatternReplyDoesNotDependOnWithheldFiles", TestAdvGrepInvalidPatternReplyDoesNotDependOnWithheldFiles},
	{"TestAdvGrepSkippedAndFilesSearchedCountOnlyUnrefusedFiles", TestAdvGrepSkippedAndFilesSearchedCountOnlyUnrefusedFiles},
	{"TestAdvGrepDirectorySubsearchDoesNotReadIgnoredSecrets", TestAdvGrepDirectorySubsearchDoesNotReadIgnoredSecrets},
	{"TestAdvGrepScopeShapesWithAWithheldFile", TestAdvGrepScopeShapesWithAWithheldFile},
	{"TestAdvGrepHardLinkCreatedBetweenListingAndSearchIsWithheldOnRetry", TestAdvGrepHardLinkCreatedBetweenListingAndSearchIsWithheldOnRetry},
	{"TestAdvGrepFanOutRefusalIsPatternIndependent", TestAdvGrepFanOutRefusalIsPatternIndependent},
	{"TestAdvGrepListingCeilingRefusalIsPatternIndependent", TestAdvGrepListingCeilingRefusalIsPatternIndependent},
	{"TestAdvGrepSearchesATrailingDotNameTheReadGateRefuses", TestAdvGrepSearchesATrailingDotNameTheReadGateRefuses},
	{"TestGrepPartitionedSubsearchesRunConcurrentlyUpToBound", TestGrepPartitionedSubsearchesRunConcurrentlyUpToBound},
	{"TestGrepPartitionedSubsearchCancelsSiblingsOnError", TestGrepPartitionedSubsearchCancelsSiblingsOnError},
	{"TestGrepPartitionedSubsearchDeterministicFolding", TestGrepPartitionedSubsearchDeterministicFolding},
}

func TestGrepGateSuitesOnThePartitionedPath(t *testing.T) {
	for _, s := range append(grepGateSuites, grepGateSuitesUnix...) {
		t.Run(s.name, func(t *testing.T) {
			forcePartitioned(t)
			s.fn(t)
		})
	}
}

// A probe that says exclude_paths is there while the search refuses it (a
// binary replaced between the two) must not turn into a failed call: the
// search falls back to the partitioned path and answers as it would have.
func TestGrepFallsBackToPartitionedWhenTheSearchRefusesExcludePaths(t *testing.T) {
	f := newFixture(t)
	writeRepoFile(t, f.root, ".env", "TOKEN=needle\n")
	writeRepoFile(t, f.root, "src/a.txt", "needle a\n")
	writeRepoFile(t, f.root, "lib/b.txt", "needle b\n")
	standin := installStandin(t, "dcgrep-noexclude", standinSpec{
		Mode:                "dcgrep-concurrency",
		RealGrep:            testsupport.DCGrep(t),
		DisableExcludePaths: true,
	})
	f.reg.deps.Grep = dcgrep.New(standin, f.root)
	prev := grepExcludeProbe
	probed := 0
	grepExcludeProbe = func(context.Context, *dcgrep.Client) bool { probed++; return true }
	t.Cleanup(func() { grepExcludeProbe = prev })

	result := f.call("devcouncil_grep", map[string]any{"pattern": "needle", "include_ignored": true})
	if probed == 0 {
		t.Fatal("the excluded search was never attempted")
	}
	if result.IsError || strings.Contains(result.Text, "exclude_paths") {
		t.Fatalf("the refused exclude list reached the reply: %s", result.Text)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(result.Text), &payload); err != nil {
		t.Fatalf("unparseable payload: %v (%q)", err, result.Text)
	}
	got := grepPaths(t, payload)
	if strings.Join(got, ",") != "lib/b.txt,src/a.txt" {
		t.Fatalf("matched paths = %v, want [lib/b.txt src/a.txt]", got)
	}
	withheld := jsonObj(t, payload["withheld"], "withheld")
	rules := jsonObj(t, withheld["rules"], "withheld.rules")
	if rules[".env"] != "path.secret_read" {
		t.Fatalf("withheld rules = %v, want .env under path.secret_read", rules)
	}
}
