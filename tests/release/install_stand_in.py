#!/usr/bin/env python3
"""Play curl, apt-get, rpm and every other tool that script/install.sh runs.

test_install.py puts this file in PATH under each of those names, and it takes
its role from the name it is called by. It downloads and installs nothing: it
writes down each call, and reads what to answer from conf.json in FAKE_STATE.

The --eval below is an option of the real rpm. Here it is only compared as text.
"""

import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import time

state = pathlib.Path(os.environ["FAKE_STATE"])
me, args = os.path.basename(sys.argv[0]), sys.argv[1:]
with open(state / "calls", "a") as log:
    log.write(json.dumps([me] + args) + "\n")
# Take all the input, as a careless tool would. It must not be the script.
sys.stdin.read()
conf = json.loads((state / "conf.json").read_text())


def installed(package):
    path = state / "installed" / package
    if not path.exists():
        sys.exit(1)
    return path.read_text()


def numbers(version):
    return [int(n) for n in re.findall("[0-9]+", version)]


def install(path):
    package, version = pathlib.Path(path).read_text().split()
    old = state / "installed" / package
    if old.exists() and numbers(version) < numbers(old.read_text()):
        if me == "apt-get" and "--allow-downgrades" not in args:
            sys.exit(100)
        if me == "yum" and "downgrade" not in args:
            return
    old.write_text(version)


if me == "id":
    print(conf["uid"])
elif me == "getconf":
    if not conf["libc"]:
        sys.exit(1)
    print(conf["libc"])
elif me == "curl":
    time.sleep(conf["curl_seconds"])
    if conf["curl_exit"]:
        sys.exit(conf["curl_exit"])
    source = state / "web" / args[-1].split("://", 1)[1]
    if not source.exists():
        sys.exit(22)
    shutil.copy(source, args[args.index("-o") + 1])
elif me == "dpkg":
    if args == ["--print-architecture"]:
        print(conf["arch"])
    else:
        sys.exit(subprocess.run(["/usr/bin/dpkg"] + args).returncode)
elif me == "dpkg-query":
    if args[-1] == "dpkg":
        sys.exit(0 if conf["dpkg_owns_system"] else 1)
    version = installed(args[-1])
    if args[0] == "-L":
        print(conf["program_dir"] + "\n" + conf["program_dir"] + "/" + conf["program"])
    else:
        print(conf["deb_status"] + " " + version, end="")
elif me == "dpkg-deb":
    print(pathlib.Path(args[-2]).read_text().split()[1])
elif me == "rpm":
    if args == ["--eval", "%{_arch}"]:
        print(conf["arch"])
    elif args[0] == "--eval":
        a, b = re.search(r'vercmp\("([^"]*)", *"([^"]*)"\)', args[1]).groups()
        print((numbers(a) > numbers(b)) - (numbers(a) < numbers(b)))
    elif "-qp" in args:
        print(pathlib.Path(args[-1]).read_text().split()[1])
    elif args[0] == "-ql":
        installed(args[-1])
        print(conf["program_dir"] + "\n" + conf["program_dir"] + "/" + conf["program"])
    else:
        print(installed(args[-1]))
elif "update" in args:
    sys.exit(conf["update_exit"])
elif me in ("apt-get", "dnf", "yum"):
    if conf["install_exit"]:
        sys.exit(conf["install_exit"])
    install(args[-1])
