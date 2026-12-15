#!/usr/bin/env python3
import json
import os
from pathlib import Path
import sys

trace = os.environ["TRACE"]
store = Path(trace + ".panes")
mode = os.environ.get("MODE")
args = sys.argv[1:]


def panels():
    for path in store.glob("*.uuid"):
        name = path.stem
        if (store / (name + ".kind")).read_text().strip() != "codex":
            continue
        pane = (store / (name + ".id")).read_text().strip()
        cwd = (store / pane).read_text().strip()
        uid = path.read_text().strip()
        prompted = (store / (name + ".prompts")).exists()
        if prompted and not (store / (name + ".deleted")).exists():
            yield name, pane, cwd, uid


if args[:1] == ["delete"]:
    assert len(args) == 3 and args[2] == "--force"
    name, pane, _, uid = next(x for x in panels() if x[3] == args[1])
    assert (store / (pane + ".closed")).exists()
    with open(trace + ".deletes", "a") as f:
        print(name, uid, file=f)
    if mode == "delete-error":
        sys.exit(1)
    (store / (name + ".deleted")).touch(exist_ok=False)
    sys.exit(0)

assert args == ["app-server", "--stdio"]
for line in sys.stdin:
    msg = json.loads(line)
    method = msg["method"]
    params = msg.get("params", {})
    if method == "initialized":
        continue
    if method == "initialize":
        assert params["clientInfo"]["name"] == "kitchen"
        result = {}
        print(json.dumps({"method": "notice"}), flush=True)
    elif method == "thread/list":
        assert params["sourceKinds"] == ["cli"] and not params["archived"]
        rows = []
        for name, pane, cwd, uid in panels():
            if cwd not in params["cwd"]:
                continue
            assert (store / (pane + ".closed")).exists()
            status = "active" if mode == "in-progress" else "notLoaded"
            rows.append(dict(id=uid, cwd=cwd, status={"type": status}))
            if mode == "ambiguous":
                rows.append(rows[-1].copy())
            if mode == "lookup-error":
                sys.exit(1)
        result = {"data": rows, "nextCursor": None}
    else:
        raise RuntimeError(method)
    print(json.dumps({"id": msg["id"], "result": result}), flush=True)
