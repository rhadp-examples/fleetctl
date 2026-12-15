"""Drives an example device's serial console through Jumpstarter.

Run inside `jmp shell --lease <lease>`, where the Jumpstarter client finds
its exporter, by examples/bin/device:

    python3 console.py seed <seed dir>   log in, write the seed, log out
    python3 console.py run <command>     log in, run the command, print what
                                         it wrote, log out; exits with its code

The device image is a development image: root logs in on the console with
the password `password` (docs/device.md). A seed written after the first boot
is found by the app agent, which looks for one every 10 s until it has one.
"""

import base64
import re
import sys
import uuid

try:
    from jumpstarter.utils.env import env
except ImportError:  # the name of older Jumpstarter clients
    from jumpstarter.common.utils import env

PROMPT = re.compile(rb"\][#$] ")
# How long a device has to show its login after power on: the first boot of
# an AutoSD image in emulation takes minutes.
BOOT_TIMEOUT = 900


def login(console):
    """Gets the console to a root shell, logging in when it is not one."""
    console.sendline("")
    which = console.expect([b"login: ", PROMPT], timeout=BOOT_TIMEOUT)
    if which == 0:
        console.sendline("root")
        console.expect_exact(b"Password:", timeout=30)
        console.sendline("password")
        console.expect(PROMPT, timeout=60)
    # Kernel and journal lines on the console go elsewhere while we work.
    console.sendline("dmesg -n 1; export PS1='[example]# ' TERM=dumb")
    console.expect(PROMPT, timeout=30)


def run(console, command, timeout=600):
    """Runs command in the console's shell; returns its output and code."""
    mark = uuid.uuid4().hex
    console.sendline(f"echo {mark}-begin; ( {command} ) 2>&1; echo {mark}-end $?")
    console.expect_exact(f"{mark}-begin".encode() + b"\r\n", timeout=30)
    console.expect(re.compile(f"{mark}-end (\\d+)".encode()), timeout=timeout)
    output = console.before.decode(errors="replace").replace("\r\n", "\n")
    code = int(console.match.group(1))
    console.expect(PROMPT, timeout=30)
    return output, code


def seed(console, directory):
    """Writes the three files of the seed to /var/lib/fleet/seed."""
    seed_dir = "/var/lib/fleet/seed"
    for name, mode in (("endpoint", "0644"), ("ca.crt", "0644"), ("token", "0600")):
        with open(f"{directory}/{name}", "rb") as f:
            data = base64.b64encode(f.read()).decode()
        new = f"{seed_dir}/.{name}.new"
        # A console's line holds 4095 characters: the file goes in parts.
        _, code = run(console, f"mkdir -p {seed_dir} && rm -f {new}.b64")
        for part in range(0, len(data), 512):
            _, more = run(console, f"printf %s {data[part:part + 512]} >> {new}.b64")
            code = code or more
        # Each file under its name only once it is whole, as copy-seed does.
        _, last = run(
            console,
            f"umask 077 && base64 -d {new}.b64 > {new} && rm {new}.b64 && "
            f"chmod {mode} {new} && mv {new} {seed_dir}/{name}",
        )
        if code or last:
            sys.exit(f"console.py: the device did not take the seed's {name}")


def main():
    if len(sys.argv) != 3 or sys.argv[1] not in ("seed", "run"):
        sys.exit("usage: console.py seed <seed dir> | console.py run <command>")
    with env() as client:
        with client.console.pexpect() as console:
            login(console)
            try:
                if sys.argv[1] == "seed":
                    seed(console, sys.argv[2])
                    code = 0
                else:
                    output, code = run(console, sys.argv[2])
                    sys.stdout.write(output)
            finally:
                console.sendline("exit")
    sys.exit(code)


if __name__ == "__main__":
    main()
