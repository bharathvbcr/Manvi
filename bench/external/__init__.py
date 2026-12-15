"""External benchmark suite adapters for Manvi (stdlib-only)."""

from .manvi_tb_agent import (
    DEFAULT_SUITE_NAME,
    DEFAULT_SUITE_VERSION,
    MANVI_EXIT_CODES,
    ManviAgentResult,
    ManviTerminalBenchAgent,
    parse_manvi_ndjson,
    run_smoke_suite,
)

__all__ = [
    "DEFAULT_SUITE_NAME",
    "DEFAULT_SUITE_VERSION",
    "MANVI_EXIT_CODES",
    "ManviAgentResult",
    "ManviTerminalBenchAgent",
    "parse_manvi_ndjson",
    "run_smoke_suite",
]
