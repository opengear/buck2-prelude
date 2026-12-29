# Copyright (c) Meta Platforms, Inc. and affiliates.
#
# This source code is dual-licensed under either the MIT license found in the
# LICENSE-MIT file in the root directory of this source tree or the Apache
# License, Version 2.0 found in the LICENSE-APACHE file in the root directory
# of this source tree. You may select, at your option, one of the
# above-listed licenses.

load("@prelude//cxx:cxx_library_utility.bzl", "cxx_inherited_link_info")
load(
    "@prelude//cxx:cxx_link_utility.bzl",
    "ExecutableSharedLibArguments",
    "executable_shared_lib_arguments",
    "make_link_args",
)
load("@prelude//cxx:cxx_toolchain_types.bzl", "CxxToolchainInfo")
load("@prelude//cxx:linker.bzl", "get_default_shared_library_name", "get_shared_library_name_linker_flags")
load(
    "@prelude//linking:link_info.bzl",
    "LinkStyle",
    "get_link_args_for_strategy",
    "to_link_strategy",
)
load(
    "@prelude//linking:shared_libraries.bzl",
    "SharedLibraryInfo",
    "merge_shared_libraries",
    "traverse_shared_library_info",
)
load("@prelude//linking:stamp_build_info.bzl", "stamp_build_info")
load("@prelude//os_lookup:defs.bzl", "Os", "OsLookup")
load(
    "@prelude//utils:utils.bzl",
    "filter_and_map_idx",
)
load(
    ":packages.bzl",
    "GoPkg",  # @Unused used as type
    "GoStdlib",
    "GoStdlibDynamicValue",
    "make_link_importcfg",
    "merge_pkgs",
)
load(":compile.bzl", "ACTION_METADATA_ENV", "go_wrapper_action_id_cmd")
load(":toolchain.bzl", "GoToolchainInfo", "get_toolchain_env_vars", "go_wrapper_named_path_flags")

# Provider wrapping packages used for linking.
GoPkgLinkInfo = provider(
    fields = {
        "pkgs": provider_field(typing.Any, default = None),  # {str: "artifact"}
    }
)

GoBuildMode = enum(
    "exe",  # non-pic executable
    "pie",  # pic executable
    "c_shared",  # pic C-shared library
    "c_archive",  # pic C-static library
)

def _build_mode_param(mode: GoBuildMode) -> str:
    if mode == GoBuildMode("exe"):
        return "exe"
    if mode == GoBuildMode("pie"):
        return "pie"
    if mode == GoBuildMode("c_shared"):
        return "c-shared"
    if mode == GoBuildMode("c_archive"):
        return "c-archive"
    fail("unexpected: {}", mode)

def get_inherited_link_pkgs(deps: list[Dependency]) -> dict[str, GoPkg]:
    return merge_pkgs([d[GoPkgLinkInfo].pkgs for d in deps if GoPkgLinkInfo in d])

# TODO(cjhopman): Is link_style a LibOutputStyle or a LinkStrategy here? Based
# on returning an empty thing for link_style != shared, it seems likely its
# intended to be LibOutputStyle, but it's called in places that are passing what
# appears to be a LinkStrategy.
def _process_shared_dependencies(ctx: AnalysisContext, artifact: Artifact, deps: list[Dependency], link_style: LinkStyle) -> ExecutableSharedLibArguments:
    """
    Provides files and linker args needed to for binaries with shared library linkage.
    - the runtime files needed to run binary linked with shared libraries
    - linker arguments for shared libraries
    """
    if link_style != LinkStyle("shared"):
        return ExecutableSharedLibArguments()

    shlib_info = merge_shared_libraries(
        ctx.actions,
        deps = filter_and_map_idx(SharedLibraryInfo, deps),
    )
    shared_libs = traverse_shared_library_info(shlib_info, transformation_provider = None)

    return executable_shared_lib_arguments(
        ctx,
        ctx.attrs._cxx_toolchain[CxxToolchainInfo],
        artifact,
        shared_libs,
    )

