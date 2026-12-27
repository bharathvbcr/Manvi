# Manvi before and after its local tool-surface default changed (2026-12-26)

**No change in passes: 1 of 18 before, 1 of 18 after.** Attempts inside the time limit were
mostly faster, but three hit the 20-minute limit, and none had before. Eighteen
attempts are too few to say whether the change caused that.

"Before" is Manvi's part of the
[eight-agent run](../published/20261226-local-granite-h-tiny-eight-agents/report.md)
(`71d7d71a`, every tool in every request). "After" is `5f8fb96e`, which starts with
the core tools and loads the rest on demand. No other product code differs. The six
tasks, seeds (7, 8, 9), model (granite-h-tiny), server and limits were the same.
This is not a new comparison with the other agents.

| | Before | After |
|---|---:|---:|
| Passed | 1 of 18 | 1 of 18 |
| First prompt, tokens | about 8,500 | about 3,800 |
| Median time of an attempt | 183 s | 128 s |
| Total time of all attempts | 4,177 s | 5,442 s |
| Stopped by the 20-minute limit | 0 | 3 |
| Stopped by the 30-request limit | 1 | 0 |

Of the 15 attempts that stayed inside the time limit in both runs, 13 were faster after the change (median
86 s).

Seconds per attempt, repeats in order, passes in bold:

| Task | Before | After |
|---|---|---|
| binsearch | 163, 548, 240 | 74, 135, 124 |
| classfix | 191, 161, **142** | 1200 (limit), **83**, 156 |
| cryptic | 150, 180, 186 | 143, 94, 131 |
| multifile | 221, 528, 306 | 1200 (limit), 123, 142 |
| navigate | 181, 176, 149 | 116, 1200 (limit), 228 |
| ttlcache | 162, 300, 192 | 87, 112, 93 |

## Limits

- **The three stopped attempts** each spent about 19 minutes on one model reply that did
  not end. In two of them the reply was made of repeated tool calls (49 and 83). Manvi
  allows a reply of up to 16,384 tokens, which takes this model about 20 minutes.
- The two runs were hours apart, not interleaved. Prompt reading speed was similar
  (median 74 tokens per second after, 70 across all agents before).
- One very small model on three CPU threads. A larger model may load more tools, and each
  load makes the server read the whole prompt again. That seems to have happened once
  here and took 84 s.

Raw rows: [runs.jsonl](results/runs.jsonl).
