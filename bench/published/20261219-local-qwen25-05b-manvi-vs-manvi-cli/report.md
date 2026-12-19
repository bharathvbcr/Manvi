# ManviBench Head-to-Head Report (local-h2h)

- **Schedule**: `rotate` (seed=0, repeat=2)
- **Tasks**: binsearch, classfix
- **Active harnesses**: manvi, manvi-cli

## Harness Summary

| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| manvi | ok | 0/4 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 22.45 | 20.90 / 23.95 / 25.10 | 1.13 | 2 | 0.0000 |
| manvi-cli | ok | 0/4 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 36.50 | 36.30 / 36.70 / 39.20 | 0.73 | 5 | n/a |

## Paired Deltas vs manvi

Positive pass-rate delta (`manvi - comparator`) favors `manvi`; negative token delta means `manvi` used fewer tokens.

| Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Verdict |
| --- | ---: | ---: | ---: | ---: | --- |
| manvi-cli | 2 | +0.0 pp [+0.0, +0.0] * | -2455.8 [-3139.5, -1772.0] | -98.0 [-100.5, -95.5] | degenerate |

## Statistical Noise Floor

- **Grid**: 2 repeat(s) x 2 task(s) (4 episodes per arm)
- **Single-episode resolution**: 25.0 pp
- **Minimum-detectable delta (95% CI)**: +/-69.3 pp
- **Interpretation**: At 2 repeat(s) x 2 task(s) (4 episodes/arm), a single episode flip moves pass rate by 25.0 pp and the two-sided 95% noise floor is +/-69.3 pp; smaller differences are indistinguishable from sampling noise.

> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.

## Per-Task Breakdown

| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| binsearch | manvi | 0/2 | 0.0% | 24.00 | 24.55 | 25.10 | 0.55 | 1 |
| binsearch | manvi-cli | 0/2 | 0.0% | 36.70 | 36.70 | 36.70 | 0.00 | 3 |
| classfix | manvi | 0/2 | 0.0% | 20.90 | 22.40 | 23.90 | 1.50 | 1 |
| classfix | manvi-cli | 0/2 | 0.0% | 36.30 | 37.75 | 39.20 | 1.45 | 2 |

## Interleaved Execution Order

- `binsearch` rep 0: manvi -> manvi-cli
- `classfix` rep 0: manvi-cli -> manvi
- `binsearch` rep 1: manvi -> manvi-cli
- `classfix` rep 1: manvi-cli -> manvi
