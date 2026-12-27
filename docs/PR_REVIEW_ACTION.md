# Pull Request Review in GitHub Actions

`action.yml` at the root of this repository runs `manvi review` on a pull
request. This page says how to run it without paying for a model, what each kind
of review is worth, and what does not work yet.

## What works today

**There is no release to install this from yet.** The action downloads two
release assets when `binary-dir` is not set, and neither exists:

- No Manvi release has the review. The newest, v0.0.5, has neither
  `manvi review` nor `action.yml`, so `uses: bharathvbcr/Manvi@v0.0.5` fails.
- DevCouncil v0.2.3, the action's default, publishes DevMap archives only. The
  action needs a bundle holding `devmap`, `dcverify` and `dcredact`.

Until both projects have released those, build the tools from source and pass
the directory as `binary-dir`. The [workflow below](#a-workflow-with-no-key)
does that.

## Three ways to review

| | What reads the change | What it needs | What leaves the runner |
|---|---|---|---|
| **Deterministic** | No model | Nothing: no key, no secret, no consent | Nothing |
| **Local model** | Reviewer personas, on a model you serve inside the job | A model server on `localhost` | Nothing |
| **Keyed model** | Reviewer personas, on a hosted model | Your key or cloud credentials, and `allow-egress` | The redacted diff, code context and tool results |

The result says which one ran, in `review_kind`: `deterministic`, `lappi_triage`
(only a local triage model read it) or `agent`. The summary's first line says it
too, for a review with no model and for one by a local model. When no reviewer
persona read the change, the signed attestation carries the kind as well. A
review whose reviewers all failed, because the model server was down for
instance, is not an `agent` one, and its first line says that none finished.

### Deterministic

This is what runs when you set neither `allow-egress` nor a local provider. The
action prints a notice saying so.

It runs DevCouncil's gate (stubs and other rigor checks, sensitive paths,
dependency changes), DevMap's impact analysis, and coverage of the changed lines
when you pass a `coverage` profile. The gate's findings are listed in the
summary and, where the diff has the line, posted on it. The summary calls them
the checks Manvi ran itself. If the pull request also has DevCouncil's own gate,
that one may run more checks and decides on its own.

It never answers `no_concerns_found`. Nothing read the change for mistakes a
check cannot see, so the best it says is `needs_review`, and that fails the job
by default. Set `fail-on: changes_required` to pass the job with a warning
instead. The `verdict` output still says `needs_review`. A blocking finding and
an error fail the job either way. A reviewer that failed and a gate that could
not run are errors, although the verdict for them is `needs_review` too.

### Local model

Start a server that speaks the OpenAI API in an earlier step of the same job,
then:

```yaml
env:
  MANVI_LLM_LOCAL_BASE_URL: http://127.0.0.1:8000/v1
  MANVI_MODEL: <the name your server gives the model>
with:
  review-provider: local
```

The address has to be on loopback (`localhost`, `127.0.0.0/8` or `::1`). Any
other address is refused. No consent is needed, because nothing leaves the
machine. [Running against local LLMs](LOCAL_LLMS.md) covers the server settings,
including the context window. The action starts no model server, and a hosted
runner has no GPU, so expect to use a small model or your own runner.

How good the review is depends on the model. The gate's floor does not: no
model's answer can lift a finding the gate made.

### Keyed model

```yaml
env:
  ANTHROPIC_API_KEY: ${{ secrets.ANTHROPIC_API_KEY }}
with:
  review-provider: anthropic
  allow-egress: anthropic_api
```

For Amazon Bedrock use `review-provider: bedrock`, `allow-egress: aws_bedrock`
and AWS credentials. The action itself is free, and the provider bills you.
`max-spend-usd` bounds each run.

GitHub does not give secrets to a pull request from a fork, so a keyed review of
one fails for want of a key. Give consent only for your own branches and forks
get the deterministic review:

```yaml
  allow-egress: ${{ github.event.pull_request.head.repo.full_name == github.repository && 'anthropic_api' || '' }}
```

## A workflow with no key

GitHub does not charge public repositories for its standard hosted runners.

```yaml
name: review
on: pull_request
permissions:
  contents: read
  pull-requests: write # posts the review on pull requests from this repository
jobs:
  review:
    runs-on: ubuntu-latest
    steps:
      # The change: the pull request's own head, with its history, because the
      # review reads from the merge base.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          ref: ${{ github.event.pull_request.head.sha }}
          fetch-depth: 0
          path: pr
          persist-credentials: false

      # The tools, until there is a release to download. Use one Manvi commit in
      # both places, and the DevCouncil commit that manvi/go.mod names at it.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { repository: bharathvbcr/Manvi, ref: <manvi-commit>, path: tools/manvi, persist-credentials: false }
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with: { repository: bharathvbcr/DevCouncil, ref: <devcouncil-commit>, path: tools/devcouncil, persist-credentials: false }
      - uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5 # v7.1.0
        with: { go-version-file: tools/manvi/manvi/go.mod, cache: false }
      - run: |
          mkdir -p "$RUNNER_TEMP/review-bin"
          (cd tools/manvi/manvi && CGO_ENABLED=0 go build -o "$RUNNER_TEMP/review-bin/manvi" ./cmd/manvi)
          cd tools/devcouncil/rust
          cargo build --release --locked -p devmap-cli -p dc-verify -p dc-redact-cli -p dc-grep
          cp target/release/{devmap,dcverify,dcredact,dcgrep} "$RUNNER_TEMP/review-bin/"

      - uses: bharathvbcr/Manvi@<manvi-commit>
        with:
          repo: ${{ github.workspace }}/pr
          binary-dir: ${{ runner.temp }}/review-bin
          fail-on: changes_required
```

