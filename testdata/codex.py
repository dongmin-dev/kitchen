#!/usr/bin/env python3
"""Local Codex CLI double. Accept only recorded assignments from the fake Herdr."""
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
        prompts = store / (name + ".prompts")
        if prompts.exists() and not (store / (name + ".deleted")).exists():
            yield name, pane, cwd, uid, prompts.read_text().splitlines()


if args[:1] == ["delete"]:
    assert len(args) == 3 and args[2] == "--force"
    name, pane, _, uid, _ = next(x for x in panels() if x[3] == args[1])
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
        for name, pane, cwd, uid, prompts in panels():
            if cwd not in params["cwd"]:
                continue
            assert (store / (pane + ".closed")).exists()
            rows.append(dict(id=uid, cwd=cwd, originator="codex-tui", source="cli",
                             preview=prompts[0], status={"type": "notLoaded"}))
            if mode == "ambiguous":
                rows.append(rows[-1].copy())
            if mode == "foreign":
                rows[-1]["preview"] = "personal chat"
            if mode == "lookup-error":
                sys.exit(1)
        result = {"data": rows, "nextCursor": None}
    elif method == "thread/turns/list":
        prompts = next(x[4] for x in panels() if x[3] == params["threadId"])
        if mode == "continued":
            prompts.append("separate user message")
        result = {"data": [{"status": "inProgress" if mode == "in-progress" else "completed",
                            "items": [{"type": "userMessage",
                                       "content": [{"type": "text", "text": prompt}]}]}
                           for prompt in prompts]}
    else:
        raise RuntimeError(method)
    print(json.dumps({"id": msg["id"], "result": result}), flush=True)
