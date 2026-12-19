"""Cell assembly guards.

A cell is (model, config) and may draw rows from more than one results
directory -- that is how extra seeds get added to an already-run cell. The
merge is only sound when the sources agree on protocol and config, cover
disjoint repeat indices, and score the same task set.

Merging silently is how a protocol change becomes a headline. compare.py
merged any two directories sharing a (model, config) key, so a grid and a
re-run under a different turn ceiling landed in one cell, and two rows for
the same repeat index were averaged inside that repeat's bucket. Every merge
here is either checked or refused.
"""
import hashlib
import json
import os

# The one copy of the protocol contract lives beside the Go runner that embeds
# it (manvi/cmd/manvibench/protocol_schema.json); Python reads that file, so
# there is no second copy to drift from it.
_SCHEMA_PATH = os.path.join(
    os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__)))),
    "manvi", "cmd", "manvibench", "protocol_schema.json",
)


def _load_protocol_schema():
    with open(_SCHEMA_PATH, encoding="utf-8") as fh:
        data = json.load(fh)
    version = data["protocol_schema_version"]
    if not isinstance(version, int) or isinstance(version, bool) or version < 1:
        raise ValueError(f"invalid protocol_schema_version in {_SCHEMA_PATH}: {version!r}")
    protocol_keys = tuple(data["protocol_keys"])
    provenance_keys = tuple(data["provenance_keys"])
    return version, protocol_keys, provenance_keys


# Fields that change what the model does, or whether an episode survives its
# wall clock. Two sources disagreeing on any of them are not the same
# experiment. share_gpu is included: a contended GPU moves wall time, and a
# wall timeout scores fail.
# env_* identify the machine actually serving the model: a Metal run and a CUDA
# run are not the same experiment, and an absent value is treated as drift
# rather than as agreement.
# env_api_provider / env_api_endpoint identify the serving side of an API arm,
# the way env_gpu / env_ollama_version identify it for a local one. env_client_node
# is deliberately absent: on an API arm the box that ran the loop is provenance,
# not protocol, and making it a key would refuse to pool two identical remote
# cells that happened to be launched from different laptops. Both PROTOCOL_KEYS
# and PROVENANCE_KEYS are loaded from manvi/cmd/manvibench/protocol_schema.json so mh.pool,
# mh.runtime, and manvibench share a single contract.
PROTOCOL_SCHEMA_VERSION, PROTOCOL_KEYS, PROVENANCE_KEYS = _load_protocol_schema()

# Protocol keys that are booleans whose absence on a legacy (unversioned) stamp
# means False: strict_tool_decoding predates nothing that set it, and
# provider_credentials_forwarded (manvibench --forward-provider-credentials)
# was never on before the key existed. A versioned stamp must carry a real bool.
BOOL_PROTOCOL_KEYS = ("strict_tool_decoding", "provider_credentials_forwarded")

# Protocol keys introduced in protocol_schema_version 4 to guard against
# narrowed task sets or shrunk repeat counts.
V4_PROTOCOL_KEYS = ("task_set_digest", "repeat_count")


def task_set_digest(task_ids):
    """Canonical SHA-256 hex digest of sorted, unique, non-empty task IDs.

    Joined by ``"\\n"`` and UTF-8 encoded. Matches the Go runner's
    ``TaskSetDigest`` in ``protocol.go`` byte-for-byte.
    Returns ``None`` when ``task_ids`` contains no non-empty entries.
    """
    uniq = sorted({
        str(t).strip()
        for t in (task_ids or [])
        if t is not None and str(t).strip()
    })
    if not uniq:
        return None
    return hashlib.sha256("\n".join(uniq).encode("utf-8")).hexdigest()

# The ablation flags themselves, mirroring harness.Config.FLAGS. A config name
# is a label; these are what it is supposed to mean. Runtime settings that also
# ride in the config dict (max_steps, wall_s) are protocol, checked above, and
# are deliberately not duplicated here.
CONFIG_FLAGS = ("envboot", "nativetools", "outcap", "checklist",
                "verifygate", "loopbreak", "groundfs",
                "devmap_mode", "devmap_sha256")


