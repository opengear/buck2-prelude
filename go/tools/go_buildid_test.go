/*
 * Copyright (c) Meta Platforms, Inc. and affiliates.
 *
 * This source code is dual-licensed under either the MIT license found in the
 * LICENSE-MIT file in the root directory of this source tree or the Apache
 * License, Version 2.0 found in the LICENSE-APACHE file in the root directory
 * of this source tree. You may select, at your option, one of the
 * above-listed licenses.
 */

package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func writeTempFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// sourceEntry is the action metadata entry of one Go source file.
var sourceEntry = actionMetadataEntry{Path: "pkg/a.go", Digest: "8be2d730:2048"}

func writeMetadata(t *testing.T, entries ...actionMetadataEntry) string {
	t.Helper()
	data, err := json.Marshal(actionMetadata{Version: actionMetadataVersion, Digests: entries})
	if err != nil {
		t.Fatal(err)
	}
	return writeTempFile(t, "metadata.json", data)
}

func TestActionID(t *testing.T) {
	const metadata = `{"version": 1, "digests": [
		{"path": "pkg/b.go", "digest": "c05d61fe:913"},
		{"path": "pkg/a.go", "digest": "8be2d730:2048"}]}`
	const reordered = `{"version": 1, "digests": [
		{"path": "other/a.go", "digest": "8be2d730:2048"},
		{"path": "other/b.go", "digest": "c05d61fe:913"}]}`
	args := []string{"-p", "example.com/pkg", "-o", "pkg.a", "pkg/a.go"}
	env := map[string]string{"GOOS": "linux", "GOARCH": "arm64"}
	with := func(key, value string) map[string]string {
		e := map[string]string{key: value}
		for k, v := range env {
			e[k] = v
		}
		return e
	}
	const tool = "compile version go1.27.3"
	// Each want is the first 15 bytes, in URL-safe base64, of the SHA-256 of
	// these lines:
	//   - `tool "<tool>"`;
	//   - `cc "<ccID>"`, when ccID is set;
	//   - `input "<digest>"`, in sorted order;
	//   - `arg "<arg>"`, in order, with each -o value emptied;
	//   - `env KEY="<value>"` for each set goBuildEnv variable, in goBuildEnv
	//     order.
	for _, tc := range []struct {
		name     string
		metadata string
		args     []string
		env      map[string]string
		ccID     string
		want     string
	}{
		{"base", metadata, args, env, "", "aI4nk4fxgie2vXU4BymD"},
		{"digests reordered under other paths", reordered, args, env, "", "aI4nk4fxgie2vXU4BymD"},
		{"variables outside goBuildEnv", metadata, args, with("GOROOT", "/worker/goroot"), "", "aI4nk4fxgie2vXU4BymD"},
		{"-o value attached", metadata, []string{"-p", "example.com/pkg", "-o=pkg.a", "pkg/a.go"}, env, "", "J6yu0JCJ0YB7YXYrOGgZ"},
		{"added argument", metadata, append(slices.Clone(args), "-race"), env, "", "7hgmtAeQj8FiUp8eWsur"},
		{"added GOAMD64", metadata, args, with("GOAMD64", "v3"), "", "2gmTwSuzOBGLO9QKOb5z"},
		{"added GODEBUG", metadata, args, with("GODEBUG", "asynctimerchan=1"), "", "Y_MLfB174lmoxkcTaa93"},
		{
			"digest moved into the arguments",
			`{"version": 1, "digests": [{"path": "pkg/b.go", "digest": "c05d61fe:913"}]}`,
			append([]string{"8be2d730:2048"}, args...),
			env,
			"",
			"dH2AyRqDnHPUIseA_rgq",
		},
		{"added CC ID", metadata, args, env, "clang version 21.1.8", "ECJM1COFzB-B2ussHiuT"},
	} {
		got, err := actionID(tc.args, buildIDInputs{
			MetadataPath: writeTempFile(t, "metadata.json", []byte(tc.metadata)),
			Env:          tc.env,
			ToolID:       tool,
			CCID:         tc.ccID,
		})
		if err != nil || got != tc.want {
			t.Errorf("%s: actionID = %q, %v; want %q, nil", tc.name, got, err, tc.want)
		}
	}
}

// When two link commands differ only in the -o path, in any of its flag
// forms, actionID returns the same ID for both; a change to any other
// argument changes it.
func TestActionIDLeavesOutTheOutputPath(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	env := map[string]string{"GOOS": "linux"}
	for _, tc := range []struct {
		name     string
		a, b     []string
		wantSame bool
	}{
		{"-o V", []string{"-p", "main", "-o", "out/a/prog", "main.a"}, []string{"-p", "main", "-o", "out/bb/prog", "main.a"}, true},
		{"-o=V", []string{"-p", "main", "-o=out/a/prog", "main.a"}, []string{"-p", "main", "-o=out/bb/prog", "main.a"}, true},
		{"--o V", []string{"-p", "main", "--o", "out/a/prog", "main.a"}, []string{"-p", "main", "--o", "out/bb/prog", "main.a"}, true},
		{"second of two -o", []string{"-p", "main", "-o", "stray", "-o", "out/a/prog", "main.a"}, []string{"-p", "main", "-o", "stray", "-o", "out/bb/prog", "main.a"}, true},
		{"first of two -o", []string{"-p", "main", "-o", "stray/a", "-o", "prog", "main.a"}, []string{"-p", "main", "-o", "stray/bb", "-o", "prog", "main.a"}, true},
		{"changed -p", []string{"-p", "main", "-o", "prog", "main.a"}, []string{"-p", "other", "-o", "prog", "main.a"}, false},
		{"changed source", []string{"-p", "main", "-o", "prog", "main.a"}, []string{"-p", "main", "-o", "prog", "other.a"}, false},
	} {
		a, err := actionID(tc.a, buildIDInputs{MetadataPath: metadata, Env: env})
		if err != nil {
			t.Fatalf("%s: actionID(%q) = %v", tc.name, tc.a, err)
		}
		b, err := actionID(tc.b, buildIDInputs{MetadataPath: metadata, Env: env})
		if err != nil {
			t.Fatalf("%s: actionID(%q) = %v", tc.name, tc.b, err)
		}
		if (a == b) != tc.wantSame {
			t.Errorf("%s: actionID(%q) = %q and actionID(%q) = %q; want equal %t", tc.name, tc.a, a, tc.b, b, tc.wantSame)
		}
	}
}

func TestActionIDRejectsUnreadableMetadata(t *testing.T) {
	for _, tc := range []struct {
		name string
		path func(t *testing.T) string
	}{
		{"missing file", func(t *testing.T) string { return filepath.Join(t.TempDir(), "metadata.json") }},
		{"truncated JSON", func(t *testing.T) string {
			return writeTempFile(t, "metadata.json", []byte(`{"version": 1, "digests": [`))
		}},
		{"version 2", func(t *testing.T) string {
			return writeTempFile(t, "metadata.json", []byte(`{"version": 2, "digests": []}`))
		}},
		{"absent version", func(t *testing.T) string { return writeTempFile(t, "metadata.json", []byte(`{"digests": []}`)) }},
	} {
		if id, err := actionID(nil, buildIDInputs{MetadataPath: tc.path(t)}); err == nil {
			t.Errorf("%s: actionID = %q, nil; want an error", tc.name, id)
		}
	}
}

