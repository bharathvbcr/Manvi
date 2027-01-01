package serve

import (
	"regexp"
	"slices"
	"strings"
	"sync"
)

// testFailures names what failed in the output of a test command, and how often
// it says so. A name carries its Go package or cargo target, because two can hold
// a test of the same name. What fails without naming a test, such as a build, a
// panic or an abort, has a name of its own here. It is empty when nothing in the
// output can be read as a failure.
func testFailures(program, output string) map[string]int {
	pat := failurePatterns()
	output = gatePatterns().ansiCodes.ReplaceAllString(strings.ReplaceAll(output, "\r\n", "\n"), "")
	found := map[string]int{}
	mark := func(name string) { found[name] = 1 }
	var pending []string // named, and still waiting for the line that says where
	settle := func(where string) {
		for _, name := range pending {
			found[where+" "+name]++
		}
		if len(pending) == 0 {
			mark(where)
		}
		pending = nil
	}
	target := ""
	for line := range strings.SplitSeq(output, "\n") {
		switch program {
		case "go":
			if m := pat.goTest.FindStringSubmatch(line); m != nil {
				pending = append(pending, m[1])
			} else if pat.goPanic.MatchString(line) {
				pending = append(pending, "panic")
			} else if m := pat.goPackage.FindStringSubmatch(line); m != nil {
				if m[2] != "" {
					pending = nil
				}
				settle(m[1] + m[2])
			}
		case "cargo":
			if m := pat.cargoTest.FindStringSubmatch(line); m != nil {
				// A documentation test is named by its line, which other edits move.
				pending = append(pending, pat.cargoDocLine.ReplaceAllString(m[1], ""))
			} else if m := pat.cargoTarget.FindStringSubmatch(line); m != nil {
				target = m[1]
				settle(target)
			} else if m := pat.cargoExit.FindStringSubmatch(line); m != nil {
				mark(target + " " + m[1])
			} else if m := pat.cargoBuild.FindStringSubmatch(line); m != nil {
				mark("build of " + m[1])
			}
		case "pytest":
			if m := pat.pytest.FindStringSubmatch(line); m != nil {
				mark(m[1])
			}
		case "swift":
			if m := pat.swift.FindStringSubmatch(line); m != nil {
				mark(m[1])
			}
		default: // vitest, jest and node --test
			if m := pat.nodeFile.FindStringSubmatch(line); m != nil && m[1] != "Console" {
				mark(m[1])
			} else if m := pat.nodeTest.FindStringSubmatch(line); m != nil {
				found[m[1]]++
			}
		}
	}
	for _, name := range pending {
		found[name]++
	}
	return found
}

// newTestFailures lists what failed on the changed tree and not, or not as often,
// on the unchanged one.
func newTestFailures(changed, unchanged map[string]int) []string {
	var added []string
	for name, n := range changed {
		if n > unchanged[name] {
			added = append(added, name)
		}
	}
	slices.Sort(added)
	return added
}

// testFailureList puts names into a reason, shortened where there are many.
func testFailureList(names []string) string {
	const most = 5
	more := ""
	if len(names) > most {
		names, more = names[:most], ", ..."
	}
	short := make([]string, len(names))
	for i, name := range names {
		short[i] = truncateReviewText(name, 200)
	}
	return strings.Join(short, ", ") + more
}

type failurePatternSet struct {
	goTest, goPanic, goPackage, cargoTest, cargoDocLine, cargoTarget, cargoExit, cargoBuild, pytest, swift, nodeFile, nodeTest *regexp.Regexp
}

var failurePatterns = sync.OnceValue(func() *failurePatternSet {
	return &failurePatternSet{
		goTest:       regexp.MustCompile(`^\s*--- FAIL: (\S+)`),
		goPanic:      regexp.MustCompile(`^(?:panic|fatal error): `),
		goPackage:    regexp.MustCompile(`^FAIL\t(\S+)(?:\t.*|( \[.+\]))?$`),
		cargoTest:    regexp.MustCompile(`^test (.+) \.\.\. FAILED$`),
		cargoDocLine: regexp.MustCompile(` \(line \d+\)`),
		cargoTarget:  regexp.MustCompile("^error: (?:doc)?test failed, to rerun pass `(.+)`$"),
		cargoExit:    regexp.MustCompile(`^  process didn't exit successfully: .*\(((?:signal|exit status|exit code): \w+)`),
		cargoBuild:   regexp.MustCompile("^error: could not compile (`[^`]+`(?: \\([^)]*\\))?)"),
		pytest:       regexp.MustCompile(`^(?:FAILED|ERROR) (\S.*?(?:\[.*?\])?)(?: - .*)?$`),
		swift:        regexp.MustCompile(`^Test Case '(.+)' failed`),
		nodeFile:     regexp.MustCompile(`^\s*(?:FAIL|●)\s+(\S.*?)(?:\s+\([\d.]+ ?m?s\))?\s*$`),
		nodeTest:     regexp.MustCompile(`^\s*(?:not ok \d+ -|✖) (.+?)(?: \([\d.]+ ?m?s\))?\s*$`),
	}
})