def _rep_order(rep):
    """Sort key for a repeat index that may be malformed.

    A malformed index ("1" beside 1) must reach the refusal `malformed_reps`
    raises, not crash a sort before it with a TypeError. Integers keep their
    numeric order; anything else sorts after them by its text.
    """
    if isinstance(rep, int) and not isinstance(rep, bool):
        return (0, rep, "")
    return (1, 0, str(rep))


def reps_of(rows):
    """Repeat indices present in these rows."""
    return sorted({r.get("rep", 0) for r in (rows or [])}, key=_rep_order)


def tasks_of(rows):
    """Task names present in these rows."""
    return sorted({r.get("task") for r in (rows or []) if r.get("task")})


def _is_versioned_stamp(stamp):
    """True when a protocol stamp declares a protocol_schema_version."""
    return isinstance(stamp, dict) and stamp.get("protocol_schema_version") is not None


def _requires_local_attestation(proto):
    """True when proto is a local-provider stamp that must attest local_runtime
    and local_server_version (not a hosted/API stamp, not an external suite
    import without a local runtime, and not a legacy Ollama archive carrying
    env_ollama_version)."""
    if not isinstance(proto, dict):
        return False
    if proto.get("env_api_provider"):
        return False
    rt = str(proto.get("local_runtime") or "").strip().lower()
    if rt and rt != "ollama":
        return True
    if proto.get("external_suite") and not rt:
        return False
    return not bool(str(proto.get("env_ollama_version") or "").strip())


def protocol_drift(a, b):
    """Protocol keys on which two sources disagree.

    A key present in one block and absent from the other counts as drift:
    an unrecorded setting is not evidence of a matching one.

    Versioned stamps (carrying ``protocol_schema_version``) fail closed if any
    required key in ``PROTOCOL_KEYS`` is omitted (or if ``strict_tool_decoding``
    is not a bool). Legacy unversioned archives retain the
    ``bool(va) != bool(vb)`` fallback for ``strict_tool_decoding`` so historical
    cells compare cleanly against ``strict_tool_decoding = False``.
    """
    if not a or not b:
        # An absent block is not evidence of a matching one. Two sources that
        # both predate protocol recording are the case this module exists for:
        # the Metal and CUDA archives are indistinguishable without it.
        return list(PROTOCOL_KEYS)
    a_ver = _is_versioned_stamp(a)
    b_ver = _is_versioned_stamp(b)
    diff = []
    for k in PROTOCOL_KEYS:
        if (a_ver and k not in a) or (b_ver and k not in b):
            diff.append(k)
            continue
        va, vb = a.get(k), b.get(k)
        if k in BOOL_PROTOCOL_KEYS:
            if (a_ver and not isinstance(va, bool)) or (b_ver and not isinstance(vb, bool)):
                diff.append(k)
            elif bool(va) != bool(vb):
                diff.append(k)
        elif k in ("local_runtime", "local_server_version"):
            # "unversioned" is a distinct protocol value and never pools with a
            # concrete version string (handled by va != vb). For local runs
            # without legacy Ollama env_ollama_version, two null/empty values
            # are also drift because an unrecorded runtime or server version
            # cannot certify two runs matched. Historical Ollama cells with
            # env_ollama_version and hosted API cells remain poolable.
            if va != vb:
                diff.append(k)
            elif not str(va or "").strip() and (
                _requires_local_attestation(a) or _requires_local_attestation(b)
            ):
                diff.append(k)
        elif va != vb:
            diff.append(k)
    return diff