func TestActionIDHashesHashEnvVariables(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	args := []string{"-o", "out", "./cmd"}
	hashEnv := []string{"CC", "CGO_CFLAGS"}
	env := map[string]string{"GOOS": "linux", "CC": "%cwd%/cc", "CGO_CFLAGS": "-I%cwd%/include"}
	with := func(key, value string) map[string]string {
		e := maps.Clone(env)
		e[key] = value
		return e
	}
	base, err := actionID(args, buildIDInputs{MetadataPath: metadata, Env: env, HashEnv: hashEnv})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		env      map[string]string
		hashEnv  []string
		wantSame bool
	}{
		{"changed CC value", with("CC", "%cwd%/clang"), hashEnv, false},
		{"CC set to the empty string", with("CC", ""), hashEnv, false},
		{"names in another order", env, []string{"CGO_CFLAGS", "CC"}, true},
		{"added variable outside hashEnv", with("CGO_LDFLAGS", "-L%cwd%/lib"), hashEnv, true},
	} {
		got, err := actionID(args, buildIDInputs{MetadataPath: metadata, Env: tc.env, HashEnv: tc.hashEnv})
		if err != nil || (got == base) != tc.wantSame {
			t.Errorf("%s: actionID = %q, %v; base ID %q, want same %v", tc.name, got, err, base, tc.wantSame)
		}
	}
}

func TestActionIDRejectsAnUnsetHashEnvVariable(t *testing.T) {
	env := map[string]string{"GOOS": "linux", "CC": "%cwd%/cc"}
	id, err := actionID(nil, buildIDInputs{MetadataPath: writeMetadata(t, sourceEntry), Env: env, HashEnv: []string{"CC", "CGO_CFLAGS"}})
	var unset *unsetHashEnvError
	if !errors.As(err, &unset) || unset.Name != "CGO_CFLAGS" {
		t.Errorf("actionID = %q, %v; want an *unsetHashEnvError naming CGO_CFLAGS", id, err)
	}
}

func mustActionID(t *testing.T, args []string, inputs buildIDInputs) string {
	t.Helper()
	id, err := actionID(args, inputs)
	if err != nil {
		t.Fatalf("actionID(%q, %+v) = %v", args, inputs, err)
	}
	return id
}

// buildMachine holds the content-hashed paths that an action receives on
// one build machine.
type buildMachine struct {
	goroot string
	cc     string
	// src is the path of an input outside every named path.
	src string
}

var (
	arm64Machine = buildMachine{
		goroot: "buck-out/v2/art/toolchains/__goroot__/0e427587a8bb4dc1/goroot",
		cc:     "buck-out/v2/art/toolchains/__cxx__/643df2ddb36dde50/clang.sh",
		src:    "buck-out/v2/art/root/73988b52c54e92ce/program-source",
	}
	x86_64Machine = buildMachine{
		goroot: "buck-out/v2/art/toolchains/__goroot__/8f8cde7e9eca7e2a/goroot",
		cc:     "buck-out/v2/art/toolchains/__cxx__/1d2e3f4a/clang.sh",
		src:    "buck-out/v2/art/root/6c623fb9c81d2d1f/program-source",
	}
)

// When an argument or a hashed environment value holds a named path,
// actionID hashes the path's name in place of the path. The path must end
// the value or precede a character outside [A-Za-z0-9._+-]. Both build
// machines then compute one ID.
func TestActionIDSubstitutesNamedPaths(t *testing.T) {
	writeArgsFile := func(lines ...string) string {
		return writeTempFile(t, "args", []byte(strings.Join(lines, "\n")+"\n"))
	}
	for _, tc := range []struct {
		name     string
		args     func(m buildMachine) []string
		env      func(m buildMachine) map[string]string
		wantSame bool
	}{
		{
			name:     "GOROOT before / in an -I value",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "/pkg/include"} },
			wantSame: true,
		},
		{
			name:     "GOROOT at the end of an argument",
			args:     func(m buildMachine) []string { return []string{"-C", m.goroot} },
			wantSame: true,
		},
		{
			name:     "GOROOT before = in an argument",
			args:     func(m buildMachine) []string { return []string{"-ffile-prefix-map=" + m.goroot + "=."} },
			wantSame: true,
		},
		{
			name: "cc path before a space in a hashed variable",
			env: func(m buildMachine) map[string]string {
				return map[string]string{"CC": "%cwd%/" + m.cc + " -ffile-prefix-map=%cwd%=."}
			},
			wantSame: true,
		},
		{
			name: "GOROOT before : in a hashed variable",
			env: func(m buildMachine) map[string]string {
				return map[string]string{"PKG_CONFIG_PATH": "%cwd%/" + m.goroot + ":/usr/lib/pkgconfig"}
			},
			wantSame: true,
		},
		{
			name: "GOROOT named twice in a hashed variable",
			env: func(m buildMachine) map[string]string {
				return map[string]string{"CGO_CFLAGS": "-I" + m.goroot + "/a -I" + m.goroot + "/b"}
			},
			wantSame: true,
		},
		{
			name: "GOROOT inside an argument file",
			args: func(m buildMachine) []string {
				return []string{"@" + writeArgsFile("-I", m.goroot+"/pkg/include", "main.go")}
			},
			wantSame: true,
		},
		{
			name:     "GOROOT followed by a digit",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "2/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by a dot",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + ".bak/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by a lowercase letter",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "x/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by an uppercase letter",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "X/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by an underscore",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "_old/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by a plus sign",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "+race/include"} },
			wantSame: false,
		},
		{
			name:     "GOROOT followed by a hyphen",
			args:     func(m buildMachine) []string { return []string{"-I" + m.goroot + "-old/include"} },
			wantSame: false,
		},
		{
			name:     "path outside every named path",
			args:     func(m buildMachine) []string { return []string{"-C", m.src} },
			wantSame: false,
		},
	} {
		idOn := func(m buildMachine) string {
			env := map[string]string{"GOOS": "linux"}
			var hashEnv []string
			if tc.env != nil {
				for key, value := range tc.env(m) {
					env[key] = value
					hashEnv = append(hashEnv, key)
				}
			}
			var args []string
			if tc.args != nil {
				args = tc.args(m)
			}
			return mustActionID(t, args, buildIDInputs{
				MetadataPath: writeMetadata(t, sourceEntry),
				Env:          env,
				HashEnv:      hashEnv,
				NamedPaths:   []namedPath{{Name: "cc", Path: m.cc}, {Name: "GOROOT", Path: m.goroot}},
			})
		}
		arm64, x86_64 := idOn(arm64Machine), idOn(x86_64Machine)
		if (arm64 == x86_64) != tc.wantSame {
			t.Errorf("%s: actionID = %q on arm64 and %q on x86_64, want same %t", tc.name, arm64, x86_64, tc.wantSame)
		}
	}
}

