"""Controllable child formatter for staging, timeout and race regressions."""

import json
import os
import sys
import time
from pathlib import Path

state = json.loads(Path(sys.argv[1]).read_text())
target = Path(sys.argv[-1])
mode = state["mode"]

if mode == "uppercase":
    target.write_text(target.read_text().upper())
elif mode == "write":
    target.write_text(state["text"])
elif mode == "failure":
    sys.stderr.write(state["diagnostic"])
    sys.exit(state.get("exit_code", 1))
elif mode == "concurrent_change":
    target.write_text("formatted")
    Path(state["original"]).write_text("user change")
elif mode == "verbose_failure":
    sys.stdout.write("x" * 1000000)
    sys.exit(3)
elif mode == "timeout":
    time.sleep(20)  # noqa: AL030 -- fixture outlasts the formatter timeout
elif mode == "blocked":
    Path(state["started"]).write_text(str(os.getpid()))
    time.sleep(20)  # noqa: AL030 -- fixture blocks until the batch is cancelled
    target.write_text("late")
elif mode == "project":
    Path(state["log"]).write_text(json.dumps(sys.argv[2:]))
    target.write_text("project")
elif mode == "slow":
    # A named file publishes at once; the rest hang until the batch timeout.
    if target.name != state.get("fast"):
        time.sleep(state.get("seconds", 0.65))  # noqa: AL030 -- fixture delays non-fast files past the batch timeout
    target.write_text("done")
else:
    raise ValueError(f"Unknown fixture mode: {mode}")