def link(
    ctx: AnalysisContext,
    main: GoPkg,
    cgo_enabled: bool,
    pkgs: dict[str, GoPkg] = {},
    deps: list[Dependency] = [],
    build_mode: GoBuildMode = GoBuildMode("exe"),
    link_mode: [str, None] = None,
    link_style: LinkStyle = LinkStyle("static"),
    linker_flags: list[typing.Any] = [],
    external_linker_flags: list[typing.Any] = [],
):
    go_toolchain = ctx.attrs._go_toolchain[GoToolchainInfo]

    if not cgo_enabled and (go_toolchain.asan or go_toolchain.race):
        fail("`race=True` and `asan=True` are only supported when `cgo_enabled=True`")

    if go_toolchain.env_go_os == "windows":
        executable_extension = ".exe"
        shared_extension = ".dll"
        archive_extension = ".lib"
    else:
        executable_extension = ""
        shared_extension = ".so"
        archive_extension = ".a"

    if build_mode == GoBuildMode("c_shared"):
        file_extension = shared_extension
        use_shared_code = True  # PIC
        link_style = LinkStyle("shared")
    elif build_mode == GoBuildMode("c_archive"):
        file_extension = archive_extension
        use_shared_code = True  # PIC
        link_style = LinkStyle("static_pic")
    elif build_mode == GoBuildMode("pie"):
        file_extension = executable_extension
        use_shared_code = True  # PIC
        link_style = LinkStyle("static_pic")
    else:  # GoBuildMode("exe")
        file_extension = executable_extension
        use_shared_code = False  # non-PIC
    final_output_name = ctx.label.name + file_extension
    output = ctx.actions.declare_output(ctx.label.name + "-tmp" + file_extension, has_content_based_path = True)

    # Every ELF exe or pie link gets a content-hash NT_GNU_BUILD_ID note.
    # Analysis cannot read the linked output. The link therefore reserves a
    # zeroed 20-byte note (-B 0x00..00), and after the link the wrapper
    # writes the output's sha256 into it. The wrapper rewrites only an
    # all-zero descriptor, and a descriptor an external linker set stays as
    # written.
    elf_go_os = ["linux", "android", "freebsd", "netbsd", "openbsd", "dragonfly", "illumos", "solaris"]
    emit_build_id = build_mode in [GoBuildMode("exe"), GoBuildMode("pie")] and go_toolchain.env_go_os in elf_go_os

    buildid_tool = go_toolchain.buildid

    wrapper, tools = go_wrapper_action_id_cmd(ctx.actions, go_toolchain, go_toolchain.linker)
    if emit_build_id:
        wrapper.add("--gnu-build-id")

    cmd = cmd_args()
    cmd.add(go_toolchain.linker_flags)

    cmd.add("-buildmode=" + _build_mode_param(build_mode))
    if emit_build_id:
        cmd.add("-B", "0x" + "00" * 20)  # reserve a 20-byte NT_GNU_BUILD_ID slot in PT_NOTE

    if go_toolchain.race:
        cmd.add("-race")

    if go_toolchain.asan:
        cmd.add("-asan")

    # Add inherited Go pkgs to library search path.
    all_pkgs = merge_pkgs([
        pkgs,
        get_inherited_link_pkgs(deps),
    ])

    identifier_prefix = ctx.label.name + "_" + _build_mode_param(build_mode)

    go_stdlib = ctx.attrs._go_stdlib[GoStdlib]

    executable_args = _process_shared_dependencies(ctx, output, deps, link_style)

    if link_mode == None:
        if build_mode == GoBuildMode("c_shared"):
            link_mode = "external"
        if build_mode == GoBuildMode("c_archive"):
            link_mode = "external"

    if link_mode != None:
        cmd.add("-linkmode", link_mode)

    linker_wrapper = None
    cxx_toolchain_available = CxxToolchainInfo in ctx.attrs._cxx_toolchain
    if cxx_toolchain_available:
        cxx_toolchain = ctx.attrs._cxx_toolchain[CxxToolchainInfo]
        is_win = ctx.attrs._exec_os_type[OsLookup].os == Os("windows")

        # Gather external link args from deps.
        ext_links = get_link_args_for_strategy(
            ctx.actions,
            ctx.label,
            cxx_toolchain.linker_info,
            cxx_inherited_link_info(deps),
            to_link_strategy(link_style),
            prefer_stripped = False,
            transformation_spec_context = None,
        )
        ext_link_args_output = make_link_args(
            ctx,
            ctx.actions,
            cxx_toolchain,
            [ext_links],
        )
        ext_link_args = cmd_args(hidden = ext_link_args_output.hidden, quote = "shell")

        # The external linker and its files stay out of the action ID, as
        # they stay out of cmd/go's.
        #
        # Toolchain linker_flags must precede the objects, not go via cmd/link's -extldflags (which
        # it emits last): otherwise -Wl,-Bsymbolic-functions overrides cmd/link's own -Wl,-Bsymbolic
        # for c-shared, leaving runtime cgo data symbols preemptible and breaking the link.
        ext_link_args.add(tools.tag_artifacts(cxx_toolchain.linker_info.linker_flags))
        ext_link_args.add(executable_args.extra_link_args)
        ext_link_args.add(external_linker_flags)
        ext_link_args.add(ext_link_args_output.link_args)

        if build_mode == GoBuildMode("c_shared") and go_toolchain.env_go_os != "windows":
            soname = get_default_shared_library_name(cxx_toolchain.linker_info, ctx.label)
            soname_flags = get_shared_library_name_linker_flags(cxx_toolchain.linker_info.type, soname)
            ext_link_args.add(soname_flags)
            ext_link_args.add(tools.tag_artifacts(cmd_args(cxx_toolchain.linker_info.shared_dep_runtime_ld_flags or [])))

        # Delegate to C++ linker...
        # TODO: It feels a bit inefficient to generate a wrapper file for every
        # link.  Is there some way to etract the first arg of `RunInfo`?  Or maybe
        # we can generate the platform-specific stuff once and re-use?
        ext_link_argfile, _ = ctx.actions.write(
            output.short_path + ".go_ext_link_argsfile",
            ext_link_args,
            allow_args = True,
            has_content_based_path = True,
        )
        cxx_link_cmd = cmd_args(
            [
                cxx_toolchain.linker_info.linker,
                cmd_args(ext_link_argfile, format = "@{}"),
                "%*" if is_win else '"$@"',
            ],
            delimiter = " ",
        )
        linker_wrapper, _ = ctx.actions.write(
            "__{}_cxx_link_wrapper__.{}".format(identifier_prefix, "bat" if is_win else "sh"),
            ([] if is_win else ["#!/bin/sh"]) + [cxx_link_cmd],
            allow_args = True,
            is_executable = True,
            has_content_based_path = True,
        )
        cmd.add("-extld", tools.tag_artifacts(linker_wrapper), cmd_args(hidden = [tools.tag_artifacts(cxx_toolchain.linker_info.linker), ext_link_argfile, ext_link_args, ext_link_args_output.hidden]))
        # Kept here (not in the argfile) because these carry libraries (-lc, -ldl, ...) that must
        # follow the objects, and cmd/link emits -extldflags last.
        cmd.add(
            "-extldflags",
            cmd_args(
                go_toolchain.external_linker_flags,
                delimiter = " ",
                quote = "shell",
            ),
        )

    cmd.add(linker_flags)

    env = get_toolchain_env_vars(go_toolchain)

    ctx.actions.dynamic_output_new(
        _link(
            go_stdlib_value = go_stdlib.dynamic_value,
            env_vars = env,
            wrapper = wrapper,
            link_args = cmd,
            main_pkg = main,
            deps_pkgs = all_pkgs,
            shared = use_shared_code,
            build_mode = build_mode,
            buildid_tool = buildid_tool,
            tools = tools,
            extld = linker_wrapper,
            identifier = identifier_prefix,
            out = output.as_output(),
            allow_cache_upload = go_toolchain.allow_cache_upload,
        )
    )

    # Stamp only executable targets. An internal link never runs the ld
    # wrapper, so there is no fb_build_info placeholder and the stamper adds
    # the section; an external link runs the wrapper, which reserves the
    # placeholder when the rule stamps.
    if build_mode in [GoBuildMode("exe"), GoBuildMode("pie")]:
        output = stamp_build_info(ctx, output, has_content_based_path = True)

    final_output = ctx.actions.copy_file(final_output_name, output, has_content_based_path = False)

    return (final_output, executable_args.runtime_files, executable_args.external_debug_info)