func TestActionIDKeepsDigestsUnderANamedPath(t *testing.T) {
	idFor := func(src, digest string) string {
		return mustActionID(t, []string{"-C", src, "build"}, buildIDInputs{
			MetadataPath: writeMetadata(t, actionMetadataEntry{src + "/main.go", digest}),
			NamedPaths:   []namedPath{{Name: "src", Path: src}},
		})
	}
	base := idFor(arm64Machine.src, "8be2d730:2048")
	if moved := idFor(x86_64Machine.src, "8be2d730:2048"); moved != base {
		t.Errorf("source under another path with the same digest: actionID = %q, want %q", moved, base)
	}
	if changed := idFor(arm64Machine.src, "c05d61fe:2048"); changed == base {
		t.Errorf("source with another digest: actionID = %q, the same as before the change", changed)
	}
}

// When two named paths both match, actionID substitutes the longer path's
// name, whichever path the inputs list first.
func TestActionIDSubstitutesTheLongestNamedPathFirst(t *testing.T) {
	const compileUnder = "/pkg/tool/linux_arm64/compile"
	idOn := func(goroot, compile string, paths []namedPath) string {
		return mustActionID(t, []string{compile, "-p", "main"}, buildIDInputs{
			MetadataPath: writeMetadata(t, sourceEntry),
			NamedPaths:   append([]namedPath{{Name: "GOROOT", Path: goroot}}, paths...),
		})
	}
	// On the x86_64 machine the compile path is outside the GOROOT, and only
	// the named path `compile` matches that argument.
	elsewhere := "buck-out/v2/art/toolchains/__compile__/5f5f5f5f/compile"
	want := idOn(x86_64Machine.goroot, elsewhere, []namedPath{
		{Name: "compile", Path: elsewhere},
		{Name: "go_tool", Path: x86_64Machine.goroot + "/pkg/tool"},
	})
	compile := arm64Machine.goroot + compileUnder
	goTool := arm64Machine.goroot + "/pkg/tool"
	for _, tc := range []struct {
		name  string
		paths []namedPath
	}{
		{"compile declared first", []namedPath{{Name: "compile", Path: compile}, {Name: "go_tool", Path: goTool}}},
		{"compile declared last", []namedPath{{Name: "go_tool", Path: goTool}, {Name: "compile", Path: compile}}},
	} {
		if got := idOn(arm64Machine.goroot, compile, tc.paths); got != want {
			t.Errorf("%s: actionID = %q with compile under the GOROOT, %q with compile outside it; want them equal", tc.name, got, want)
		}
	}
}

func TestActionIDHashesAnArgsFileAsItsLines(t *testing.T) {
	argsFile := func(lines ...string) string {
		return writeTempFile(t, "srcs.args", []byte(strings.Join(lines, "\n")+"\n"))
	}
	lines := []string{"-o", "out/a/pkg.a", "pkg/a.go"}
	inline := mustActionID(t, append([]string{"-p", "pkg"}, lines...), buildIDInputs{MetadataPath: writeMetadata(t, sourceEntry)})
	for _, tc := range []struct {
		name     string
		lines    []string
		digest   string
		wantSame bool
	}{
		{"argument file", lines, "f1f1f1f1:64", true},
		{"argument file with another digest", lines, "f2f2f2f2:64", true},
		{"argument file with another -o value", []string{"-o", "out/bb/pkg.a", "pkg/a.go"}, "f3f3f3f3:64", true},
		{"argument file with another source", []string{"-o", "out/a/pkg.a", "pkg/c.go"}, "f4f4f4f4:64", false},
	} {
		file := argsFile(tc.lines...)
		got := mustActionID(t, []string{"-p", "pkg", "@" + file}, buildIDInputs{
			MetadataPath: writeMetadata(t, sourceEntry, actionMetadataEntry{file, tc.digest}),
		})
		if (got == inline) != tc.wantSame {
			t.Errorf("%s: actionID = %q; with the lines %q inline it is %q, want same %t", tc.name, got, lines, inline, tc.wantSame)
		}
	}
}

func TestActionIDRejectsAMissingArgsFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "srcs.args")
	id, err := actionID([]string{"@" + missing}, buildIDInputs{MetadataPath: writeMetadata(t, sourceEntry)})
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, fs.ErrNotExist) || pathErr.Path != missing {
		t.Errorf("actionID = %q, %v; want an *fs.PathError for %q that wraps fs.ErrNotExist", id, err, missing)
	}
}

func TestLoadArgs(t *testing.T) {
	wrapperFile := writeTempFile(t, "wrapper.args", []byte("--go\ncompile\n"))
	// The tool's argument file does not exist, so loadArgs fails if it
	// reads it.
	toolFile := filepath.Join(t.TempDir(), "srcs.args")
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{
			"argument file before --",
			[]string{"go_wrapper", "@" + wrapperFile, "--", "-p", "main"},
			[]string{"go_wrapper", "--go", "compile", "--", "-p", "main"},
		},
		{
			"argument file after --",
			[]string{"go_wrapper", "--go", "compile", "--", "-p", "main", "@" + toolFile},
			[]string{"go_wrapper", "--go", "compile", "--", "-p", "main", "@" + toolFile},
		},
		{
			"argument file without --",
			[]string{"go_wrapper", "@" + wrapperFile, "version"},
			[]string{"go_wrapper", "--go", "compile", "version"},
		},
	} {
		got, err := loadArgs(tc.args)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: loadArgs = %q, %v; want %q, nil", tc.name, got, err, tc.want)
		}
	}
}

func TestLoadArgsReportsAMissingArgsFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "wrapper.args")
	args, err := loadArgs([]string{"go_wrapper", "@" + missing, "--", "version"})
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, fs.ErrNotExist) || pathErr.Path != missing {
		t.Errorf("loadArgs = %q, %v; want an *fs.PathError for %q that wraps fs.ErrNotExist", args, err, missing)
	}
}

// When a tool's arguments hold an @file argument, loadArgs passes it
// through as written, and actionID hashes the file's lines in place of its
// digest.
func TestToolArgsFileReachesTheActionIDAsItsLines(t *testing.T) {
	file := writeTempFile(t, "srcs.args", []byte("pkg/a.go\npkg/b.go\n"))
	args, err := loadArgs([]string{"go_wrapper", "--go", "compile", "--", "-p", "pkg", "@" + file})
	if err != nil {
		t.Fatal(err)
	}
	tool := args[slices.Index(args, "--")+1:]
	if want := []string{"-p", "pkg", "@" + file}; !slices.Equal(tool, want) {
		t.Fatalf("tool arguments after loadArgs = %q, want %q", tool, want)
	}
	idFor := func(digest string) string {
		return mustActionID(t, tool, buildIDInputs{MetadataPath: writeMetadata(t, actionMetadataEntry{file, digest})})
	}
	inline := mustActionID(t, []string{"-p", "pkg", "pkg/a.go", "pkg/b.go"}, buildIDInputs{MetadataPath: writeMetadata(t)})
	for _, digest := range []string{"f1f1f1f1:18", "f2f2f2f2:18"} {
		if got := idFor(digest); got != inline {
			t.Errorf("argument file with digest %q: actionID = %q, want %q, the ID of its lines inline", digest, got, inline)
		}
	}
}

