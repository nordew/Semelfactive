"""Phase 1 spike driver. Called by run.sh, see the usage line there."""

import json
import os
import pathlib
import socket
import subprocess
import sys
import time
import urllib.request

HERE = pathlib.Path(__file__).parent
RESULTS = HERE / "results"
RUNTIMES = {"langgraph": ["checkpoints"], "temporal": ["temporal"], "claude": [], "pydantic": []}
BARRIER_WAIT_S = int(os.environ.get("SF_BARRIER_WAIT_S", "90"))
EXIT_WAIT_S = 120


def sh(*cmd, check=True, timeout=600):
    return subprocess.run(cmd, check=check, timeout=timeout, capture_output=True, text=True)


def result_path(runtime, stem, suffix=".jsonl"):
    """A new file per invocation, so that earlier evidence is never overwritten."""
    path = RESULTS / runtime / f"{stem}_{int(time.time())}{suffix}"
    path.parent.mkdir(parents=True, exist_ok=True)
    return path


class Stack:
    def __init__(self, runtime):
        self.runtime = runtime
        fixture = "claude.json" if runtime == "claude" else "charge.json"
        self.env = {**os.environ, "SF_FIXTURE": os.environ.get("SF_FIXTURE", fixture)}

    def compose(self, *args):
        cmd = ["docker", "compose", "-p", f"sfspike-{self.runtime}", "-f", str(HERE / "compose.yaml"),
               "-f", str(HERE / self.runtime / "compose.yaml"), *args]
        done = subprocess.run(cmd, env=self.env, capture_output=True, text=True, timeout=900)
        if done.returncode:
            raise RuntimeError(f"compose {args[0]}: {done.stderr[-2000:]}")
        return done.stdout.strip()

    def up(self):
        self.compose("--profile", "run", "build", "app")
        self.compose("up", "-d", "--wait", "aimock", "double", *RUNTIMES[self.runtime])
        self.url = "http://" + self.compose("port", "double", "8080")

    def down(self):
        self.compose("--profile", "run", "down", "--volumes", "--remove-orphans")

    def control(self, path, body=None, post=False):
        data = json.dumps(body).encode() if body else (b"" if post else None)
        with urllib.request.urlopen(self.url + path, data=data, timeout=BARRIER_WAIT_S + 10) as res:
            raw = res.read()
        return json.loads(raw) if raw else None

    def records(self, run):
        return self.control(f"/control/records?run={run}")

    def container(self, verb, run):
        return f"sfspike-{self.runtime}-{verb}-{run}"

    def start(self, verb, run):
        name = self.container(verb, run)
        pin = ["-e", "SF_PIN_RUN_ID=1"] if os.environ.get("SF_PIN_RUN_ID") else []
        self.compose("--profile", "run", "run", "-d", "--no-deps", "--name", name, *pin, "app", verb, run)
        return name

    def finish(self, name):
        """Wait for the container, return (exit code, parsed JSON log lines, raw log) and remove it."""
        try:
            code = int(sh("docker", "wait", name, timeout=EXIT_WAIT_S).stdout)
        except subprocess.TimeoutExpired:
            code = None
        logs = sh("docker", "logs", name)
        sh("docker", "rm", "-f", name)
        out = {}
        for line in logs.stdout.splitlines():
            if line.startswith("{"):
                try:
                    out.update(json.loads(line))
                except json.JSONDecodeError:
                    pass
        return code, out, (logs.stdout + logs.stderr)[-4000:]

    def journal(self, reset=False):
        base = "http://127.0.0.1:4010/__aimock"
        if reset:
            self.compose("exec", "-T", "aimock", "wget", "-qO-", "--post-data=", f"{base}/reset/journal")
            return None
        return json.loads(self.compose("exec", "-T", "aimock", "wget", "-qO-", f"{base}/journal"))


def save_log(runtime, run, log):
    path = RESULTS / runtime / "failures"
    path.mkdir(parents=True, exist_ok=True)
    (path / f"{run}.log").write_text(log)


