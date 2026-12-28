"""Reachability probe. `run.sh <runtime> offline` runs it inside containers.

Targets are URLs or host:port pairs, the output is one JSON object.
"""

import json
import socket
import sys
import urllib.error
import urllib.request


def http(url):
    try:
        urllib.request.urlopen(url, timeout=5)
    except urllib.error.HTTPError as err:
        # an error status is still an answer from the far side
        return f"REACHABLE (http {err.code})"
    except OSError as err:
        return f"unreachable: {err}"
    return "REACHABLE"


def tcp(host, port):
    try:
        socket.create_connection((host, port), timeout=5).close()
    except OSError as err:
        return f"unreachable: {err}"
    return "REACHABLE"


def main():
    out = {}
    for target in sys.argv[1:]:
        if "://" in target:
            out[target] = http(target)
        else:
            host, port = target.rsplit(":", 1)
            out[target] = tcp(host, int(port))
    print(json.dumps(out))


if __name__ == "__main__":
    main()
