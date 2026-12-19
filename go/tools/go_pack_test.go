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
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// runMainEnv names the environment variable that runGoPack sets to 1 to
// start this test binary as go_pack. With it set, TestMain runs the
// program's main function in place of the tests.
const runMainEnv = "GO_PACK_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// archiveMember returns the bytes that packInternal in cmd/go appends to an
// archive for one object file:
// https://go.googlesource.com/go/+/refs/tags/go1.27.3/src/cmd/go/internal/work/gc.go
func archiveMember(path string, data []byte) []byte {
	name := filepath.Base(path)
	if len(name) > 16 {
		name = name[:16]
	} else {
		name += strings.Repeat(" ", 16-len(name))
	}
	var member bytes.Buffer
	fmt.Fprintf(&member, "%s%-12d%-6d%-6d%-8o%-10d`\n", name, 0, 0, 0, 0o644, len(data))
	member.Write(data)
	if len(data)%2 == 1 {
		member.WriteByte(0)
	}
	return member.Bytes()
}

// inputFile is one FILE argument: its path, whose base name becomes the
// member name, and its bytes.
type inputFile struct {
	path string
	data []byte
}

// wantArchive returns the archive bytes followed by one archiveMember per
// file, in order.
func wantArchive(archive []byte, files ...inputFile) []byte {
	out := bytes.Clone(archive)
	for _, f := range files {
		out = append(out, archiveMember(f.path, f.data)...)
	}
	return out
}

// writeFile writes data to path under dir with the given mode, creating
// the parent directories, and returns the absolute path.
func writeFile(t *testing.T, dir, path string, data []byte, mode fs.FileMode) string {
	t.Helper()
	full := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(full, mode); err != nil {
		t.Fatal(err)
	}
	return full
}

// packedBytes runs pack into a fresh OUT and returns the bytes it wrote.
func packedBytes(t *testing.T, archive string, files []string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "out.a")
	if err := pack(out, archive, files); err != nil {
		t.Fatalf("pack(%q, %q, %q) = %v", out, archive, files, err)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func assertAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("stat %q = %v, want fs.ErrNotExist", path, err)
	}
}

// archiveHeader opens every ar archive.
var archiveHeader = []byte("!<arch>\n")

func TestArchiveMemberMatchesTheHeaderLayout(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		data string
		want string
	}{
		{
			"short name, odd size",
			"dir/a.o",
			"abc",
			"a.o             0           0     0     644     3         `\nabc\x00",
		},
		{
			"long name, even size",
			"abcdefghijklmnopqrstuvwxyz.o",
			"ab",
			"abcdefghijklmnop0           0     0     644     2         `\nab",
		},
	} {
		if got := string(archiveMember(tc.path, []byte(tc.data))); got != tc.want {
			t.Errorf("%s: archiveMember(%q, %q) = %q, want %q", tc.name, tc.path, tc.data, got, tc.want)
		}
	}
}

func TestPackAppendsOneMemberPerFile(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files []inputFile
	}{
		{"zero files", nil},
		{"short name, padded with spaces", []inputFile{{"a.o", []byte("ab")}}},
		{"name of exactly 16 bytes", []inputFile{{"abcdefghijkl.o.o", []byte("ab")}}},
		{"name longer than 16 bytes, cut to 16", []inputFile{{"abcdefghijklmnopq.o", []byte("ab")}}},
		{"name cut inside a multibyte character", []inputFile{{"abcdefghijklmnoé.o", []byte("ab")}}},
		{"file in a subdirectory, named by its base name", []inputFile{{"sub/dir/a.o", []byte("ab")}}},
		{"empty file", []inputFile{{"a.o", nil}}},
		{"odd size, one zero pad byte", []inputFile{{"a.o", []byte("abc")}}},
		{"size of one byte", []inputFile{{"a.o", []byte("a")}}},
		{"even size", []inputFile{{"a.o", []byte("abcd")}}},
		{
			"several files, in argument order",
			[]inputFile{{"b.o", []byte("odd")}, {"a.o", []byte("even")}, {"c.o", []byte("z")}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
			var paths []string
			for _, f := range tc.files {
				paths = append(paths, writeFile(t, dir, f.path, f.data, 0o444))
			}

			got := packedBytes(t, archive, paths)

			if want := wantArchive(archiveHeader, tc.files...); !bytes.Equal(got, want) {
				t.Errorf("pack output = %q, want %q", got, want)
			}
		})
	}
}

func TestPackWritesTheSameBytesWhateverTheFileModeOrModificationTime(t *testing.T) {
	data := []byte("object")
	want := wantArchive(archiveHeader, inputFile{"a.o", data})
	for _, tc := range []struct {
		name    string
		mode    fs.FileMode
		modTime time.Time
	}{
		{"read-only, as staged on remote execution", 0o444, time.Time{}},
		{"writable, as staged locally", 0o644, time.Time{}},
		{"executable", 0o755, time.Time{}},
		{"owner-only", 0o600, time.Time{}},
		{"modified in 1990", 0o644, time.Date(1990, 1, 2, 3, 4, 5, 0, time.UTC)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
			file := writeFile(t, dir, "a.o", data, tc.mode)
			if !tc.modTime.IsZero() {
				if err := os.Chtimes(file, tc.modTime, tc.modTime); err != nil {
					t.Fatal(err)
				}
			}

			got := packedBytes(t, archive, []string{file})

			if !bytes.Equal(got, want) {
				t.Errorf("pack output = %q, want %q", got, want)
			}
		})
	}
}

