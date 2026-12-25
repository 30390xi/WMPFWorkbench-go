#!/usr/bin/env python3
"""Stand-in for wmpfhost in the session tests: speaks the command-file and
stdout-event protocol. Options: -exit-on-launch exits as soon as a LAUNCH
arrives; -daemon leaves a detached process behind that carries the runtime's
root directory argument, the way the runtime's crash handler does."""
import json
import os
import sys
import time


def option(args, name, default=None):
    return args[args.index(name) + 1] if name in args else default


def emit(**fields):
    print(json.dumps(fields, separators=(",", ":")), flush=True)


def leave_daemon(root):
    if os.fork() > 0:
        return
    os.setsid()
    if os.fork() > 0:
        os._exit(0)
    os.execv(sys.executable, [sys.executable, "-c", "import time; time.sleep(600)",
                              "--wmpf_root_dir=" + root])


def handle(cmd_dir, name, exit_on_launch, deferred):
    req = name[7:-4]
    with open(os.path.join(cmd_dir, name)) as stream:
        lines = stream.read().splitlines()
    os.remove(os.path.join(cmd_dir, name))
    verb = lines[0]
    if verb == "LAUNCH":
        with open(lines[3], "rb") as config:
            code = 0 if len(config.read()) > 0 else 2
        if exit_on_launch:
            emit(event="exit", code=1)
            sys.exit(1)
        emit(event="command", req=req, cmd=verb, accepted=True, code=code, error="")
        result = int(option(sys.argv, "-launch-code", code))
        if deferred is not None and len(deferred) < 2:
            deferred.append((lines[2], result))
            if len(deferred) == 1:
                return
            previous, previous_code = deferred[0]
            emit(event="applet", kind="applet_event", appid=previous, code=previous_code, message="")
        emit(event="applet", kind="applet_event", appid=lines[2], code=result, message="")
    elif verb == "CLOSE":
        emit(event="command", req=req, cmd=verb, accepted=True, code=0, error="")
    elif verb == "SHUTDOWN":
        emit(event="command", req=req, cmd=verb, accepted=True, code=0, error="")
        emit(event="exit", code=0)
        sys.exit(0)
    else:
        emit(event="command", req=req, cmd=verb, accepted=False, code=0, error="unknown command")


def main():
    args = sys.argv[1:]
    cmd_dir = option(args, "-cmd-dir")
    emit(event="ready", pid=os.getpid(), applet_manager=True, auth_manager=True)
    emit(event="applet", kind="applet_event", appid="wx0000000000000000", code=0, message="another applet")
    print("not json: library noise", flush=True)
    if "-login-code" in args:
        code = int(option(args, "-login-code"))
        time.sleep(0.05)
        emit(event="applet", kind="third_app_login", appid="", code=code, message="fake login")
    if "-daemon" in args:
        leave_daemon(option(args, "-root"))
    deferred = [] if "-defer-first-result" in args else None
    while True:
        for name in sorted(os.listdir(cmd_dir)):
            if name.endswith(".cmd"):
                handle(cmd_dir, name, "-exit-on-launch" in args, deferred)
        time.sleep(0.02)


main()