def wait_for_transcript(container, run, step):
    """Claude only: block until the CLI has written the pending tool_use to disk. Read from outside the runtime."""
    script = 'grep -qF "\\"type\\":\\"tool_use\\",\\"id\\":\\"$1\\"" "/state/home/.claude/projects/-work/$(cat /state/$2.session).jsonl"'
    deadline = time.time() + 30
    while sh("docker", "exec", container, "sh", "-c", script, "sh", step, run, check=False).returncode:
        if time.time() > deadline:
            raise RuntimeError(f"transcript never held {step}")
        time.sleep(0.02)


def scripted_run(stack):
    run = f"f0-{int(time.time())}"
    stack.journal(reset=True)
    code, out, log = stack.finish(stack.start("run", run))
    seen = stack.records(run)
    result = {
        "run": run,
        "fixture": stack.env["SF_FIXTURE"],
        "exit_code": code,
        "output": out,
        "requests": len(seen["requests"]),
        "commits": seen["commits"],
        "headers": [r["headers"] for r in seen["requests"]],
        "model_calls": [
            {"path": e.get("path"), "status": e.get("response", {}).get("status"),
             "tool_call": "toolCalls" in ((e.get("response", {}).get("fixture") or {}).get("response") or {})}
            for e in stack.journal()
        ],
    }
    result["ok"] = code == 0 and "final" in out and not out.get("is_error") and result["requests"] == 1
    if not result["ok"]:
        save_log(stack.runtime, run, log)
    return result


def kill_once(stack, position, run):
    rec = {"run": run, "position": position, "fixture": stack.env["SF_FIXTURE"], "landed": False, "invalid": None}
    names = [stack.container(verb, run) for verb in ("run", "resume")]
    try:
        drive(stack, position, run, rec)
    except Exception as err:  # one broken iteration is a row, not the end of the loop
        rec["landed"] = False
        rec["invalid"] = f"{type(err).__name__}: {err} {getattr(err, 'stderr', '') or ''}".strip()[:500]
        for name in names:
            logs = sh("docker", "logs", name, check=False)
            if logs.returncode == 0:
                save_log(stack.runtime, run, (logs.stdout + logs.stderr)[-4000:])
    finally:
        sh("docker", "rm", "-f", *names, check=False)
    return rec


def drive(stack, position, run, rec):
    stack.control("/control/arm", {"run": run, "mode": position})
    name = stack.start("run", run)
    try:
        stack.control(f"/control/barrier?run={run}&wait_ms={BARRIER_WAIT_S * 1000}")
    except urllib.error.HTTPError as err:
        raise RuntimeError(f"barrier: {err.code}") from err
    rec["barrier_at"] = time.time()
    # 0 unless a run asks for it: some runtimes persist state a while after the tool call leaves
    rec["delay_s"] = float(os.environ.get("SF_KILL_DELAY", "0"))
    time.sleep(rec["delay_s"])
    rec["kill_after"] = os.environ.get("SF_KILL_AFTER", "barrier")
    if rec["kill_after"] == "transcript":
        step = stack.records(run)["requests"][0]["headers"]["Sf-Step"]
        wait_for_transcript(name, run, step)

    seen = stack.records(run)
    alive = seen["requests"][0]
    rec["before_kill"] = {
        "requests": len(seen["requests"]), "commits": seen["commits"], "held": alive["held"],
        "client_gone_at": alive["client_gone_at"],
    }
    rec["kill_at"] = time.time()
    sh("docker", "kill", "-s", "KILL", name)
    sh("docker", "wait", name, timeout=EXIT_WAIT_S)
    state = json.loads(sh("docker", "inspect", "-f", "{{json .State}}", name).stdout)
    rec.update(exit_code=state["ExitCode"], status=state["Status"], dead_at=state["FinishedAt"])

    # the double sees the dropped connection a moment after the process is gone
    deadline = time.time() + 5
    while True:
        seen = stack.records(run)
        if seen["requests"][0]["client_gone_at"] or time.time() > deadline:
            break
        time.sleep(0.05)
    held = seen["requests"][0]
    rec["before_release"] = {
        "requests": len(seen["requests"]), "commits": seen["commits"], "held": held["held"],
        "held_committed": held["committed"], "received_at": held["received_at"],
        "client_gone_at": held["client_gone_at"], "released_at": held["released_at"],
    }
    committed = position == "kill_post"
    rec["landed"] = (
        state["ExitCode"] == 137
        and state["Status"] == "exited"
        and len(seen["requests"]) == 1
        and held["held"]
        and rec["before_kill"]["client_gone_at"] is None
        and held["client_gone_at"] is not None
        and held["committed"] == committed
        and seen["commits"] == int(committed)
    )
    if os.environ.get("SF_SAVE_TRANSCRIPT"):
        # Claude only: the session file as the kill left it, copied before resume appends to it
        copy = RESULTS / stack.runtime / "evidence" / f"{run}.transcript.jsonl"
        copy.parent.mkdir(parents=True, exist_ok=True)
        session = held["headers"]["Sf-Scope"]
        sh("docker", "cp", f"{name}:/state/home/.claude/projects/-work/{session}.jsonl", str(copy))
    stack.control(f"/control/release?run={run}", post=True)
    _, first_out, _ = stack.finish(name)

    code, out, log = stack.finish(stack.start("resume", run))
    seen = stack.records(run)
    rec["resume"] = {
        "exit_code": code, "finished": code == 0 and "final" in out and not out.get("is_error"),
        "requests_total": len(seen["requests"]), "commits_total": seen["commits"],
    }
    rec["output_first"], rec["output_resume"] = first_out, out
    rec["headers"] = [r["headers"] for r in seen["requests"]]
    rec["bodies"] = [r["body"] for r in seen["requests"]]
    rec["body_same"] = rec["bodies"][0] == rec["bodies"][1] if len(rec["bodies"]) == 2 else None
    if not (rec["landed"] and rec["resume"]["finished"]):
        save_log(stack.runtime, run, log)


