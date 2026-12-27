# ManviBench Head-to-Head Report (h2h)

> **Read this first.** Inconclusive: this run supports no ranking, and the publisher makes Manvi.
>
> - One Claude Code attempt (classfix, second repeat, 308.8 s) is void, because the benchmark closed it while its model requests were waiting. The tables below still count it. Without it Claude Code has 0 of 17.
> - 29 of the 144 attempts were stopped by the limit of 30 model requests: Claude Code 14, SWE-agent 8, OpenHands 3, Codex CLI 2, Manvi 1, OpenCode 1. Five more ran out of time.
> - The noise floor below assumes both agents pass as rarely as Manvi (5.6%). At the rates seen for Aider and Manvi it is about 22 points, and Fisher's exact test gives p = 0.34.
> - All limits are in the notes of [summary.json](summary.json).
>
> This block was added by hand after the run.

- **Schedule**: `rotate` (repeat=3)
- **Tasks**: binsearch, classfix, cryptic, multifile, navigate, ttlcache
- **Active harnesses**: manvi-cli, claude, codex, opencode, aider, pi, openhands, swe-agent

## Harness Summary

| Harness | Status | Passed | Starved | Pass Rate | 95% Bootstrap CI | Mean of Best per Task (s) | Wall Min / Med / Max (s) | IQR (s) | Tool Errors | Cost ($) |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| manvi-cli | ok | 1/18 | n/a | 5.6% | 5.6% [0.0, 16.7] | 164.72 | 142.30 / 183.45 / 548.50 | 72.92 | 83 | n/a |
| claude | ok | 0/18 | n/a | 0.0% | 0.0% [0.0, 0.0] * | 357.00 | 308.80 / 406.25 / 1200.10 | 130.02 | 7 | n/a |
| codex | ok | 0/18 | n/a | 0.0% | 0.0% [0.0, 0.0] * | 108.32 | 86.10 / 148.25 / 1200.00 | 55.43 | 92 | n/a |
| opencode | ok | 2/18 | n/a | 11.1% | 11.1% [0.0, 16.7] | 129.70 | 113.60 / 142.80 / 470.00 | 48.37 | 65 | n/a |
| aider | ok | 4/18 | n/a | 22.2% | 22.2% [16.7, 33.3] | 75.53 | 32.80 / 66.40 / 190.80 | 91.50 | 0 | n/a |
| pi | ok | 2/18 | n/a | 11.1% | 11.1% [0.0, 16.7] | 47.88 | 34.70 / 60.50 / 168.10 | 39.43 | 34 | n/a |
| openhands | ok | 0/18 | n/a | 0.0% | 0.0% [0.0, 0.0] * | 187.50 | 145.40 / 246.45 / 1200.00 | 181.37 | 114 | n/a |
| swe-agent | ok | 0/18 | n/a | 0.0% | 0.0% [0.0, 0.0] * | 112.57 | 90.70 / 149.80 / 1200.10 | 74.45 | n/a | n/a |

Each agent decides what it reports as a tool error, and some count a command that exits non-zero while others do not. Do not compare these counts between agents.

No pass in 18 attempts still allows a true pass rate of up to 18.5% (95% confidence).

## Paired Deltas vs manvi-cli

Positive pass-rate delta (`manvi-cli - comparator`) favors `manvi-cli`; negative token, wall-time, and tool-error deltas mean `manvi-cli` used fewer resources or incurred fewer errors.

| Comparator | Paired Reps | Pass-Rate Delta (95% CI) | Prompt Tokens Delta (95% CI) | Output Tokens Delta (95% CI) | Wall Time Delta (s, 95% CI) | Tool Errors Delta (95% CI) | Pass-Rate Verdict |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| claude | 3 | +5.6 pp [+0.0, +16.7] | -297956.9 [-409023.8, -155694.5] | +80.6 [-277.3, +681.0] | -291.0 [-326.3, -244.7] | +4.2 [+3.2, +5.2] | indistinguishable |
| codex | 3 | +5.6 pp [+0.0, +16.7] | +27957.1 [-35956.2, +62716.0] | -722.7 [-2555.3, +334.2] | +4.7 [-176.4, +102.8] | -0.5 [-6.3, +4.5] | indistinguishable |
| opencode | 3 | -5.6 pp [-16.7, +16.7] | n/a | n/a | +48.5 [-2.9, +124.7] | +1.0 [-3.7, +4.0] | indistinguishable |
| aider | 3 | -16.7 pp [-33.3, +0.0] | +80823.8 [+57404.5, +107921.5] | +231.1 [-70.2, +719.2] | +142.2 [+90.4, +230.1] | +4.6 [+3.2, +6.0] | indistinguishable |
| pi | 3 | -5.6 pp [-16.7, +16.7] | +75846.2 [+52062.0, +101308.2] | +356.9 [+165.0, +508.2] | +164.3 [+121.0, +221.0] | +2.7 [+1.5, +3.5] | indistinguishable |
| openhands | 3 | +5.6 pp [+0.0, +16.7] | -40610.5 [-79889.2, -4275.7] | -296.3 [-530.3, -73.7] | -117.1 [-211.1, -51.1] | -1.7 [-2.2, -1.2] | indistinguishable |
| swe-agent | 3 | +5.6 pp [+0.0, +16.7] | +24881.1 [-7886.7, +75314.2] | +31.2 [-532.8, +885.7] | +15.7 [-163.9, +202.9] | n/a | indistinguishable |

