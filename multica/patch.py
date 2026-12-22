"""Emit a self-contained Git patch on stdout. No checkout, network or writes."""
from pathlib import Path
import sys

HERE = Path(__file__).resolve().parent
OVERLAY = HERE / "_overlay"


def add(path, name):
    data = path.read_text(encoding="utf-8")
    if not data.endswith("\n"):
        raise ValueError(f"missing newline: {name}")
    lines = data[:-1].split("\n")
    yield f"diff --git a/{name} b/{name}\nnew file mode 100644\n"
    yield f"--- /dev/null\n+++ b/{name}\n@@ -0,0 +1,{len(lines)} @@\n"
    for line in lines:
        yield "+" + line + "\n"


def build():
    yield (HERE / "hooks.patch").read_text(encoding="utf-8")
    yield from add(HERE.parent / "pool" / "LICENSE", "server/internal/daemon/firstturn/LICENSE")
    for src in ("slot.go", "slot_test.go"):
        yield from add(HERE.parent / "pool" / src, "server/internal/daemon/firstturn/" + src)
    for src in ("internal/daemon/codex_standby.go", "internal/daemon/codex_standby_test.go", "internal/daemon/execenv/standby.go",
                "pkg/agent/codex_prepared.go"):
        yield from add(OVERLAY / src, "server/" + src)


if __name__ == "__main__":
    sys.stdout.buffer.write("".join(build()).encode("utf-8"))