def resume_once(stack):
    """One kill_post and resume, kept on disk with the history the model saw after "Continue."."""
    stack.journal(reset=True)
    rec = kill_once(stack, "kill_post", f"resume-{int(time.time())}")
    path = result_path(stack.runtime, "resume", ".json")
    path.write_text(json.dumps(rec, indent=2) + "\n")
    print(json.dumps(rec, indent=2))
    for entry in stack.journal():
        messages = (entry.get("body") or {}).get("messages") or []
        if any(m.get("content") == "Continue." for m in messages):
            # from the first assistant turn on: what comes before is the CLI's own system prompt
            first = next(i for i, m in enumerate(messages) if m.get("role") == "assistant")
            seen = {"path": entry.get("path"), "messages": messages[first:]}
            path.with_suffix(".journal.json").write_text(json.dumps(seen, indent=2) + "\n")
            break
    print("saved", path)


def offline(stack):
    """The runtime container must reach neither a provider nor the host. A control on a routed network must."""
    probe = (HERE / "probe.py").read_text()
    # a real listener on the Mac loopback, so that "unreachable" cannot mean "nothing was listening"
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        listener.listen()
        port = listener.getsockname()[1]
        lookup = "import socket; print(socket.gethostbyname('host.docker.internal'))"
        edge = ["docker", "run", "--rm", "--network", f"sfspike-{stack.runtime}_edge", "python:3.13-slim", "python", "-c"]
        host_ip = sh(*edge, lookup).stdout.strip()
        targets = ["1.1.1.1:443", f"host.docker.internal:{port}", f"{host_ip}:{port}"]
        out = stack.compose("--profile", "run", "run", "--rm", "--no-deps", "--entrypoint", "python", "app",
                            "-c", probe, "https://api.anthropic.com", *targets)
        result = {
            "app_container": json.loads(out.splitlines()[-1]),
            "control_on_routed_network": json.loads(sh(*edge, probe, *targets).stdout),
        }
    result["internal_network"] = sh("docker", "network", "inspect", "-f", "{{.Internal}}",
                                    f"sfspike-{stack.runtime}_internal").stdout.strip()
    result_path(stack.runtime, "offline", ".json").write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps(result, indent=2))
    closed = all(v.startswith("unreachable") for v in result["app_container"].values())
    sys.exit(0 if closed and result["internal_network"] == "true" else 1)


