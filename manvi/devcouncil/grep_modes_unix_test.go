//go:build unix

package devcouncil

import "testing"

// grepGateSuitesUnix are the adversarial grep tests that need unix links,
// run again on the partitioned path by TestGrepGateSuitesOnThePartitionedPath.
var grepGateSuitesUnix = []struct {
	name string
	fn   func(*testing.T)
}{
	{"TestW21GrepCapSlotTakenByDroppedMatchLeaksWithheldMatch", TestW21GrepCapSlotTakenByDroppedMatchLeaksWithheldMatch},
	{"TestW21GrepTransientLinkSkippedCountersIndependentOfWithheldContent", TestW21GrepTransientLinkSkippedCountersIndependentOfWithheldContent},
	{"TestW21GrepOtherTransientShapesArePatternIndependent", TestW21GrepOtherTransientShapesArePatternIndependent},
	{"TestW21GrepLinkOnlyDuringRelistIsPatternIndependent", TestW21GrepLinkOnlyDuringRelistIsPatternIndependent},
	{"TestW21GrepRenameOverBeforeRelistIsPatternIndependent", TestW21GrepRenameOverBeforeRelistIsPatternIndependent},
	{"TestW21GrepLinkMadeAfterTheEnginesRelistIsRejudgedPatternIndependent", TestW21GrepLinkMadeAfterTheEnginesRelistIsRejudgedPatternIndependent},
	{"TestW21GrepLinkPresentAtListingRemovedBeforeSearchIsPatternIndependent", TestW21GrepLinkPresentAtListingRemovedBeforeSearchIsPatternIndependent},
	{"TestZadvW17GrepRaceErrorLeaksPerPatternBit", TestZadvW17GrepRaceErrorLeaksPerPatternBit},
	{"TestZadvW17CandidateAAloneStillLeaksThroughTheWithheldReport", TestZadvW17CandidateAAloneStillLeaksThroughTheWithheldReport},
	{"TestGrepLinkToAWithheldFileMidSearchIsPatternIndependent", TestGrepLinkToAWithheldFileMidSearchIsPatternIndependent},
	{"TestGrepHardLinkFromOutsideTheRootTakesTheFullPath", TestGrepHardLinkFromOutsideTheRootTakesTheFullPath},
}