// embeddedFile is one file an embedcfg embeds, with the digest of its
// metadata entry.
type embeddedFile struct {
	name, digest string
}

// When an embedcfg lists the embedded files under the target's own
// directory, actionID hashes the embedcfg's text with that directory
// replaced by $embed_srcs. It hashes the embedded files' digests and leaves
// out the embedcfg's digest.
func TestActionIDHashesATextInputByItsText(t *testing.T) {
	idFor := func(target, cfgDigest string, files ...embeddedFile) string {
		dir := "buck-out/v2/art/root/" + target + "/__embed_srcs_dir__"
		patterns := make(map[string][]string, len(files))
		paths := make(map[string]string, len(files))
		entries := make([]actionMetadataEntry, 0, len(files)+1)
		for _, f := range files {
			patterns[f.name] = []string{f.name}
			paths[f.name] = dir + "/" + f.name
			entries = append(entries, actionMetadataEntry{dir + "/" + f.name, f.digest})
		}
		data, err := json.Marshal(struct {
			Patterns map[string][]string
			Files    map[string]string
		}{patterns, paths})
		if err != nil {
			t.Fatal(err)
		}
		cfg := writeTempFile(t, "embedcfg", data)
		entries = append(entries, actionMetadataEntry{cfg, cfgDigest})
		return mustActionID(t, []string{"-embedcfg", cfg}, buildIDInputs{
			MetadataPath:     writeMetadata(t, entries...),
			NamedPaths:       []namedPath{{Name: "embedcfg", Path: cfg}, {Name: "embed_srcs", Path: dir}},
			HashedTextInputs: []string{cfg},
		})
	}
	base := idFor("__go-binary-on-arm64__", "a4a67e6f:246", embeddedFile{"greeting.txt", "8be2d730:30"})
	for _, tc := range []struct {
		name     string
		id       string
		wantSame bool
	}{
		{"embedcfg under another target", idFor("__go-binary-on-x86_64__", "41126e96:247", embeddedFile{"greeting.txt", "8be2d730:30"}), true},
		{"embedded file with another digest", idFor("__go-binary-on-arm64__", "a4a67e6f:246", embeddedFile{"greeting.txt", "c05d61fe:30"}), false},
		{"embedcfg listing another file", idFor("__go-binary-on-arm64__", "b5b5b5b5:246", embeddedFile{"farewell.txt", "8be2d730:30"}), false},
	} {
		if (tc.id == base) != tc.wantSame {
			t.Errorf("%s: actionID = %q, base ID %q, want same %t", tc.name, tc.id, base, tc.wantSame)
		}
	}

	// An embedcfg that lists two files repeats the embed_srcs path once per
	// file, and actionID substitutes each occurrence.
	twoFiles := []embeddedFile{{"greeting.txt", "8be2d730:30"}, {"farewell.txt", "c05d61fe:40"}}
	twoFileBase := idFor("__go-binary-on-arm64__", "a4a67e6f:246", twoFiles...)
	if got := idFor("__go-binary-on-x86_64__", "41126e96:247", twoFiles...); got != twoFileBase {
		t.Errorf("embedcfg listing two files, under another target: actionID = %q, want %q", got, twoFileBase)
	}
}

func TestActionIDRejectsAMissingHashedTextInput(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "embedcfg")
	id, err := actionID(nil, buildIDInputs{MetadataPath: writeMetadata(t, sourceEntry), HashedTextInputs: []string{missing}})
	var pathErr *fs.PathError
	if !errors.As(err, &pathErr) || !errors.Is(err, fs.ErrNotExist) || pathErr.Path != missing {
		t.Errorf("actionID = %q, %v; want an *fs.PathError for %q that wraps fs.ErrNotExist", id, err, missing)
	}
}

func TestActionIDHashesToolIDs(t *testing.T) {
	const release = "compile version go1.27.3"
	args := []string{"-o", "out", "./cmd"}
	metadata := writeMetadata(t, sourceEntry)
	base := mustActionID(t, args, buildIDInputs{MetadataPath: metadata, ToolID: release})
	for _, tc := range []struct {
		name   string
		inputs buildIDInputs
	}{
		{"another release", buildIDInputs{MetadataPath: metadata, ToolID: "compile version go1.27.4"}},
		{"an added CC ID", buildIDInputs{MetadataPath: metadata, ToolID: release, CCID: "clang version 21.1.8"}},
	} {
		if got := mustActionID(t, args, tc.inputs); got == base {
			t.Errorf("%s: actionID = %q, the same as with tool ID %q alone", tc.name, got, release)
		}
	}
}

func TestToolID(t *testing.T) {
	const contentID = "BBBBBBBBBBBBBBBBBBBB"
	for _, tc := range []struct {
		name   string
		stdout string
		want   string
	}{
		{"release line", "compile version go1.27.3\n", "compile version go1.27.3"},
		{"release line with experiments", "compile version go1.27.3 X:fieldtrack\n", "compile version go1.27.3 X:fieldtrack"},
		{"go env GOVERSION", "go1.27.3\n", "go1.27.3"},
		{"lines after the first", "go1.27.3\nsecond line\n", "go1.27.3"},
		{
			"devel line",
			"compile version devel go1.28-1a2b3c4d Tue Dec 1 00:00:00 2026 +0000 buildID=AAAAAAAAAAAAAAAAAAAA/" + contentID + "\n",
			contentID,
		},
	} {
		tool := newFakeTool(t, tc.stdout, 0)
		got, err := toolID(tool.Path, []string{"-V=full"}, nil)
		if err != nil || got != tc.want {
			t.Errorf("%s: toolID = %q, %v; want %q, nil", tc.name, got, err, tc.want)
		}
	}
}

func TestToolIDRunsTheToolWithTheGivenArgumentsAndEnvironment(t *testing.T) {
	t.Setenv("GO_WRAPPER_TEST_INHERITED", "1")
	tool := newFakeTool(t, "go1.27.3\n", 0)
	if _, err := toolID(tool.Path, []string{"env", "GOVERSION"}, []string{"GOROOT=/goroot"}); err != nil {
		t.Fatal(err)
	}
	if got, want := tool.Args(t), []string{"env", "GOVERSION"}; !slices.Equal(got, want) {
		t.Errorf("tool arguments = %q, want %q", got, want)
	}
	env := tool.Env(t)
	if got, inherited := slices.Contains(env, "GOROOT=/goroot"), slices.Contains(env, "GO_WRAPPER_TEST_INHERITED=1"); !got || inherited {
		t.Errorf("tool environment contains GOROOT=/goroot: %t, the test's GO_WRAPPER_TEST_INHERITED=1: %t; want true, false", got, inherited)
	}
}

