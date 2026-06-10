# Copyright (c) Meta Platforms, Inc. and affiliates.
#
# This source code is dual-licensed under either the MIT license found in the
# LICENSE-MIT file in the root directory of this source tree or the Apache
# License, Version 2.0 found in the LICENSE-APACHE file in the root directory
# of this source tree. You may select, at your option, one of the
# above-listed licenses.

# Model the various "split" debug scenarios (e.g. `-gsplit-dwarf`).
SplitDebugMode = enum(
    # Debug info, if present, is inline in the object file, and will be linked
    # into executables and shared libraries (e.g. traditional behavior when
    # using `-g`).
    "none",
    # Debug info. if present is included in the object file, but will *not* be
    # linked into executables and shared libraries.  This style usually requires
    # an additional step, separate from the link, to combine and package debug
    # info (e.g. `dSYM`, `dwp`).
    "single",
    # Debug info, is present, is separated to .dwo file. This style requires
    # additional step, separate from the link, to combine and package debug
    # info (e.g. `dSYM`, `dwp`).
    "split",
)

# The container that holds a shipped binary's debug information out of band.
# `get_split_debug_container` derives it from the toolchain's linker type and
# `split_debug_mode`. A target requests the separation with its
# `separate_debug_info` attr, and this enum selects the mechanism for the
# target's binary format.
SplitDebugContainer = enum(
    # The link keeps debug info where the compile wrote it. A rule uses this
    # value when the target leaves `separate_debug_info` off.
    # `get_split_debug_container` returns it under a split mode, which already
    # keeps debug info out of the binary, and for a linker type other than gnu
    # or darwin.
    "none",
    # ELF: strip the binary, moving its DWARF to a `.debuginfo` gnu-debuglink
    # sidecar.
    "gnu_debuglink",
    # Mach-O: a UUID-matched `.dSYM` bundle from `-Csplit-debuginfo=packed`.
    "dsym",
)
