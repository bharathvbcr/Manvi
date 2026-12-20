# ManviBench Head-to-Head Report (local-multi-peer-h2h)

- **Schedule**: `rotate` (seed=0, repeat=2)
- **Tasks**: classfix
- **Active harnesses**: manvi, aider, opencode, pi

## Harness Summary

| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| manvi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 20.10 | 20.10 / 20.40 / 20.70 | 0.30 | 2 | 0.0000 |
| aider | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 23.00 | 23.00 / 29.00 / 35.00 | 6.00 | n/a | n/a |
| opencode | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 35.10 | 35.10 / 35.10 / 35.10 | 0.00 | n/a | n/a |
| pi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 16.20 | 16.20 / 25.60 / 35.00 | 9.40 | n/a | n/a |

## Paired Deltas vs manvi

Positive pass-rate delta (`manvi - comparator`) favors `manvi`; negative token, wall-time, and tool-error deltas mean `manvi` used fewer resources or incurred fewer errors.

| Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Time Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Verdict |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| aider | 2 | +0.0 pp [+0.0, +0.0] * | n/a | n/a | -8.6 [-14.3, -2.9] | n/a | degenerate |
| opencode | 2 | +0.0 pp [+0.0, +0.0] * | n/a | n/a | -14.7 [-15.0, -14.4] | n/a | degenerate |
| pi | 2 | +0.0 pp [+0.0, +0.0] * | n/a | n/a | -5.2 [-14.3, +3.9] | n/a | degenerate |

## Statistical Noise Floor

- **Grid**: 2 repeat(s) x 1 task(s) (2 episodes per arm)
- **Single-episode resolution**: 50.0 pp
- **Minimum-detectable delta (95% CI)**: +/-98.0 pp
- **Interpretation**: At 2 repeat(s) x 1 task(s) (2 episodes/arm), a single episode flip moves pass rate by 50.0 pp and the two-sided 95% noise floor is +/-98.0 pp; smaller differences are indistinguishable from sampling noise.

> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.

## Per-Task Breakdown

| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| classfix | manvi | 0/2 | 0.0% | 20.10 | 20.40 | 20.70 | 0.30 | 2 |
| classfix | aider | 0/2 | 0.0% | 23.00 | 29.00 | 35.00 | 6.00 | n/a |
| classfix | opencode | 0/2 | 0.0% | 35.10 | 35.10 | 35.10 | 0.00 | n/a |
| classfix | pi | 0/2 | 0.0% | 16.20 | 25.60 | 35.00 | 9.40 | n/a |

## Interleaved Execution Order

- `classfix` rep 0: manvi -> aider -> opencode -> pi
- `classfix` rep 1: aider -> opencode -> pi -> manvi