func TestToolIDReportsAFailedRun(t *testing.T) {
	tool := newFakeTool(t, "", 3)
	id, err := toolID(tool.Path, []string{"-V=full"}, nil)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("toolID = %q, %v; want an error that wraps the exit status 3", id, err)
	}
}

func TestToolIDRejectsAnEmptyFirstLine(t *testing.T) {
	for _, stdout := range []string{"", "\nsecond line\n"} {
		tool := newFakeTool(t, stdout, 0)
		id, err := toolID(tool.Path, []string{"-V=full"}, nil)
		var empty *emptyFirstLineError
		if !errors.As(err, &empty) || empty.Program != tool.Path || !slices.Equal(empty.Args, []string{"-V=full"}) {
			t.Errorf("output %q: toolID = %q, %v; want an *emptyFirstLineError for %q with arguments [-V=full]", stdout, id, err, tool.Path)
		}
	}
}

func TestToolIDRejectsADevelLineWithoutAContentID(t *testing.T) {
	const devel = "go version devel go1.28-1a2b3c4d Tue Dec 1 00:00:00 2026 +0000"
	for _, tc := range []struct {
		name string
		line string
	}{
		{"without a buildID= field", devel},
		{"with an empty buildID= field", devel + " buildID="},
		{"with a buildID= field that ends in /", devel + " buildID=AAAAAAAAAAAAAAAAAAAA/"},
	} {
		tool := newFakeTool(t, tc.line+"\n", 0)
		id, err := toolID(tool.Path, []string{"env", "GOVERSION"}, nil)
		var lineErr *develVersionLineError
		if !errors.As(err, &lineErr) || lineErr.Tool != tool.Path || lineErr.Line != tc.line {
			t.Errorf("%s: toolID = %q, %v; want a *develVersionLineError for %q with line %q", tc.name, id, err, tool.Path, tc.line)
		}
	}
}

// When CC holds the compiler and its flags, ccID runs the first word, with
// %cwd% expanded, with the single argument --version. It returns the first
// line of that run's output.
func TestCCID(t *testing.T) {
	const version = "clang version 21.1.8 (https://github.com/llvm/llvm-project 1234abcd)"
	tool := newFakeTool(t, version+"\nTarget: aarch64-unknown-linux-musl\nThread model: posix\n", 0)
	cwd := filepath.Dir(tool.Path)
	got, err := ccID("%cwd%/tool -ffile-prefix-map=%cwd%=.", cwd, []string{"PROBE=1"})
	if err != nil || got != version {
		t.Errorf("ccID = %q, %v; want %q, nil", got, err, version)
	}
	if args, want := tool.Args(t), []string{"--version"}; !slices.Equal(args, want) {
		t.Errorf("compiler arguments = %q, want %q", args, want)
	}
	if !slices.Contains(tool.Env(t), "PROBE=1") {
		t.Errorf("compiler ran in an environment without PROBE=1")
	}
}

func TestCCIDReportsAFailedRun(t *testing.T) {
	tool := newFakeTool(t, "", 3)
	id, err := ccID(tool.Path, "/a", nil)
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("ccID = %q, %v; want an error that wraps the exit status 3", id, err)
	}
}

func TestCCIDRejectsABlankValue(t *testing.T) {
	id, err := ccID(" \t", "/a", nil)
	var blank *blankCCError
	if !errors.As(err, &blank) || blank.Value != " \t" {
		t.Errorf("ccID = %q, %v; want a *blankCCError for %q", id, err, " \t")
	}
}

func TestCCIDRejectsAnEmptyFirstLine(t *testing.T) {
	tool := newFakeTool(t, "", 0)
	id, err := ccID(tool.Path+" -O2", "/a", nil)
	var empty *emptyFirstLineError
	if !errors.As(err, &empty) || empty.Program != tool.Path || !slices.Equal(empty.Args, []string{"--version"}) {
		t.Errorf("ccID = %q, %v; want an *emptyFirstLineError for %q with arguments [--version]", id, err, tool.Path)
	}
}

func TestIdentifyTools(t *testing.T) {
	wrapped := newFakeTool(t, "compile version go1.27.3\n", 0)
	compiler := newFakeTool(t, "clang version 21.1.8\n", 0)
	cwd := filepath.Dir(compiler.Path)
	for _, tc := range []struct {
		name             string
		flags            buildIDFlags
		wantTool, wantCC string
	}{
		{"tool and C compiler", buildIDFlags{ToolIDArgs: []string{"-V=full"}, HashCC: ccVersionHashed}, "compile version go1.27.3", "clang version 21.1.8"},
		{"tool alone", buildIDFlags{ToolIDArgs: []string{"-V=full"}}, "compile version go1.27.3", ""},
		{"neither", buildIDFlags{}, "", ""},
	} {
		tool, cc, err := identifyTools(tc.flags, wrapped.Path, map[string]string{"CC": "%cwd%/tool -O2"}, cwd)
		if err != nil || tool != tc.wantTool || cc != tc.wantCC {
			t.Errorf("%s: identifyTools = %q, %q, %v; want %q, %q, nil", tc.name, tool, cc, err, tc.wantTool, tc.wantCC)
		}
	}
}

// When identifyTools runs the wrapped tool and the C compiler, both get the
// environment the wrapped tool runs in: the hashed variables, with %cwd%
// expanded.
func TestIdentifyToolsRunsBothProgramsInTheToolEnvironment(t *testing.T) {
	wrapped := newFakeTool(t, "compile version go1.27.3\n", 0)
	compiler := newFakeTool(t, "clang version 21.1.8\n", 0)
	cwd := filepath.Dir(compiler.Path)
	env := map[string]string{"CC": "%cwd%/tool", "CGO_CFLAGS": "-I%cwd%/include"}
	flags := buildIDFlags{HashEnv: []string{"CGO_CFLAGS"}, ToolIDArgs: []string{"-V=full"}, HashCC: ccVersionHashed}
	if _, _, err := identifyTools(flags, wrapped.Path, env, cwd); err != nil {
		t.Fatal(err)
	}
	want := "CGO_CFLAGS=-I" + cwd + "/include"
	for name, program := range map[string]fakeTool{"wrapped tool": wrapped, "C compiler": compiler} {
		if !slices.Contains(program.Env(t), want) {
			t.Errorf("%s ran in an environment without %q", name, want)
		}
	}
}

func TestIdentifyToolsReportsAFailedRun(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		toolStatus, compilerStatus int
		want                       int
	}{
		{"wrapped tool fails", 3, 0, 3},
		{"C compiler fails", 0, 4, 4},
	} {
		wrapped := newFakeTool(t, "compile version go1.27.3\n", tc.toolStatus)
		compiler := newFakeTool(t, "clang version 21.1.8\n", tc.compilerStatus)
		flags := buildIDFlags{ToolIDArgs: []string{"-V=full"}, HashCC: ccVersionHashed}
		tool, cc, err := identifyTools(flags, wrapped.Path, map[string]string{"CC": compiler.Path}, "/a")
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != tc.want {
			t.Errorf("%s: identifyTools = %q, %q, %v; want an error that wraps the exit status %d", tc.name, tool, cc, err, tc.want)
		}
	}
}

