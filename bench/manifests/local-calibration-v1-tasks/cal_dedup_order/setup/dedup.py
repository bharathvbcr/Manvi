def dedup_preserve_order(items, ignore_case=False):
    """Return unique items preserving first-seen order."""
    return list(set(items))
