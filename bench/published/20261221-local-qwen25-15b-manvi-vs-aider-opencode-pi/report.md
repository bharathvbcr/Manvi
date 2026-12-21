# ManviBench Head-to-Head Report (local-qwen25-15b-clean)

- **Schedule**: `rotate` (seed=0, repeat=2)
- **Tasks**: classfix
- **Active harnesses**: manvi, aider, opencode, pi

## Harness Summary

| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| manvi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 69.50 | 69.50 / 76.65 / 83.80 | 7.15 | 1 | 0.0000 |
| aider | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 55.00 | 55.00 / 65.05 / 75.10 | 10.05 | 0 | n/a |
| opencode | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 169.20 | 169.20 / 174.05 / 178.90 | 4.85 | 0 | 0.0000 |
| pi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 49.30 | 49.30 / 61.00 / 72.70 | 11.70 | 0 | 0.0000 |

## Paired Deltas vs manvi

Positive pass-rate delta (`manvi - comparator`) favors `manvi`; negative token, wall-time, and tool-error deltas mean `manvi` used fewer resources or incurred fewer errors.

| Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Time Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Verdict |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| aider | 2 | +0.0 pp [+0.0, +0.0] * | +1274.5 [-1190.0, +3739.0] | +283.0 [+186.0, +380.0] | +11.6 [-5.6, +28.8] | +0.5 [+0.0, +1.0] | degenerate |
| opencode | 2 | +0.0 pp [+0.0, +0.0] * | -3541.5 [-5045.0, -2038.0] | +85.0 [+24.0, +146.0] | -97.4 [-99.7, -95.1] | +0.5 [+0.0, +1.0] | degenerate |
| pi | 2 | +0.0 pp [+0.0, +0.0] * | +2534.0 [+1030.0, +4038.0] | -142.5 [-160.0, -125.0] | +15.6 [+11.1, +20.2] | +0.5 [+0.0, +1.0] | degenerate |

## Statistical Noise Floor

- **Grid**: 2 repeat(s) x 1 task(s) (2 episodes per arm)
- **Single-episode resolution**: 50.0 pp
- **Minimum-detectable delta (95% CI)**: +/-98.0 pp
- **Interpretation**: At 2 repeat(s) x 1 task(s) (2 episodes/arm), a single episode flip moves pass rate by 50.0 pp and the two-sided 95% noise floor is +/-98.0 pp; smaller differences are indistinguishable from sampling noise.

> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.

## Per-Task Breakdown

| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| classfix | manvi | 0/2 | 0.0% | 69.50 | 76.65 | 83.80 | 7.15 | 1 |
| classfix | aider | 0/2 | 0.0% | 55.00 | 65.05 | 75.10 | 10.05 | 0 |
| classfix | opencode | 0/2 | 0.0% | 169.20 | 174.05 | 178.90 | 4.85 | 0 |
| classfix | pi | 0/2 | 0.0% | 49.30 | 61.00 | 72.70 | 11.70 | 0 |

## Interleaved Execution Order

- `classfix` rep 0: manvi -> aider -> opencode -> pi
- `classfix` rep 1: aider -> opencode -> pi -> manvi