def validate_protocol_stamp(stamp, *, require_versioned=True):
    """Validate a protocol stamp against the shared protocol_schema.json contract.

    Rejects non-dict stamps, versioned stamps with an invalid schema version,
    missing required ``PROTOCOL_KEYS``, non-boolean ``BOOL_PROTOCOL_KEYS``, or
    any stamp that fails self-consistency (``protocol_drift(stamp, stamp) == []``).

    When ``require_versioned=False``, legacy unversioned stamps (lacking
    ``protocol_schema_version``) are permitted for backward compatibility.
    """
    if not isinstance(stamp, dict):
        raise ValueError(f"protocol stamp must be a dict, got {type(stamp).__name__}")
    ver = stamp.get("protocol_schema_version")
    if ver is None:
        if require_versioned:
            raise ValueError("protocol stamp missing required key 'protocol_schema_version'")
        return stamp
    if isinstance(ver, bool) or not isinstance(ver, int) or ver < 1:
        raise ValueError(f"protocol_schema_version must be a positive int, got {ver!r}")
    missing = [k for k in PROTOCOL_KEYS if k not in stamp]
    if missing:
        raise ValueError(
            f"versioned protocol stamp missing required key(s): {', '.join(missing)}"
        )
    bad_bools = [k for k in BOOL_PROTOCOL_KEYS if not isinstance(stamp.get(k), bool)]
    if bad_bools:
        detail = ", ".join(f"{k}={stamp.get(k)!r}" for k in bad_bools)
        raise ValueError(
            f"versioned protocol stamp requires bool for BOOL_PROTOCOL_KEYS: {detail}"
        )
    digest = stamp.get("task_set_digest")
    if digest is not None and (not isinstance(digest, str) or not digest.strip()):
        raise ValueError(
            f"versioned protocol stamp requires non-empty str or None for task_set_digest, got {digest!r}"
        )
    rep_count = stamp.get("repeat_count")
    if rep_count is not None and (
        isinstance(rep_count, bool) or not isinstance(rep_count, int) or rep_count < 1
    ):
        raise ValueError(
            f"versioned protocol stamp requires positive int or None for repeat_count, got {rep_count!r}"
        )
    self_drift = protocol_drift(stamp, stamp)
    if self_drift:
        raise ValueError(
            f"protocol stamp fails self-drift check on: {', '.join(self_drift)}"
        )
    return stamp


def build_protocol_stamp(fields=None, *, task_ids=None, repeat_count=None, validate=True, **overrides):
    """Construct a versioned protocol stamp from the shared schema contract.

    Initializes every key in ``PROTOCOL_KEYS`` to ``None``, sets
    ``protocol_schema_version`` to ``PROTOCOL_SCHEMA_VERSION``, and applies
    explicit ``False`` defaults for every key in ``BOOL_PROTOCOL_KEYS`` before
    merging ``fields`` and ``overrides``. When ``task_ids`` is given and
    ``task_set_digest`` is not overridden, stamps ``task_set_digest(task_ids)``.
    When ``repeat_count`` is given and not overridden, stamps ``repeat_count``.
    When ``validate=True`` (default), verifies
    ``validate_protocol_stamp(stamp, require_versioned=True)``.
    """
    stamp = {k: None for k in PROTOCOL_KEYS}
    stamp["protocol_schema_version"] = PROTOCOL_SCHEMA_VERSION
    for k in BOOL_PROTOCOL_KEYS:
        stamp[k] = False
    if task_ids is not None:
        stamp["task_set_digest"] = task_set_digest(task_ids)
    if repeat_count is not None:
        stamp["repeat_count"] = repeat_count
    if fields:
        stamp.update(fields)
    if overrides:
        stamp.update(overrides)
    if validate:
        validate_protocol_stamp(stamp, require_versioned=True)
    return stamp


def config_drift(a, b):
    """Ablation flags on which two configs sharing a name disagree."""
    a, b = a or {}, b or {}
    return [k for k in CONFIG_FLAGS if a.get(k) != b.get(k)]


def rep_denominators(rows):
    """rep -> number of episodes recorded in that repeat.

    A per-repeat pass rate is passed/n. Repeats with different n are not
    exchangeable samples, and a repeat holding one episode contributes a
    rate of 0.0 or 1.0 with the same weight as a repeat holding eight --
    which is why `mh.stats.bootstrap_ci` takes these as weights.

    This counts every recorded row, because it exists to describe what a
    directory holds. The denominator a *rate* is computed over is
    `mh.stats.denominators_of(mh.stats.pass_counts_by_repeat(rows))`, which
    additionally drops starved 0-token timeouts. The two answer different
    questions and will legitimately disagree on a cell with starved rows; do
    not collapse them.
    """
    out = {}
    for r in (rows or []):
        rep = r.get("rep", 0)
        out[rep] = out.get(rep, 0) + 1
    return dict(sorted(out.items(), key=lambda kv: _rep_order(kv[0])))