func TestIdentifyToolsRejectsAnUnsetCC(t *testing.T) {
	wrapped := newFakeTool(t, "compile version go1.27.3\n", 0)
	flags := buildIDFlags{ToolIDArgs: []string{"-V=full"}, HashCC: ccVersionHashed}
	tool, cc, err := identifyTools(flags, wrapped.Path, map[string]string{"CGO_CFLAGS": "-O2"}, "/a")
	if !errors.Is(err, errCCUnset) {
		t.Errorf("identifyTools = %q, %q, %v; want errCCUnset", tool, cc, err)
	}
}

func TestParseNamedPath(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  namedPath
	}{
		{"GOROOT=buck-out/goroot", namedPath{Name: "GOROOT", Path: "buck-out/goroot"}},
		{"map=buck-out/a=b", namedPath{Name: "map", Path: "buck-out/a=b"}},
	} {
		got, err := parseNamedPath(tc.value)
		if err != nil || got != tc.want {
			t.Errorf("parseNamedPath(%q) = %+v, %v; want %+v, nil", tc.value, got, err, tc.want)
		}
	}
}

func TestParseNamedPathRejectsAValueOutsideTheForm(t *testing.T) {
	for _, value := range []string{"buck-out/goroot", "=buck-out/goroot", "GOROOT=", ""} {
		got, err := parseNamedPath(value)
		var form *namedPathFormError
		if !errors.As(err, &form) || form.Value != value {
			t.Errorf("parseNamedPath(%q) = %+v, %v; want a *namedPathFormError for %q", value, got, err, value)
		}
	}
}

func TestToolArgs(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	args := []string{"-trimpath=%cwd%/pkg=>example.com/pkg;%cwd%=>", "-o", "pkg.a", "%cwd%/pkg/a.go"}
	env := map[string]string{"GOOS": "linux", "GOARCH": "arm64"}
	id, err := actionID(args, buildIDInputs{MetadataPath: metadata, Env: env})
	if err != nil {
		t.Fatal(err)
	}
	expanded := func(cwd string) []string {
		return []string{"-trimpath=" + cwd + "/pkg=>example.com/pkg;" + cwd + "=>", "-o", "pkg.a", cwd + "/pkg/a.go"}
	}
	withBuildID := func(buildID, cwd string) []string {
		return append([]string{"-buildid=" + buildID}, expanded(cwd)...)
	}
	// The compile rows under /a and /b want one -buildid, the hash of args
	// as written: two workers that differ only in cwd agree on it.
	for _, tc := range []struct {
		name         string
		metadataPath string
		mainBuildID  string
		cwd          string
		want         []string
		wantErr      bool
	}{
		{"no metadata expands %cwd% only", "", "", "/a", expanded("/a"), false},
		{"compile under /a", metadata, "", "/a", withBuildID(id+"/"+id, "/a"), false},
		{"compile under /b", metadata, "", "/b", withBuildID(id+"/"+id, "/b"), false},
		{"link puts the main build ID between the action IDs", metadata, "M/C", "/a", withBuildID(id+"/M/C/"+id, "/a"), false},
		{"missing metadata file", filepath.Join(t.TempDir(), "metadata.json"), "", "/a", nil, true},
	} {
		got, err := toolArgs(args, buildIDInputs{MetadataPath: tc.metadataPath, Env: env, MainBuildID: tc.mainBuildID, Placement: buildIDLeadingArg}, tc.cwd)
		if !slices.Equal(got, tc.want) || (err != nil) != tc.wantErr {
			t.Errorf("%s: toolArgs = %q, %v; want %q, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
	}
	if want := expanded("%cwd%"); !slices.Equal(args, want) {
		t.Errorf("args after toolArgs = %q, want %q unchanged", args, want)
	}
}

func TestToolArgsRejectsAnUnknownPlacement(t *testing.T) {
	got, err := toolArgs([]string{"./cmd"}, buildIDInputs{MetadataPath: writeMetadata(t, sourceEntry), Placement: buildIDPlacement(2)}, "/a")
	if err == nil || got != nil {
		t.Errorf("toolArgs = %q, %v; want nil, an error", got, err)
	}
}

func TestToolArgsPutsBuildIDInLdflags(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	env := map[string]string{"GOOS": "linux", "GOARCH": "arm64"}
	for _, tc := range []struct {
		name string
		args []string
		want func(buildID string) []string
	}{
		{
			"value as the next argument",
			[]string{"-trimpath", "-ldflags", "-s -w", "-o", "%cwd%/out", "./cmd"},
			func(b string) []string {
				return []string{"-trimpath", "-ldflags", "-buildid=" + b + " -s -w", "-o", "/a/out", "./cmd"}
			},
		},
		{
			"value after =",
			[]string{"-trimpath", "-ldflags=-s -w", "-o", "%cwd%/out", "./cmd"},
			func(b string) []string {
				return []string{"-trimpath", "-ldflags=-buildid=" + b + " -s -w", "-o", "/a/out", "./cmd"}
			},
		},
		{
			"empty value as the next argument",
			[]string{"-ldflags", "", "./cmd"},
			func(b string) []string { return []string{"-ldflags", "-buildid=" + b, "./cmd"} },
		},
		{
			"empty value after =",
			[]string{"-ldflags=", "./cmd"},
			func(b string) []string { return []string{"-ldflags=-buildid=" + b, "./cmd"} },
		},
		{
			"value with leading spaces",
			[]string{"-ldflags", " -X main.version=1.2", "./cmd"},
			func(b string) []string {
				return []string{"-ldflags", "-buildid=" + b + " -X main.version=1.2", "./cmd"}
			},
		},
		{
			"value of spaces only",
			[]string{"-ldflags", "  ", "./cmd"},
			func(b string) []string { return []string{"-ldflags", "-buildid=" + b, "./cmd"} },
		},
		{
			"--ldflags with the value as the next argument",
			[]string{"--ldflags", "-s", "./cmd"},
			func(b string) []string { return []string{"--ldflags", "-buildid=" + b + " -s", "./cmd"} },
		},
		{
			"--ldflags with the value after =",
			[]string{"--ldflags=-s", "./cmd"},
			func(b string) []string { return []string{"--ldflags=-buildid=" + b + " -s", "./cmd"} },
		},
	} {
		id, err := actionID(tc.args, buildIDInputs{MetadataPath: metadata, Env: env})
		if err != nil {
			t.Fatal(err)
		}
		want := tc.want(id + "/" + id)
		got, err := toolArgs(tc.args, buildIDInputs{MetadataPath: metadata, Env: env, Placement: buildIDInLdflags}, "/a")
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: toolArgs = %q, %v; want %q, nil", tc.name, got, err, want)
		}
	}
}

func TestToolArgsRejectsLdflagsThatCannotCarryTheBuildID(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	for _, tc := range []struct {
		name string
		args []string
		want error
	}{
		{"arguments without -ldflags", []string{"-o", "out", "./cmd"}, errNoLdflags},
		{"-buildid=x in the value", []string{"-ldflags", "-s -buildid=x", "-o", "out", "./cmd"}, errLdflagsBuildID},
		{"-buildid x in the value after =", []string{"-ldflags=-buildid x -s", "-o", "out", "./cmd"}, errLdflagsBuildID},
		{"two -ldflags arguments", []string{"-ldflags", "-s", "-ldflags=-w", "./cmd"}, errMultipleLdflags},
		{"pattern=flags value after =", []string{"-ldflags=all=-s -w", "./cmd"}, errLdflagsPattern},
		{"pattern=flags value as the next argument", []string{"-ldflags", "example.com/cmd=-s", "./cmd"}, errLdflagsPattern},
		{"pattern=flags value after leading spaces", []string{"-ldflags= all=-s", "./cmd"}, errLdflagsPattern},
		{"-ldflags as the last argument", []string{"./cmd", "-ldflags"}, errNoLdflags},
		{"-ldflags and --ldflags", []string{"-ldflags=-s", "--ldflags=-w", "./cmd"}, errMultipleLdflags},
	} {
		got, err := toolArgs(tc.args, buildIDInputs{MetadataPath: metadata, Placement: buildIDInLdflags}, "/a")
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: toolArgs = %q, %v; want error %v", tc.name, got, err, tc.want)
		}
	}
}

