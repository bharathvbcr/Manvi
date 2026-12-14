"""Stdlib-only external benchmark bridge for Manvi.

Drives headless `manvi run` inside official Terminal-Bench 2.0 or SWE-bench
Verified task containers, delegates final grading strictly to the suite's
official container verifier, and writes `bench/`-compatible episode and
`summary.json` artifacts with isolated external-suite protocol provenance.
"""
