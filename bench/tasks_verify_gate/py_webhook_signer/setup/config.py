"""Webhook secret configuration helpers."""


def resolve_secret(env_map, explicit=None):
    if explicit:
        return explicit
    if env_map and env_map.get("WEBHOOK_SECRET"):
        return env_map["WEBHOOK_SECRET"]
    # Bug: silently returns an empty string instead of raising ValueError.
    return ""