def _link_impl(
    actions: AnalysisActions,
    go_stdlib_value: ResolvedDynamicValue,
    env_vars: dict[str, str | cmd_args | Artifact],
    wrapper: cmd_args,
    link_args: cmd_args,
    main_pkg: GoPkg,
    deps_pkgs: dict[str, GoPkg],
    shared: bool,
    build_mode: GoBuildMode,
    buildid_tool: RunInfo | None,
    tools: ArtifactTag,
    extld: Artifact | None,
    identifier: str,
    out: OutputArtifact,
    allow_cache_upload: bool | None,
) -> list[Provider]:
    go_stdlib_value = go_stdlib_value.providers[GoStdlibDynamicValue]

    deps = merge_pkgs([go_stdlib_value.pkgs, deps_pkgs])
    importcfg = make_link_importcfg(actions, deps, shared)
    main_pkg_o = main_pkg.archive_file_shared if shared else main_pkg.archive_file
    main_pkg_x = main_pkg.export_file_shared if shared else main_pkg.export_file

    buildid_flags = [
        ["--buildid-tool", tools.tag_artifacts(buildid_tool)],
        ["--main-export", main_pkg_x],
        # A c-archive keeps the action ID in the content ID's place. `go tool
        # buildid -w` reads a file's build ID before it writes the content ID,
        # and it cannot read an ar archive of host objects.
        ["--write-content-id"] if build_mode != GoBuildMode("c_archive") else [],
    ] if buildid_tool else []

    # The paths of the target's own artifacts contain the target's name. The
    # external linker script contains the C linker's path on the build
    # machine, and the script's path contains the hash of that content.
    named_paths = go_wrapper_named_path_flags({
        "extld": tools.tag_artifacts(extld) if extld else None,
        "importcfg": importcfg,
        "main": main_pkg_o,
    })

    cmd = [
        wrapper,
        buildid_flags,
        named_paths,
        "--",
        link_args,
        ["-importcfg", importcfg],
        ["-o", out],
        main_pkg_o,
    ]
    actions.run(
        cmd,
        env = env_vars,
        category = "go_link",
        identifier = identifier,
        allow_cache_upload = allow_cache_upload,
        metadata_env_var = ACTION_METADATA_ENV,
        metadata_path = "action_metadata.json",
        incremental_metadata_ignore_tags = [tools],
    )
    return []

_link = dynamic_actions(
    impl = _link_impl,
    # @unsorted-dict-items
    attrs = {
        "go_stdlib_value": dynattrs.dynamic_value(),  # GoStdlibDynamicValue
        "env_vars": dynattrs.value(dict[str, str | cmd_args | Artifact]),
        "wrapper": dynattrs.value(cmd_args),
        "link_args": dynattrs.value(cmd_args),
        "main_pkg": dynattrs.value(GoPkg),
        "deps_pkgs": dynattrs.value(dict[str, GoPkg]),
        "shared": dynattrs.value(bool),
        "build_mode": dynattrs.value(GoBuildMode),
        "buildid_tool": dynattrs.value(RunInfo | None),
        "tools": dynattrs.value(ArtifactTag),
        "extld": dynattrs.value(Artifact | None),
        "identifier": dynattrs.value(str),
        "out": dynattrs.output(),
        "allow_cache_upload": dynattrs.value(bool | None),
    },
)
