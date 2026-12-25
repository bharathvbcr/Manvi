package serve

import "strings"

// prCategoryAliases maps other names reviewers give the categories the prompt
// lists onto the listed one. Only names that mean the same thing are here. A
// narrower kind of defect ("deadlock", "injection") or a vague one ("bug",
// "code-quality") is not: two findings that share a line and one of those may
// be two defects.
var prCategoryAliases = map[string]string{
	"security-bug":           "security",
	"security-issue":         "security",
	"security-vulnerability": "security",
	"vulnerability":          "security",

	"correctness-bug":        "correctness",
	"functional-correctness": "correctness",
	"incorrect-logic":        "correctness",
	"logic":                  "correctness",
	"logic-bug":              "correctness",
	"logic-error":            "correctness",
	"logical-error":          "correctness",

	"error-management":   "error-handling",
	"exception-handling": "error-handling",

	"concurrency-bug":   "concurrency",
	"concurrency-issue": "concurrency",
	"race":              "concurrency",
	"race-condition":    "concurrency",
	"thread-safety":     "concurrency",

	"efficiency":        "performance",
	"perf":              "performance",
	"performance-issue": "performance",

	"code-maintainability": "maintainability",
	"maintenance":          "maintainability",
}

// prCanonicalCategory is the one name for a category and its aliases: spaces,
// underscores and hyphens spell the same word, and a name no alias covers is
// its own.
func prCanonicalCategory(category string) string {
	c := strings.Join(strings.FieldsFunc(strings.ToLower(category), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '_' || r == '-'
	}), "-")
	if canonical, ok := prCategoryAliases[c]; ok {
		return canonical
	}
	return c
}

// prSameCategory is true when two different category names mean the same one.
// A finding without a category says nothing to compare.
func prSameCategory(a, b string) bool {
	ca := prCanonicalCategory(a)
	return ca != "" && ca == prCanonicalCategory(b)
}