def ragged_reps(rows):
    """Repeats whose episode count differs from the cell's most common one."""
    dens = rep_denominators(rows)
    if len(set(dens.values())) <= 1:
        return []
    counts = {}
    for n in dens.values():
        counts[n] = counts.get(n, 0) + 1
    # Most common denominator wins; on a tie the larger one is canonical, so a
    # short repeat is flagged rather than a full one.
    modal = max(counts, key=lambda n: (counts[n], n))
    return [rep for rep, n in dens.items() if n != modal]


def arm_drift(protocol_a, protocol_b):
    """Protocol keys on which two ARMS (different models) disagree.

    Distinct in purpose from `protocol_drift`, which asks whether two sources
    are the same cell and refuses them if not. Two arms are *supposed* to be
    different models, and they may legitimately be served under different
    protocols -- a hosted 120B at num_ctx 65536 against a local 27B at 32768.

    The interaction statistic is a difference of within-model deltas, and each
    delta is seed-paired inside one arm under one protocol, so a protocol
    difference BETWEEN arms does not invalidate it. Pass rates across those
    same arms are not comparable at all. Nothing said either of those things
    out loud, so this returns the keys that differ and the caller prints them:
    an interaction across two protocols is a valid statistic with a caveat, and
    the caveat has to travel with it.
    """
    return protocol_drift(protocol_a, protocol_b)


def arms_drift(protocol_by_model):
    """Every pair of ARMS that disagree on protocol, and on what.

    `arm_drift` answers the question for one pair. That was enough while a tag
    held two arms, and silently stopped being enough at three: the caller
    picked the two *interaction* arms -- the lowest and highest full-harness
    mean -- and compared only those. With a hosted arm sitting between two
    local ones, the comparison ran between the two locals, found them
    identical, and printed nothing, while the pass-rate table above it listed
    all three arms with no caveat at all. A check that cannot see the arm it
    exists to flag reports the same result as a check that ran and passed.

    Returns a sorted list of (model_a, model_b, [keys]) for every differing
    pair, so the caller can name which arms diverge rather than assert that
    some do. Arms with no recorded protocol are skipped rather than treated as
    agreeing with everything.
    """
    models = sorted(m for m, p in (protocol_by_model or {}).items() if p)
    out = []
    for i in range(len(models)):
        for j in range(i + 1, len(models)):
            a, b = models[i], models[j]
            keys = arm_drift(protocol_by_model[a], protocol_by_model[b])
            if keys:
                out.append((a, b, keys))
    return out


def pooled_drift(sources):
    """Protocol keys that actually disagree somewhere in this pool.

    Reported so a waiver names what was waived: a clean pool must never carry
    the same drift stamp as one that needed the override.
    """
    keys = set()
    for i in range(len(sources)):
        for j in range(i + 1, len(sources)):
            keys.update(protocol_drift(sources[i].get("protocol"),
                                       sources[j].get("protocol")))
    return sorted(keys)


def duplicate_episodes(rows):
    """(task, rep) pairs recorded more than once.

    Two rows for one repeat are averaged inside that repeat's bucket -- the
    same corruption as merging two directories that share a repeat, except it
    fits in a single directory where no cross-source guard can see it.
    """
    seen = {}
    for r in (rows or []):
        key = (r.get("task"), r.get("rep", 0))
        seen[key] = seen.get(key, 0) + 1
    return sorted((k for k, n in seen.items() if n > 1),
                  key=lambda t: (str(t[0]), str(t[1])))


def malformed_reps(rows):
    """Rows whose repeat index is absent or not an integer.

    `rep` defaults to 0 everywhere it is read, so a row without one is silently
    asserted to belong to repeat 0, and a string "0" is a different repeat from
    the integer 0 for every set operation in this module.
    """
    bad = []
    for r in (rows or []):
        if "rep" not in r:
            bad.append((r.get("task"), "missing"))
        elif not isinstance(r["rep"], int) or isinstance(r["rep"], bool):
            bad.append((r.get("task"), repr(r["rep"])))
    return bad


