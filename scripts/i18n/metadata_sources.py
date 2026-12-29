"""Validate declared plugin metadata provenance against application-owned metadata sources."""

from __future__ import annotations

import hashlib
import json
import re
import tomllib
from pathlib import Path

HAN = re.compile(r"[\u3400-\u9fff，。！？：；「」《》、]")


def check_manifest_sources(root: Path) -> list[str]:
    owners = {}
    for path in sorted((root / "plugins").glob("*/amby-plugin.toml")):
        document = tomllib.loads(path.read_text())
        owners.setdefault(document["plugin"]["id"], (path, document))
    if not owners:
        return []
    ledger_path = root / "scripts/i18n/plugin-metadata.json"
    if not ledger_path.exists():
        return [f"Missing plugin metadata provenance: {ledger_path}"]
    ledger = json.loads(ledger_path.read_text())
    errors = []
    for path, document in owners.values():
        source_file = str(path.relative_to(root))
        for namespace, fields in (
            ("plugin", ("title", "description")),
            ("theme", ("label", "description")),
        ):
            metadata = document.get(namespace, {})
            for field in fields:
                source = metadata.get(field, "")
                localized_map = metadata.get(field + "_localized", {})
                name = f"{source_file}:{namespace}.{field}"
                for lang, label in (("en", "English"), ("de", "German"), ("es", "Spanish")):
                    translated = localized_map.get(lang)
                    if isinstance(translated, dict):
                        translated = translated.get("value")
                    if translated is None:
                        if HAN.search(source):
                            errors.append(f"Missing {label} plugin metadata: {name}")
                        continue
                    if (
                        not isinstance(translated, str)
                        or not translated.strip()
                        or HAN.search(translated)
                    ):
                        errors.append(f"Invalid {label} plugin metadata: {name}")
                    if lang == "en":
                        expected = (
                            ledger.get(source_file, {})
                            .get(f"{namespace}.{field}", {})
                            .get("sourceHash")
                        )
                        if expected != hashlib.sha256(source.encode()).hexdigest():
                            errors.append(f"Stale English plugin metadata: {name}")
    return errors
