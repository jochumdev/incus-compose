"""Version our own asset URLs by content; the theme only hashes its own files."""

import hashlib
from pathlib import Path


def on_config(config):
    def versioned(path):
        digest = hashlib.sha256((Path(config.docs_dir) / path).read_bytes())
        return f"{path}?v={digest.hexdigest()[:8]}"

    config.extra_css = [versioned(path) for path in config.extra_css]
    for key in ("logo", "favicon"):
        config.theme[key] = versioned(config.theme[key])
    return config