def source_conflicts(source):
    """Reasons ONE directory is not internally sound."""
    out = []
    rows = source.get("rows")
    dup = duplicate_episodes(rows)
    if dup:
        shown = ", ".join(f"{t}.rep{r}" for t, r in dup[:5])
        out.append(f"{source['dir']}: {len(dup)} (task, rep) pair(s) recorded "
                   f"more than once: {shown}"
                   f"{' ...' if len(dup) > 5 else ''}")
    bad = malformed_reps(rows)
    if bad:
        shown = ", ".join(f"{t}:{v}" for t, v in bad[:5])
        out.append(f"{source['dir']}: {len(bad)} row(s) with an unusable "
                   f"repeat index ({shown}"
                   f"{' ...' if len(bad) > 5 else ''})")
    return out


def merge_conflicts(sources, allow_drift=False):
    """Reasons these sources must not become one cell. [] means safe.

    `sources` is [{"dir", "protocol", "config", "rows"}]. A single source is
    always safe -- there is nothing to merge.
    """
    out = []
    for src in sources:
        out.extend(source_conflicts(src))
    if len(sources) < 2:
        return out
    # Every pair, not each against the first: a fault between the second and
    # third source is just as disqualifying, and comparing only to a head
    # would let it through.
    for i in range(len(sources)):
        for j in range(i + 1, len(sources)):
            head, other = sources[i], sources[j]
            pair = f"{head['dir']} + {other['dir']}"

            differing = config_drift(head.get("config"), other.get("config"))
            if differing:
                out.append(f"{pair}: same config name, different ablation flags "
                           f"({', '.join(differing)})")

            drift = protocol_drift(head.get("protocol"), other.get("protocol"))
            if drift and not allow_drift:
                detail = ", ".join(
                    f"{k}={(head.get('protocol') or {}).get(k)!r}"
                    f"/{(other.get('protocol') or {}).get(k)!r}" for k in drift)
                out.append(f"{pair}: protocol drift on {detail}")

            overlap = sorted(set(reps_of(head["rows"])) & set(reps_of(other["rows"])),
                             key=_rep_order)
            if overlap:
                out.append(f"{pair}: both hold rep(s) {overlap}; merging would "
                           f"average two protocols inside one repeat")

            ht, ot = tasks_of(head["rows"]), tasks_of(other["rows"])
            if ht != ot:
                missing = sorted(set(ht) ^ set(ot))
                out.append(f"{pair}: task sets differ ({', '.join(missing)}); "
                           f"per-repeat rates would use different denominators")
    return out


def seed_reuse(cells):
    """A seed used for two different repeat indices of the same model.

    Repeat disjointness makes an extension look sound, but if the extension
    re-used the frozen cell's seeds it added no information: n doubles and the
    interval narrows on duplicated samples.
    """
    seen = {}
    for (model, cfg), rows in cells.items():
        for r in (rows or []):
            seed = r.get("seed")
            if seed is None:
                continue
            seen.setdefault((model, cfg, seed), set()).add(r.get("rep", 0))
    out = []
    for (model, cfg, seed), reps in sorted(
            seen.items(), key=lambda kv: (str(kv[0][0]), str(kv[0][1]), str(kv[0][2]))):
        if len(reps) > 1:
            out.append(f"{model} [{cfg}]: seed {seed} used for repeats "
                       f"{sorted(reps)} -- those repeats are the same sample")
    return out


def unseeded_cells(cells):
    """Cells holding rows with no seed recorded.

    seed_conflicts and seed_reuse can say nothing about these. Reporting the
    gap is the point: a check that could not run must not read as one that ran
    and passed.
    """
    out = []
    for (model, cfg), rows in sorted(cells.items(), key=lambda kv: (str(kv[0][0]), str(kv[0][1]))):
        n = sum(1 for r in (rows or []) if r.get("seed") is None)
        if n:
            out.append(f"{model} [{cfg}]: {n} row(s) with no seed recorded; "
                       f"seed pairing is unverifiable for this cell")
    return out


def _tasks_by_rep(rows):
    """rep -> sorted task names recorded in that repeat."""
    out = {}
    for r in (rows or []):
        if r.get("task"):
            out.setdefault(r.get("rep", 0), set()).add(r.get("task"))
    return {rep: sorted(ts) for rep, ts in out.items()}


