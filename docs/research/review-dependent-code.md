# Study: does showing reviewers the code that depends on a change find more defects? (`MANVI_EXP_REVIEW_DEPENDENT_CODE`)

- **Status**: `iterate`, off by default
- **Flag**: `MANVI_EXP_REVIEW_DEPENDENT_CODE` (environment variable; only `1` turns it on)
- **Code**: `manvi/serve/pr_review_dependents.go`

With the flag on, every reviewer's prompt carries the source of code outside the shown diff that DevMap says depends on
the change, cut to 12 KB at most. With it off, reviewers are given only the names of the callers that DevMap's diff check
reported, and look code up themselves with `review_symbol` and `review_source`.

## Pre-stated hypothesis

Over 30 past pull requests that each brought in a defect fixed later, reviews with the flag on find at least 5 more of the
known defects than reviews with it off, at no more than 1.5 times the cost, and report no more false findings.

## Refuting result

Any of: fewer than 5 more known defects found, more than 1.5 times the cost, or more false findings.

## Baseline comparison

The 30-change comparison has not been run. A smaller pilot was, on 2026-12-29:

- Ten merged Manvi changes. For each, a later fix changed lines that the change itself had written, and a separate check
  confirmed the defect was real, came in with that change, and was visible in its diff.
- Prompts were Manvi's own for the correctness reviewer, built with a real DevMap index at the reviewed commit. The two
  sides differed only in that section. The instructions about lookup tools were removed from both, because the reviewers
  had none.
- One fresh reviewer read each of the 20 prompts, outside Manvi, and opened nothing else. Graders who did not know which
  side a review came from checked every finding against the code.

| | flag on | flag off |
|---|---:|---:|
| Known defect found | 4 of 10 | 4 of 10 (the same four) |
| Findings graded true | 63 | 67 |
| Of those, graded major or blocker | 31 | 36 |
| Findings graded false | 3 | 2 |
| Prompt bytes, all ten | 870,951 | 784,037 |

Limits: one review for each side, one persona, no lookup tools, one repository. Each defect was in lines the change wrote,
so a caller left behind elsewhere, which is where this code should help most, was never tested. The difference in findings
is too small to say the flag does harm.

## Decision

`iterate`: off by default. The section makes prompts 11% larger and has not shown a gain. DevMap's caller check, the
lookup tools and the shared prompt cache do not depend on it and stay on.

It becomes the default only if the 30-change comparison meets the hypothesis. That comparison has to run through Manvi's
own review with the lookup tools available, and has to include changes whose defect is a caller the change did not update.
If it is refuted, the flag and the code behind it are removed.

## Owning-loop handover spec

- **Owner**: `manvi-pr-review`
- **Run**: `manvi review --base <merge-base> --head <head> --json` on each change, with and without the flag, and score
  the findings blind. `budget.review_nano_usd` is the cost and `devmap_context.dependents` says what was shown.
- **Adopt**: make it unconditional, remove the flag, and set this study to `adopt`.
- **Drop**: remove `prDependents`' source path and the flag, keep naming the reported callers, and set it to `drop`.
