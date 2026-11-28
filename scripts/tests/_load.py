"""Helper that imports scripts/<name>.py, whose hyphenated names are not importable."""
import importlib.util
import types
from pathlib import Path

SCRIPTS_DIR = Path(__file__).resolve().parent.parent


def load_script(name: str) -> types.ModuleType:
    path = SCRIPTS_DIR / f"{name}.py"
    spec = importlib.util.spec_from_file_location(name.replace("-", "_"), path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module