def contrast_conflicts(cells, reference_config="full"):
    """Reasons a model's configs cannot form a valid paired contrast.

    A delta pairs `reference_config` (default `full`) against each comparator
    repeat by repeat. If the two arms scored different tasks, the per-repeat
    rates have different denominators and their difference is not a valid
    paired measurement.

    Checked per cell AND per shared repeat. The cell-level check alone passed
    a reference repeat that scored {a, b} against a comparator repeat that
    scored {a, b, c, d}: both cells hold all four tasks somewhere, and the
    delta for that repeat compared two different samples. A repeat held by one
    arm only is not a conflict here -- it never enters the pairing
    (`aligned_deltas` pairs on the intersection) and `ragged_reps` reports it.
    A per-repeat conflict is only reported when the cell-level sets agree, so
    one fault is one message.
    """
    by_model = {}
    for (model, cfg), rows in cells.items():
        by_model.setdefault(model, {})[cfg] = rows
    out = []
    for model, cfgs in sorted(by_model.items(), key=lambda kv: str(kv[0])):
        if reference_config not in cfgs:
            continue
        ref = tasks_of(cfgs[reference_config])
        ref_by_rep = _tasks_by_rep(cfgs[reference_config])
        for cfg, rows in sorted(cfgs.items()):
            if cfg == reference_config:
                continue
            ts = tasks_of(rows)
            if ts != ref:
                diff = sorted(set(ref) ^ set(ts))
                out.append(f"{model}: `{reference_config}` and `{cfg}` scored different tasks "
                           f"({', '.join(diff)}); their paired delta is not a "
                           f"measurement of the flag")
                continue
            by_rep = _tasks_by_rep(rows)
            shared = sorted(set(ref_by_rep) & set(by_rep), key=_rep_order)
            for rep in shared:
                if ref_by_rep[rep] != by_rep[rep]:
                    diff = sorted(set(ref_by_rep[rep]) ^ set(by_rep[rep]))
                    out.append(f"{model}: `{reference_config}` and `{cfg}` scored different "
                               f"tasks in rep {rep} ({', '.join(diff)}); that "
                               f"repeat's paired delta compares two different "
                               f"samples")
    return out


def contrast_drift(cell_protocols, reference_config="full"):
    """Protocol drift BETWEEN a model's configs, as (label, keys) pairs.

    Reported rather than refused: the frozen grid is itself asymmetric here
    (`full` ran sole-tenant, `no-outcap` shared the GPU), so refusing would
    make the published result irreproducible. Naming it keeps the asymmetry
    visible instead of implied-absent.
    """
    by_model = {}
    for (model, cfg), proto in cell_protocols.items():
        by_model.setdefault(model, {})[cfg] = proto
    out = []
    for model, cfgs in sorted(by_model.items(), key=lambda kv: str(kv[0])):
        ref = cfgs.get(reference_config)
        if ref is None:
            continue
        for cfg, proto in sorted(cfgs.items()):
            if cfg == reference_config:
                continue
            drift = protocol_drift(ref, proto)
            if drift:
                out.append((f"{model}: {reference_config} vs {cfg}", drift))
    return out


def seed_conflicts(cells):
    """Repeat indices that mean different seeds across a model's configs.

    Deltas are paired by repeat index. If rep 5 is seed 5 in `full` and seed
    105 in the ablation, the pairing compares different samples and the
    paired difference is meaningless.

    `cells` is {(model, config): rows}.
    """
    seen = {}
    for (model, cfg), rows in cells.items():
        for r in (rows or []):
            if "seed" not in r:
                continue
            key = (model, r.get("rep", 0))
            seen.setdefault(key, {}).setdefault(r["seed"], set()).add(cfg)
    out = []
    for (model, rep), by_seed in sorted(
            seen.items(), key=lambda kv: (str(kv[0][0]), _rep_order(kv[0][1]))):
        if len(by_seed) > 1:
            detail = "; ".join(
                f"seed {s} in {', '.join(sorted(cfgs))}"
                for s, cfgs in sorted(by_seed.items(), key=lambda kv: str(kv[0])))
            out.append(f"{model} rep {rep}: {detail}")
    return out