## Statistical Noise Floor

- **Grid**: 3 repeat(s) x 6 task(s) (18 episodes per arm)
- **Single-episode resolution**: 5.6 pp
- **Minimum-detectable delta (95% CI)**: +/-15.0 pp
- **Interpretation**: At 3 repeat(s) x 6 task(s) (18 episodes/arm), a single episode flip moves pass rate by 5.6 pp and the two-sided 95% noise floor is +/-15.0 pp; smaller differences are indistinguishable from sampling noise.

> `*` Degenerate zero-width interval (single repeat or zero observed variance across repeats); width reflects absence of spread rather than statistical certainty.

## Per-Task Breakdown

| Task | Harness | Passed | Pass Rate | Min-of-N (s) | Median (s) | Max (s) | IQR (s) | Tool Errors |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| binsearch | manvi-cli | 0/3 | 0.0% | 163.30 | 240.10 | 548.50 | 192.60 | 15 |
| binsearch | claude | 0/3 | 0.0% | 358.30 | 515.00 | 572.90 | 107.30 | 0 |
| binsearch | codex | 0/3 | 0.0% | 121.50 | 149.30 | 150.40 | 14.45 | 0 |
| binsearch | opencode | 0/3 | 0.0% | 128.40 | 189.20 | 271.80 | 71.70 | 20 |
| binsearch | aider | 0/3 | 0.0% | 35.80 | 54.80 | 127.30 | 45.75 | 0 |
| binsearch | pi | 0/3 | 0.0% | 43.00 | 48.50 | 61.50 | 9.25 | 0 |
| binsearch | openhands | 0/3 | 0.0% | 163.30 | 177.10 | 209.50 | 23.10 | 15 |
| binsearch | swe-agent | 0/3 | 0.0% | 127.60 | 129.20 | 138.50 | 5.45 | n/a |
| classfix | manvi-cli | 1/3 | 33.3% | 142.30 | 160.90 | 190.70 | 24.20 | 10 |
| classfix | claude | 0/3 | 0.0% | 308.80 | 400.20 | 421.80 | 56.50 | 0 |
| classfix | codex | 0/3 | 0.0% | 86.10 | 178.30 | 329.40 | 121.65 | 30 |
| classfix | opencode | 2/3 | 66.7% | 127.90 | 138.80 | 145.10 | 8.60 | 1 |
| classfix | aider | 3/3 | 100.0% | 32.80 | 35.70 | 41.60 | 4.40 | 0 |
| classfix | pi | 2/3 | 66.7% | 34.70 | 59.50 | 84.90 | 25.10 | 6 |
| classfix | openhands | 0/3 | 0.0% | 182.50 | 346.70 | 1200.00 | 508.75 | 29 |
| classfix | swe-agent | 0/3 | 0.0% | 90.70 | 116.30 | 165.30 | 37.30 | n/a |
| cryptic | manvi-cli | 0/3 | 0.0% | 150.20 | 179.60 | 185.90 | 17.85 | 2 |
| cryptic | claude | 0/3 | 0.0% | 421.50 | 969.30 | 1200.00 | 389.25 | 5 |
| cryptic | codex | 0/3 | 0.0% | 114.40 | 126.40 | 256.40 | 71.00 | 37 |
| cryptic | opencode | 0/3 | 0.0% | 113.60 | 123.40 | 144.60 | 15.50 | 1 |
| cryptic | aider | 0/3 | 0.0% | 55.30 | 55.70 | 70.40 | 7.55 | 0 |
| cryptic | pi | 0/3 | 0.0% | 36.00 | 39.90 | 88.10 | 26.05 | 7 |
| cryptic | openhands | 0/3 | 0.0% | 283.40 | 323.40 | 420.70 | 68.65 | 22 |
| cryptic | swe-agent | 0/3 | 0.0% | 104.00 | 185.50 | 210.70 | 53.35 | n/a |
| multifile | manvi-cli | 0/3 | 0.0% | 221.30 | 306.10 | 528.30 | 153.50 | 49 |
| multifile | claude | 0/3 | 0.0% | 366.30 | 375.30 | 1200.10 | 416.90 | 2 |
| multifile | codex | 0/3 | 0.0% | 107.40 | 174.70 | 416.00 | 154.30 | 3 |
| multifile | opencode | 0/3 | 0.0% | 139.40 | 295.00 | 312.70 | 86.65 | 38 |
| multifile | aider | 1/3 | 33.3% | 149.30 | 158.40 | 190.80 | 20.75 | 0 |
| multifile | pi | 0/3 | 0.0% | 58.40 | 64.50 | 90.90 | 16.25 | 10 |
| multifile | openhands | 0/3 | 0.0% | 160.70 | 170.20 | 175.10 | 7.20 | 11 |
| multifile | swe-agent | 0/3 | 0.0% | 128.90 | 212.10 | 1200.10 | 535.60 | n/a |
| navigate | manvi-cli | 0/3 | 0.0% | 149.00 | 175.70 | 181.00 | 16.00 | 5 |
| navigate | claude | 0/3 | 0.0% | 321.80 | 371.30 | 445.30 | 61.75 | 0 |
| navigate | codex | 0/3 | 0.0% | 126.20 | 137.20 | 147.20 | 10.50 | 3 |
| navigate | opencode | 0/3 | 0.0% | 141.00 | 144.60 | 149.90 | 4.45 | 4 |
| navigate | aider | 0/3 | 0.0% | 135.20 | 140.00 | 156.40 | 10.60 | 0 |
| navigate | pi | 0/3 | 0.0% | 38.10 | 54.00 | 92.10 | 27.00 | 8 |
| navigate | openhands | 0/3 | 0.0% | 189.70 | 330.90 | 712.10 | 261.20 | 27 |
| navigate | swe-agent | 0/3 | 0.0% | 127.70 | 161.10 | 179.20 | 25.75 | n/a |
| ttlcache | manvi-cli | 0/3 | 0.0% | 162.20 | 191.50 | 300.00 | 68.90 | 2 |
| ttlcache | claude | 0/3 | 0.0% | 365.30 | 388.60 | 412.30 | 23.50 | 0 |
| ttlcache | codex | 0/3 | 0.0% | 94.30 | 177.50 | 1200.00 | 552.85 | 19 |
| ttlcache | opencode | 0/3 | 0.0% | 127.90 | 140.60 | 470.00 | 171.05 | 1 |
| ttlcache | aider | 0/3 | 0.0% | 44.80 | 64.30 | 68.50 | 11.85 | 0 |
| ttlcache | pi | 0/3 | 0.0% | 77.10 | 80.50 | 168.10 | 45.50 | 3 |
| ttlcache | openhands | 0/3 | 0.0% | 145.40 | 360.40 | 734.00 | 294.30 | 10 |
| ttlcache | swe-agent | 0/3 | 0.0% | 96.50 | 207.60 | 312.60 | 108.05 | n/a |

## Interleaved Execution Order

- `binsearch` rep 0: manvi-cli -> claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent
- `classfix` rep 0: claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli
- `cryptic` rep 0: codex -> opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude
- `multifile` rep 0: opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex
- `navigate` rep 0: aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode
- `ttlcache` rep 0: pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider
- `binsearch` rep 1: openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider -> pi
- `classfix` rep 1: swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider -> pi -> openhands
- `cryptic` rep 1: manvi-cli -> claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent
- `multifile` rep 1: claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli
- `navigate` rep 1: codex -> opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude
- `ttlcache` rep 1: opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex
- `binsearch` rep 2: aider -> pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode
- `classfix` rep 2: pi -> openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider
- `cryptic` rep 2: openhands -> swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider -> pi
- `multifile` rep 2: swe-agent -> manvi-cli -> claude -> codex -> opencode -> aider -> pi -> openhands
- `navigate` rep 2: manvi-cli -> claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent
- `ttlcache` rep 2: claude -> codex -> opencode -> aider -> pi -> openhands -> swe-agent -> manvi-cli