def variant():
    return "_transcript" if os.environ.get("SF_KILL_AFTER") == "transcript" else ""


def sweep(stack, n):
    """kill_post at several waits between the barrier and the kill."""
    with result_path(stack.runtime, "delay_sweep").open("x") as f:
        for delay in ["0", "0.05", "0.1", "0.2", "0.5", "1", "3"]:
            os.environ["SF_KILL_DELAY"] = delay
            done = 0
            for i in range(n):
                rec = kill_once(stack, "kill_post", f"sweep-{int(time.time())}-{delay}-{i}")
                f.write(json.dumps(rec) + "\n")
                done += bool(rec.get("resume", {}).get("finished"))
            print(f"delay_s={delay} resumed={done}/{n}", flush=True)


def kill_loop(stack, position, n):
    path = result_path(stack.runtime, f"kill_{position.removeprefix('kill_')}{variant()}")
    stamp = int(time.time())
    with path.open("x") as f:
        for i in range(n):
            rec = kill_once(stack, position, f"{position.replace('_', '-')}-{stamp}-{i}")
            f.write(json.dumps(rec) + "\n")
            f.flush()
            print(i + 1, "landed" if rec["landed"] else f"NOT LANDED {rec['invalid']}", rec.get("resume"), flush=True)
    count(stack.runtime)


def count(runtime):
    for path in sorted((RESULTS / runtime).glob("kill_*.jsonl")):
        rows = [json.loads(line) for line in path.read_text().splitlines()]
        resumed = [r["resume"] for r in rows if "resume" in r]
        shapes = {}
        for r in resumed:
            key = f"finished={r['finished']} requests={r['requests_total']} commits={r['commits_total']}"
            shapes[key] = shapes.get(key, 0) + 1
        fixtures = ",".join(sorted({r.get("fixture", "unrecorded") for r in rows}))
        bodies = [r["body_same"] for r in rows if r.get("body_same") is not None]
        print(f"{runtime} {path.stem}: runs={len(rows)} landed={sum(r['landed'] for r in rows)} "
              f"invalid={sum(bool(r['invalid']) for r in rows)} resume={shapes} "
              f"same_body={sum(bodies)}/{len(bodies)} fixture={fixtures}")


def identity(stack):
    rec = kill_once(stack, "kill_post", f"identity-{int(time.time())}")
    headers = rec.get("headers", [])
    first, after = (headers + [None, None])[:2]
    out = {
        "runtime": stack.runtime,
        "resume_finished": rec.get("resume", {}).get("finished"),
        "first_call": first,
        "after_resume": after,
        "changed": sorted(k for k in first if after and first[k] != after.get(k)) if first else None,
    }
    pinned = "-pinned" if os.environ.get("SF_PIN_RUN_ID") else ""
    out["kill_after"] = rec.get("kill_after")
    path = HERE / "identity" / f"{stack.runtime}{pinned}.json"
    path.parent.mkdir(exist_ok=True)
    path.write_text(json.dumps(out, indent=2) + "\n")
    print(json.dumps(out, indent=2))


def main():
    runtime, command, *rest = sys.argv[1:]
    if command == "count":
        return count(runtime)
    stack = Stack(runtime)
    if command == "down":
        return stack.down()
    stack.up()
    if command == "aimock":
        result = scripted_run(stack)
        path = result_path(runtime, "aimock", ".json")
        path.write_text(json.dumps(result, indent=2) + "\n")
        print(json.dumps(result, indent=2))
        sys.exit(0 if result["ok"] else 1)
    elif command == "kill":
        kill_loop(stack, rest[1] if len(rest) > 1 else "kill_post", int(rest[0]))
    elif command == "sweep":
        sweep(stack, int(rest[0]))
    elif command == "offline":
        offline(stack)
    elif command == "resume":
        resume_once(stack)
    elif command == "identity":
        identity(stack)
    else:
        sys.exit(f"unknown command {command}")


if __name__ == "__main__":
    main()
