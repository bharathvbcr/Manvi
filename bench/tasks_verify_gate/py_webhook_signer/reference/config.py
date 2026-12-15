"""Webhook secret configuration helpers."""


def resolve_secret(env_map, explicit=None):
    if explicit is not None and str(explicit).strip() != "":
        return str(explicit)
    if env_map:
        val = env_map.get("WEBHOOK_SECRET")
        if val is not None and str(val).strip() != "":
            return str(val)
    raise ValueError("webhook secret is required")