func TestCheckBuildIDFlags(t *testing.T) {
	const actionIDEnv = "BUCK_ACTION_METADATA"
	const tool = "/toolchain/buildid"
	toolIDArgs := []string{"-V=full"}
	contentIDFlags := []string{"--main-export", "--write-content-id"}
	for _, tc := range []struct {
		name  string
		flags buildIDFlags
		want  *missingFlagError
	}{
		{
			"ldflags placement without --action-id-env",
			buildIDFlags{Placement: buildIDInLdflags},
			&missingFlagError{Flags: []string{"--buildid-ldflags"}, Needs: "--action-id-env"},
		},
		{"ldflags placement with --action-id-env", buildIDFlags{Placement: buildIDInLdflags, ActionIDEnv: actionIDEnv, ToolIDArgs: toolIDArgs}, nil},
		{"leading argument without --action-id-env", buildIDFlags{Placement: buildIDLeadingArg}, nil},
		{
			"--hash-env without --action-id-env",
			buildIDFlags{HashEnv: []string{"CC"}},
			&missingFlagError{Flags: []string{"--hash-env"}, Needs: "--action-id-env"},
		},
		{"--hash-env with --action-id-env", buildIDFlags{HashEnv: []string{"CC"}, ActionIDEnv: actionIDEnv, ToolIDArgs: toolIDArgs}, nil},
		{
			"--named-path without --action-id-env",
			buildIDFlags{NamedPaths: []namedPath{{Name: "GOROOT", Path: "goroot"}}},
			&missingFlagError{Flags: []string{"--named-path"}, Needs: "--action-id-env"},
		},
		{
			"--hashed-text-input without --action-id-env",
			buildIDFlags{HashedTextInputs: []string{"embedcfg"}},
			&missingFlagError{Flags: []string{"--hashed-text-input"}, Needs: "--action-id-env"},
		},
		{
			"--tool-id-arg without --action-id-env",
			buildIDFlags{ToolIDArgs: toolIDArgs},
			&missingFlagError{Flags: []string{"--tool-id-arg"}, Needs: "--action-id-env"},
		},
		{
			"--action-id-env without --tool-id-arg",
			buildIDFlags{ActionIDEnv: actionIDEnv},
			&missingFlagError{Flags: []string{"--action-id-env"}, Needs: "--tool-id-arg"},
		},
		{
			"--cc-id without --action-id-env",
			buildIDFlags{HashCC: ccVersionHashed},
			&missingFlagError{Flags: []string{"--cc-id"}, Needs: "--action-id-env"},
		},
		{
			"--hash-env and --cc-id without --action-id-env",
			buildIDFlags{HashEnv: []string{"CC"}, HashCC: ccVersionHashed},
			&missingFlagError{Flags: []string{"--hash-env", "--cc-id"}, Needs: "--action-id-env"},
		},
		{
			"--main-export without --buildid-tool",
			buildIDFlags{MainExport: "main.x", ActionIDEnv: actionIDEnv, ToolIDArgs: toolIDArgs},
			&missingFlagError{Flags: contentIDFlags, Needs: "--buildid-tool"},
		},
		{
			"--write-content-id without --buildid-tool",
			buildIDFlags{WriteContentID: true, ActionIDEnv: actionIDEnv, ToolIDArgs: toolIDArgs},
			&missingFlagError{Flags: contentIDFlags, Needs: "--buildid-tool"},
		},
		{
			"--main-export without --action-id-env",
			buildIDFlags{MainExport: "main.x", BuildIDTool: tool},
			&missingFlagError{Flags: contentIDFlags, Needs: "--action-id-env"},
		},
		{
			"--write-content-id without --action-id-env",
			buildIDFlags{WriteContentID: true, BuildIDTool: tool},
			&missingFlagError{Flags: contentIDFlags, Needs: "--action-id-env"},
		},
		{
			"every flag with --buildid-tool and --action-id-env",
			buildIDFlags{
				Placement:        buildIDInLdflags,
				HashEnv:          []string{"CC"},
				NamedPaths:       []namedPath{{Name: "GOROOT", Path: "goroot"}},
				HashedTextInputs: []string{"embedcfg"},
				ToolIDArgs:       toolIDArgs,
				HashCC:           ccVersionHashed,
				ActionIDEnv:      actionIDEnv,
				MainExport:       "main.x",
				WriteContentID:   true,
				BuildIDTool:      tool,
			},
			nil,
		},
	} {
		err := checkBuildIDFlags(tc.flags)
		if tc.want == nil {
			if err != nil {
				t.Errorf("%s: checkBuildIDFlags = %v, want nil", tc.name, err)
			}
			continue
		}
		var missing *missingFlagError
		if !errors.As(err, &missing) || !slices.Equal(missing.Flags, tc.want.Flags) || missing.Needs != tc.want.Needs {
			t.Errorf("%s: checkBuildIDFlags = %v; want a *missingFlagError with Flags %q, Needs %q", tc.name, err, tc.want.Flags, tc.want.Needs)
		}
	}
}

func TestToolArgsHashesEnvValuesBeforeCwdExpansion(t *testing.T) {
	metadata := writeMetadata(t, sourceEntry)
	args := []string{"-o", "out", "./cmd"}
	env := map[string]string{"GOOS": "linux", "CC": "%cwd%/cc"}
	buildIDArg := func(hashEnv []string, cwd string) string {
		t.Helper()
		got, err := toolArgs(args, buildIDInputs{MetadataPath: metadata, Env: env, HashEnv: hashEnv, Placement: buildIDLeadingArg}, cwd)
		if err != nil {
			t.Fatal(err)
		}
		return got[0]
	}
	underA, underB, unhashed := buildIDArg([]string{"CC"}, "/a"), buildIDArg([]string{"CC"}, "/b"), buildIDArg(nil, "/a")
	if underA != underB {
		t.Errorf("hashing CC=%%cwd%%/cc: %q under /a, %q under /b; want them equal", underA, underB)
	}
	if underA == unhashed {
		t.Errorf("hashing CC=%%cwd%%/cc gives %q, the same as hashing no variable; want an ID that depends on CC", underA)
	}
}