The build takes most of the job's time. Cache `review-bin` by the two commits if
that matters to you. Keep the binaries outside the workspace: the action refuses
any that a pull request could have written.

Use the `pull_request` event. Do not run this on `pull_request_target` with the
pull request checked out: that event gives a stranger's code your secrets and a
token that can write.

## What a fork's pull request gets

The same review, but nothing is posted, because a fork's token cannot write.
Read it in the job summary, which carries the redacted summary for every pull
request.

## Reading only what changed since the last review

Each push is reviewed from scratch unless you hand the action the last one. Pass
`prior-review` a saved copy of the `review-json` output, and files that review
read in full and that have not changed since are left to it. Every other file is
shown whole, from the merge base. The findings it left open are carried into the
new review with a note saying which one made them, and count towards the verdict
as before. They are listed in the summary and not commented on twice.

It rests on signatures, so it needs a signing key that only your job can read. In
[a file](CLI_AND_CONFIGURATION.md#other-environment-variables-the-process-reads) outside the checkout, named by
`MANVI_PR_REVIEW_SIGNING_KEY_FILE`, with the same key on every run:

```yaml
      - uses: actions/cache/restore@<commit>
        with:
          path: ${{ runner.temp }}/prior
          key: review-${{ github.event.pull_request.number }}-${{ github.run_id }}-${{ github.run_attempt }}
          restore-keys: review-${{ github.event.pull_request.number }}-
      - id: review
        uses: bharathvbcr/Manvi@<manvi-commit>
        env:
          MANVI_PR_REVIEW_SIGNING_KEY_FILE: ${{ runner.temp }}/review-key.json # written by an earlier step, mode 0600
        with:
          prior-review: ${{ runner.temp }}/prior/review.json
      - if: always() && steps.review.outputs.review-json != ''
        run: mkdir -p "$RUNNER_TEMP/prior" && cp "$REVIEW_JSON" "$RUNNER_TEMP/prior/review.json"
        env:
          REVIEW_JSON: ${{ steps.review.outputs.review-json }}
      - if: always() && steps.review.outputs.review-json != ''
        uses: actions/cache/save@<commit>
        with:
          path: ${{ runner.temp }}/prior
          key: review-${{ github.event.pull_request.number }}-${{ github.run_id }}-${{ github.run_attempt }}
```

Keep the run and the attempt in the key. A saved cache entry is never replaced,
so a key made of the commit alone would lose the result of a second review of
that commit, and a finding only that one made. `restore-keys` then restores the
newest.

Do not save it inside `manvi-review-artifacts`, which the action empties when it
starts.

**When it is not used.** Nothing is left to the earlier review, and
`review_chain.fallback_reason` and the summary say why, when:

- the file is missing, over 2 MiB or inside the checkout, or its signatures do
  not check out against this job's own key;
- it is for another pull request or merge base, or for the same commit;
- it was not redacted by `dcredact`, a reviewer did not finish, part of the
  change was not shown, or findings were held back;
- the rubric, the learnings, the reviewers or their models have changed;
- a file has changed since and the pull request no longer names it: it was put
  back as the base has it, added and removed again, or renamed;
- a blocker or major finding it made in a changed file can no longer be found by
  the line it quotes. It is not taken for fixed;
- five reviews in a row already rest on one another.

When only a triage model or no model read the change, the review is not a full one
either. It says that one is still to come and asks for a person, because what the
earlier review left open is not in its record. That goes for a first run as well,
when there is no file yet. So if you run a triage server and most of your pull
requests end at its pass, leave `prior-review` out.

A chained review can answer `no_concerns_found`, but only when reviewers ran and
DevMap placed every changed line. Otherwise it asks for a person, and the next
review is a full one. Anything else that made the earlier review ask for a person
still does.

**What it cannot see.**

- Only code is compared. If the title or description has changed since, unread
  files are not looked at again in its light.
- A file that is not read again is checked against the change only through the
  calls DevMap knows of.
- An older signed review of the same pull request is as valid as the newest.
  Everything changed since is still read, but a finding made in between, in a
  file that has not changed, would be missing. Always pass the newest.
- A fork's pull request gets no secrets, so it has no key and always gets a full
  review. The hosted review worker does not use earlier reviews.

## Settings worth knowing

| Input | Default | Meaning |
|---|---|---|
| `lappi-mode` | empty | `enforce`, or `local-only` when there is neither consent nor a local provider. Asking for `enforce` with neither is an error whenever a reviewer is needed. The action starts no Lappi server. |
| `refresh-devmap-index` | `true` | Builds DevMap's index when the checkout has none, for up to a minute, and writes it to `.devmap` there. A repository that takes longer gets no impact analysis. The gate then reports an error, which fails the job under either `fail-on`. |
| `fail-on` | `needs_review` | `changes_required` lets `needs_review` pass with a warning, when the review finished. |
| `prior-review` | empty | The last review's `review-json`, to [read only what changed since](#reading-only-what-changed-since-the-last-review). |
| `coverage` | empty | A coverage profile. Without one, coverage of the changed lines is reported as not run. |

Files the base branch's `.gitattributes` marks `linguist-generated` or
`linguist-vendored` are shown to reviewers after everything else, within 32 KiB
together. What does not fit is reported as not read, and the review then asks for
a person. The gate checks them like any other file.
