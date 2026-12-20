---
name: structured-debate
description: Run a multi-model structured debate across distinct read-only tiers or team members using devcouncil_invoke_subagent, with blind opening positions, anonymized rebuttals, and an independent judge verdict.
---

# Structured Debate Workflow

Use this skill when facing a high-stakes design tradeoff, complex diagnosis, or risky change that warrants independent disagreement across multiple models.

## Guardrails

- **Read-only participants only**: Every participant and the judge MUST run under a read-only role so the debate never mutates repository files. Use `type_name: "critic"` for multi-tier debate participants and the judge (its ceiling covers `basic`, `lite`, `heavy`, and `advisor`). `research` is capped at `lite` (`basic` or `lite` only) — never assign `research` to `heavy` or `advisor`.
- **Distinct models**: Choose 2 to 4 participants running on at least two distinct tiers (`basic`, `lite`, `heavy`, `advisor`) or distinct operator team members from the roster (ensuring the chosen role's ceiling covers each team member's tier). Debating copies of the same model does not provide independent review.
- **Anonymized labels**: Label participants `A`, `B`, `C`, `D` when sharing positions across rounds and with the judge. Never reveal which model, provider, or tier produced which answer so participants and the judge defer only to evidence.
- **Bounded rounds and context**: Run 1 to 3 rounds (default 2) and keep each carried answer concise (under ~8,000 characters) so no single participant crowds out the others.

## Protocol

### Step 1: Frame the Question
Prepare a self-contained `question` and optional `context` block (relevant file paths, constraints, or diff summary) that every participant and the judge will receive.

### Step 2: Round 1 — Blind Opening Positions
Dispatch 2 to 4 read-only sub-agents concurrently with `devcouncil_invoke_subagent`, assigning each participant a distinct tier or team member in `model` and a letter label (`A`, `B`, ...):

- `type_name`: `"critic"` (required for multi-tier debates across `heavy` or `advisor`; `research` is capped at `lite` and may only be used for `basic` or `lite` participants)
- `role`: `"debate-participant-A"`, `"debate-participant-B"`, etc.
- `model`: distinct tier or team member whose tier fits the role's ceiling (e.g., `"lite"`, `"heavy"`, `"advisor"`)
- `prompt`:
  > You are participant {LABEL} in a structured debate between independent models (round 1 of {ROUNDS}). Decide on the evidence: read the code or run read-only checks with your tools where it matters, and say what you checked. Do not defer to other participants; defer only to evidence.
  >
  > Question: {QUESTION}
  > Context: {CONTEXT}
  >
  > End your reply with exactly one line of the form:
  > POSITION: <your answer in one or two sentences>

If a participant fails or returns an empty answer, drop it from subsequent rounds. If fewer than 2 participants produce answers, stop the debate and report that no decision was reached.

### Step 3: Rounds 2..N — Anonymized Rebuttals
For each remaining round, dispatch the surviving participants concurrently via `devcouncil_invoke_subagent`. Give each participant:
- The original `question` and `context`.
- The other surviving participants' latest answers labeled only as `--- participant X ---`.
- Their own previous answer labeled `--- your previous answer ---`.
- Instructions to rebut what they disagree with and why, concede what they got wrong, and end with `POSITION: <current answer>`.

### Step 4: Independent Judge Verdict
Dispatch a single read-only judge via `devcouncil_invoke_subagent` (default `model: "advisor"` or a distinct team member, `type_name: "critic"`, `role: "debate-judge"`):
- Provide the `question`, `context`, and every surviving participant's final answer labeled only by letter (`A`, `B`, ...).
- Instruct the judge to weigh cited evidence (verifying claims with read-only tools where checkable), not confidence, length, or majority vote.
- Require the judge to end with:
  ```text
  DECISION: <the answer you decide on, in one or two sentences>
  CONFIDENCE: <low, medium or high>
  DISSENT: <the strongest objection still standing, or none>
  ```

If the judge omits `DECISION:`, treat the debate as undecided and inspect the round transcripts directly rather than assuming agreement.
