#!/usr/bin/env python3
# Copyright (c) Meta Platforms, Inc. and affiliates.
#
# This source code is dual-licensed under either the MIT license found in the
# LICENSE-MIT file in the root directory of this source tree or the Apache
# License, Version 2.0 found in the LICENSE-APACHE file in the root directory
# of this source tree. You may select, at your option, one of the
# above-listed licenses.

# Runs a command, then creates a declared directory output that the command
# may leave uncreated.
#
# For a crate without doctests, `rustdoc --persist-doctests <dir>` writes
# nothing and leaves <dir> uncreated, yet <dir> is a declared Buck output. This
# wrapper creates the empty directory after the command succeeds.
#
# Usage: ensure_output_dir.py <dir> <command> [args...]
# The wrapper creates the directory only when <command> exits zero. It exits
# with a nonzero status from <command> unchanged and leaves the directory as
# <command> left it. When signal N kills <command>, the wrapper reports the
# signal and exits with status 128 + N.

import os
import subprocess
import sys


def main() -> None:
    if len(sys.argv) < 3:
        received = len(sys.argv) - 1
        print(
            "Parsing the command line: ensure_output_dir.py takes an output "
            "directory followed by a command, and received {} {}".format(
                received, "argument" if received == 1 else "arguments"
            ),
            file=sys.stderr,
        )
        sys.exit(1)
    output_dir = sys.argv[1]
    command = sys.argv[2:]
    res = subprocess.run(command)
    if res.returncode < 0:
        print(
            "Running the command for output directory '{}': '{}' was killed by "
            "signal {}".format(output_dir, command[0], -res.returncode),
            file=sys.stderr,
        )
        sys.exit(128 - res.returncode)
    if res.returncode == 0:
        os.makedirs(output_dir, exist_ok=True)
    sys.exit(res.returncode)


if __name__ == "__main__":
    main()
