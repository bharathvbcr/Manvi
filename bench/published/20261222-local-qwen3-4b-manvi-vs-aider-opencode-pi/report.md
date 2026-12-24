# ManviBench Head-to-Head Report (local-qwen3-4b-parity)

- **Schedule**: `rotate` (seed=0, repeat=2)
- **Tasks**: classfix
- **Active harnesses**: manvi, aider, opencode, pi

## Harness Summary

| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Min-of-N (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| manvi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 280.00 | 280.00 / 280.00 / 280.00 | 0.00 | 3 | 0.0000 |
| aider | ok | 2/2 | 0 | 100.0% | 100.0% [100.0, 100.0] * | 61.80 | 61.80 / 70.00 / 78.20 | 8.20 | 0 | n/a |
| opencode | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 280.10 | 280.10 / 280.10 / 280.10 | 0.00 | 0 | n/a |
| pi | ok | 0/2 | 0 | 0.0% | 0.0% [0.0, 0.0] * | 163.80 | 163.80 / 170.75 / 177.70 | 6.95 | 0 | 0.0000 |

## Paired Deltas vs manvi

Positive pass-rate delta (`manvi - comparator`) favors `manvi`; negative token, wall-time, and tool-error deltas mean `manvi` used fewer resources or incurred fewer errors.

| Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Time Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Verdict |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| aider | 2 | -100.0 pp [-100.0, -100.0] * | +9169.0 [+7640.0, +10698.0] | -62.5 [-81.0, -44.0] | +210.0 [+201.8, +218.2] | +1.5 [+1.0, +2.0] | degenerate |
| opencode | 2 | +0.0 pp [+0.0, +0.0] * | +9223.0 [+7694.0, +10752.0] | +203.5 [+159.0, +248.0] | -0.1 [-0.1, -0.1] * | +1.5 [+1.0, +2.0] | degenerate |
| pi | 2 | +0.0 pp [+0.0, +0.0] * | +4884.0 [+3334.0, +6434.0] | -275.0 [-317.0, -233.0] | +109.2 [+102.3, +116.2] | +1.5 [+1.0, +2.0] | degenerate |

## Statistical Noise Floor

- **Grid**: 2 repeat(s) x 1 task(s) (2 episodes per arm)
- **Single-episode resolution**: 50.0 pp
- **Minimum-detectable delta (95% CI)**: +/-98.0 pp
- **Interpretation**: At 2 repeat(s) x 1 task(s) (2 episodes/arm), a single episode flip moves pass rate by 50.0 pp and the two-sided 95% noise floor is +/-98.0 pp; smaller differences are indistinguishable from sampling noise.

> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.

## Per-Task Breakdown

| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| classfix | manvi | 0/2 | 0.0% | 280.00 | 280.00 | 280.00 | 0.00 | 3 |
| classfix | aider | 2/2 | 100.0% | 61.80 | 70.00 | 78.20 | 8.20 | 0 |
| classfix | opencode | 0/2 | 0.0% | 280.10 | 280.10 | 280.10 | 0.00 | 0 |
| classfix | pi | 0/2 | 0.0% | 163.80 | 170.75 | 177.70 | 6.95 | 0 |

## Interleaved Execution Order

- `classfix` rep 0: manvi -> aider -> opencode -> pi
- `classfix` rep 1: aider -> opencode -> pi -> manvi
