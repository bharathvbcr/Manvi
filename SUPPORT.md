# Getting support

MANVI is maintained by one person. This page says where each kind of question
goes so that it reaches somebody who can answer it.

| You want to… | Go to |
|---|---|
| Ask how something works, or how to set it up | [GitHub Discussions](https://github.com/bharathvbcr/Manvi/discussions) — Q&A |
| Float an idea that is not yet a scoped request | [GitHub Discussions](https://github.com/bharathvbcr/Manvi/discussions) — Ideas |
| Report a defect | [Bug report](https://github.com/bharathvbcr/Manvi/issues/new?template=bug_report.yml) |
| Propose a specific, scoped change | [Feature request](https://github.com/bharathvbcr/Manvi/issues/new?template=feature_request.yml) |
| Report a vulnerability | [Private vulnerability report](https://github.com/bharathvbcr/Manvi/security/advisories/new), as described in [SECURITY.md](SECURITY.md) |
| Report a Code of Conduct problem | [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) |
| Contribute a change | [CONTRIBUTING.md](CONTRIBUTING.md) |

## Before you ask

- Run `manvi doctor`. It prints the posture, which binary each DevCouncil
  component resolved to, and whether each one answered. Most "it does not work on
  my machine" reports are an installed component that is older than the contract
  the harness expects, and `doctor` is where that shows up.
- Search [existing issues](https://github.com/bharathvbcr/Manvi/issues?q=is%3Aissue)
  and discussions.
- The [documentation](docs/README.md) covers the CLI, configuration, the policy
  ladder and local models in detail.

## What to include in a bug report

`manvi --version`, your operating system, the model and provider you were using,
and the output of `manvi doctor`. If you are reporting a regression in a pinned
consumer (Waylode, Jarvis, or Vani), also include the consumer name, the last
known good MANVI tag or commit, whether it blocks a consumer release, and which
minor line(s) (`vX.Y`) need a backport. For a policy or gate question, the
decision payload from the run report and the session log are usually the
shortest path to an answer. Remove anything you would not want public before
pasting it.

## Expectations

There is no formal support contract or SLA; this is a personal project, and
replies are as fast as one maintainer can make them. Triage follows a clear
priority order:

1. **Security vulnerabilities** (reported privately via [SECURITY.md](SECURITY.md))
   are read first and backported to both supported minor lines (`N` and `N-1`).
2. **Consumer regressions and blockers** labelled `consumer-blocker` or
   `regression` on supported `N` and `N-1` minor lines are exempt from stale
   auto-closure ([`.github/workflows/stale.yml`](.github/workflows/stale.yml))
   and prioritized for `backport/vX.Y` patch releases.
3. **General defects and feature requests** are triaged on a best-effort basis.

Do not report vulnerabilities in a public issue or a discussion.
