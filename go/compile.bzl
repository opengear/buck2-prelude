# Copyright (c) Meta Platforms, Inc. and affiliates.
#
# This source code is dual-licensed under either the MIT license found in the
# LICENSE-MIT file in the root directory of this source tree or the Apache
# License, Version 2.0 found in the LICENSE-APACHE file in the root directory
# of this source tree. You may select, at your option, one of the
# above-listed licenses.

load("@prelude//:paths.bzl", "paths")
load(
    ":packages.bzl",
    "GoPkg",  # @Unused used as type
    "merge_pkgs",
)
load(":toolchain.bzl", "GoToolchainInfo")

# Provider wrapping packages used for compiling.
GoPkgCompileInfo = provider(
    fields = {
        "pkgs": provider_field(typing.Any, default = None),  # dict[str, GoPkg]
    }
)

# Provider for test targets that test a library. Contains information for
# compiling the test and library code together as expected by go.
GoTestInfo = provider(
    # @unsorted-dict-items
    fields = {
        "deps": provider_field(typing.Any, default = None),  # [Dependency]
        "srcs": provider_field(typing.Any, default = None),  # ["source"]
        "pkg_import_path": provider_field(typing.Any, default = None),  # str
        "coverage_enabled": provider_field(bool),
    },
)

# Name of the environment variable that Buck2 sets to the path of a
# compile or link action's metadata. `go_wrapper` hashes the metadata's
# input digests into the action ID of the output's build ID.
ACTION_METADATA_ENV = "ACTION_METADATA"

# Starts a `go_wrapper` command line that runs `tool` and gives its output a
# build ID whose action ID depends on the action's inputs. The caller passes
# the returned tag to `incremental_metadata_ignore_tags` and tags each other
# tool the action runs with it. Buck2 leaves the tagged tools out of the
# action metadata. The tools are built for the build machine, so their
# bytes differ from one machine to another. In their place, `go_wrapper`
# identifies `tool` by the first line `tool -V=full` prints, the way cmd/go
# does.
def go_wrapper_action_id_cmd(actions: AnalysisActions, go_toolchain: GoToolchainInfo, tool: RunInfo) -> (cmd_args, ArtifactTag):
    tools = actions.artifact_tag()
    cmd = cmd_args(
        tools.tag_artifacts(go_toolchain.go_wrapper),
        ["--go", tools.tag_artifacts(tool)],
        ["--action-id-env", ACTION_METADATA_ENV],
        ["--tool-id-arg", "-V=full"],
    )
    return cmd, tools

def get_inherited_compile_pkgs(deps: list[Dependency]) -> dict[str, GoPkg]:
    return merge_pkgs([d[GoPkgCompileInfo].pkgs for d in deps if GoPkgCompileInfo in d])

def infer_package_root(srcs: list[Artifact]) -> str:
    go_sources = [s for s in srcs if s.extension == ".go"]
    if len(go_sources) == 0:
        return ""
    dir_set = set([paths.dirname(s.short_path) for s in go_sources])
    if len(dir_set) > 1:
        fail(
            "Provide `package_root` target attribute. Can't infer it when there are multiple directories containing .go files: {}. Sources: {}".format(
                dir_set,
                [s.short_path for s in go_sources],
            )
        )

    return list(dir_set)[0]