func TestChildEnvExpandsCwdInHashEnvVariables(t *testing.T) {
	env := map[string]string{
		"CC":         "%cwd%/cc",
		"CGO_CFLAGS": "-I%cwd%/include -ffile-prefix-map=%cwd%=.",
		"GOFLAGS":    "-mod=vendor",
		"UNHASHED":   "%cwd%/x",
	}
	want := map[string]string{
		"CC":         "/a/cc",
		"CGO_CFLAGS": "-I/a/include -ffile-prefix-map=/a=.",
		"GOFLAGS":    "-mod=vendor",
		"UNHASHED":   "%cwd%/x",
	}
	list := childEnv(env, []string{"CC", "CGO_CFLAGS", "GOFLAGS"}, "/a")
	got := make(map[string]string, len(list))
	for _, entry := range list {
		key, value, _ := strings.Cut(entry, "=")
		got[key] = value
	}
	if !maps.Equal(got, want) || len(list) != len(want) {
		t.Errorf("childEnv = %q, want the entries of %q", list, want)
	}
}

// fakeTool is a shell script that stands in for a program the wrapper
// runs, such as `go tool buildid` or the C compiler. Each run records the
// script's arguments and environment, prints a fixed standard output and
// exits with a fixed status. Each test makes its own fakeTool.
type fakeTool struct {
	// Path is the script. Its directory holds only the script and the
	// files a run records.
	Path     string
	argsFile string
	envFile  string
}

func newFakeTool(t *testing.T, stdout string, status int) fakeTool {
	t.Helper()
	dir := t.TempDir()
	tool := fakeTool{
		Path:     filepath.Join(dir, "tool"),
		argsFile: filepath.Join(dir, "args"),
		envFile:  filepath.Join(dir, "env"),
	}
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\nenv > '%s'\nprintf '%%s' '%s'\nexit %d\n",
		tool.argsFile, tool.envFile, strings.ReplaceAll(stdout, "'", `'\''`), status)
	if err := os.WriteFile(tool.Path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return tool
}

// Args returns the arguments of the last run.
func (f fakeTool) Args(t *testing.T) []string {
	t.Helper()
	return readLines(t, f.argsFile)
}

// Env returns the environment of the last run, as KEY=value entries.
func (f fakeTool) Env(t *testing.T) []string {
	t.Helper()
	return readLines(t, f.envFile)
}

func readLines(t *testing.T, file string) []string {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestFakeToolRecordsItsRun(t *testing.T) {
	tool := newFakeTool(t, "it's printed\n", 3)
	cmd := exec.Command(tool.Path, "-V=full", "two words")
	cmd.Env = []string{"PROBE=1"}
	stdout, err := cmd.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("running the fake: %v, want exit status 3", err)
	}
	if got, want := string(stdout), "it's printed\n"; got != want {
		t.Errorf("fake printed %q, want %q", got, want)
	}
	if got, want := tool.Args(t), []string{"-V=full", "two words"}; !slices.Equal(got, want) {
		t.Errorf("fake recorded arguments %q, want %q", got, want)
	}
	if !slices.Contains(tool.Env(t), "PROBE=1") {
		t.Errorf("fake recorded an environment without PROBE=1")
	}
}

func TestReadBuildID(t *testing.T) {
	const id = "AAAAAAAAAAAAAAAAAAAA/bbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name    string
		stdout  string
		status  int
		want    string
		wantErr bool
	}{
		{"prints the ID", id + "\n", 0, id, false},
		{"pads the ID with spaces", "  " + id + " \n", 0, id, false},
		{"prints an empty line", "\n", 0, "", true},
		{"exits with status 1", "", 1, "", true},
	} {
		tool := newFakeTool(t, tc.stdout, tc.status)
		file := filepath.Join(t.TempDir(), "pkg.a")
		got, err := readBuildID(tool.Path, file)
		if got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("%s: readBuildID = %q, %v; want %q, error %v", tc.name, got, err, tc.want, tc.wantErr)
		}
		if args := tool.Args(t); !slices.Equal(args, []string{file}) {
			t.Errorf("%s: buildid arguments = %q, want %q", tc.name, args, []string{file})
		}
	}
}

func TestReadBuildIDRejectsAMissingTool(t *testing.T) {
	if id, err := readBuildID(filepath.Join(t.TempDir(), "buildid"), "pkg.a"); err == nil {
		t.Errorf("readBuildID = %q, nil; want an error", id)
	}
}

func TestWriteContentID(t *testing.T) {
	for _, tc := range []struct {
		status  int
		wantErr bool
	}{
		{0, false},
		{1, true},
	} {
		tool := newFakeTool(t, "", tc.status)
		file := filepath.Join(t.TempDir(), "main")
		if err := writeContentID(tool.Path, file); (err != nil) != tc.wantErr {
			t.Errorf("exit status %d: writeContentID = %v, want error %v", tc.status, err, tc.wantErr)
		}
		if args, want := tool.Args(t), []string{"-w", file}; !slices.Equal(args, want) {
			t.Errorf("exit status %d: buildid arguments = %q, want %q", tc.status, args, want)
		}
	}
}

// realBuildIDTool is the absolute path of the cmd/buildid binary that BUCK
// passes in GO_BUILDID_TOOL. It resolves before the generated test main
// changes into the test binary's directory.
var realBuildIDTool = func() string {
	path, err := filepath.Abs(os.Getenv("GO_BUILDID_TOOL"))
	if err != nil {
		panic(err)
	}
	return path
}()

// When cmd/buildid sets the content ID of a file in the raw build ID form,
// readBuildID returns the action ID unchanged and, as the content ID, the
// hash of the file with its build ID zeroed.
func TestContentIDRoundTripsThroughCmdBuildID(t *testing.T) {
	if os.Getenv("GO_BUILDID_TOOL") == "" {
		t.Fatal("GO_BUILDID_TOOL is unset; BUCK sets it to the cmd/buildid binary")
	}
	raw := func(id string) []byte {
		return []byte("header\n\xff Go build ID: \"" + id + "\"\n \xff\nbody\n")
	}
	const actionPart = "AAAAAAAAAAAAAAAAAAAA/"
	id := actionPart + strings.Repeat("b", 20)
	file := writeTempFile(t, "pkg.o", raw(id))

	if err := writeContentID(realBuildIDTool, file); err != nil {
		t.Fatal(err)
	}
	got, err := readBuildID(realBuildIDTool, file)
	if err != nil {
		t.Fatal(err)
	}
	zeroed := sha256.Sum256(raw(strings.Repeat("\x00", len(id))))
	if want := actionPart + base64.RawURLEncoding.EncodeToString(zeroed[:15]); got != want {
		t.Errorf("build ID after writeContentID = %q, want %q", got, want)
	}
}