func TestPackLeavesTheArchiveUnchanged(t *testing.T) {
	dir := t.TempDir()
	archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o644)
	file := writeFile(t, dir, "a.o", []byte("object"), 0o644)

	packedBytes(t, archive, []string{file})

	if got, err := os.ReadFile(archive); err != nil || !bytes.Equal(got, archiveHeader) {
		t.Errorf("archive after pack = %q, %v; want %q", got, err, archiveHeader)
	}
}

func TestPackReportsAMissingInput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive string
		files   []string
		missing string
	}{
		{"archive absent", "absent.a", []string{"a.o"}, "absent.a"},
		{"only file absent", "pkg.a", []string{"absent.o"}, "absent.o"},
		{"file absent after a present one", "pkg.a", []string{"a.o", "absent.o"}, "absent.o"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
			writeFile(t, dir, "a.o", []byte("object"), 0o444)
			var files []string
			for _, f := range tc.files {
				files = append(files, filepath.Join(dir, f))
			}
			missing := filepath.Join(dir, tc.missing)
			out := filepath.Join(dir, "out.a")

			err := pack(out, filepath.Join(dir, tc.archive), files)

			var pathErr *fs.PathError
			if !errors.As(err, &pathErr) || !errors.Is(err, fs.ErrNotExist) || pathErr.Path != missing {
				t.Errorf("pack = %v; want an *fs.PathError for %q that wraps fs.ErrNotExist", err, missing)
			}
			assertAbsent(t, out)
		})
	}
}

func TestPackReportsADirectoryInput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive string
		files   []string
	}{
		{"archive is a directory", "dir", []string{"a.o"}},
		{"file is a directory", "pkg.a", []string{"a.o", "dir"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, "pkg.a", archiveHeader, 0o444)
			writeFile(t, root, "a.o", []byte("object"), 0o444)
			directory := filepath.Join(root, "dir")
			if err := os.Mkdir(directory, 0o755); err != nil {
				t.Fatal(err)
			}
			var files []string
			for _, f := range tc.files {
				files = append(files, filepath.Join(root, f))
			}
			out := filepath.Join(root, "out.a")

			err := pack(out, filepath.Join(root, tc.archive), files)

			var pathErr *fs.PathError
			if !errors.As(err, &pathErr) || pathErr.Path != directory {
				t.Errorf("pack = %v; want an *fs.PathError for %q", err, directory)
			}
			assertAbsent(t, out)
		})
	}
}

// runGoPack starts this test binary as go_pack with args and returns its
// standard error and exit status.
func runGoPack(t *testing.T, args ...string) (stderr string, status int) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), runMainEnv+"=1")
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	err = cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("running go_pack %q: %v", args, err)
	}
	return errBuf.String(), cmd.ProcessState.ExitCode()
}

func TestGoPackCommandWritesTheArchive(t *testing.T) {
	dir := t.TempDir()
	archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
	data := []byte("odd")
	file := writeFile(t, dir, "a.o", data, 0o444)
	out := filepath.Join(dir, "out.a")

	stderr, status := runGoPack(t, out, archive, file)

	if status != 0 {
		t.Fatalf("go_pack exit status = %d, want 0; stderr:\n%s", status, stderr)
	}
	want := wantArchive(archiveHeader, inputFile{"a.o", data})
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, want) {
		t.Errorf("go_pack output = %q, %v; want %q", got, err, want)
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm()&0o111 != 0 {
		t.Errorf("stat %q = %v, %v; want a mode without execute bits", out, info, err)
	}
}

func TestGoPackCommandReportsAMissingFile(t *testing.T) {
	dir := t.TempDir()
	archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
	missing := filepath.Join(dir, "absent.o")
	out := filepath.Join(dir, "out.a")

	stderr, status := runGoPack(t, out, archive, missing)

	if status != 1 {
		t.Errorf("go_pack exit status = %d, want 1", status)
	}
	if !strings.Contains(stderr, missing) {
		t.Errorf("go_pack stderr = %q, want it to name %q", stderr, missing)
	}
	assertAbsent(t, out)
}

func TestGoPackCommandRejectsTooFewArguments(t *testing.T) {
	for _, tc := range []struct {
		name     string
		received int
	}{
		{"OUT alone", 1},
		{"OUT and ARCHIVE without a FILE", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "out.a")
			archive := writeFile(t, dir, "pkg.a", archiveHeader, 0o444)
			args := []string{out, archive}[:tc.received]

			stderr, status := runGoPack(t, args...)

			if status != 2 {
				t.Errorf("go_pack exit status = %d, want 2; stderr:\n%s", status, stderr)
			}
			if !regexp.MustCompile(`\b` + strconv.Itoa(tc.received) + `\b`).MatchString(stderr) {
				t.Errorf("go_pack stderr = %q, want it to contain the argument count %d", stderr, tc.received)
			}
			assertAbsent(t, out)
		})
	}
}
