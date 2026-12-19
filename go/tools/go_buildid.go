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
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// goBuildEnv lists the environment variables actionID hashes: the ones
// cmd/go hashes in buildActionID and printLinkerConfig
// (cmd/go/internal/work/exec.go), plus GODEBUG. The rules pass the
// toolchain's GODEBUG to every tool, and each tool's Go runtime and
// standard library read it. os/exec's execerrdot setting, for one, changes
// how cmd/link resolves the external linker's name on PATH.
var goBuildEnv = []string{
	"GOOS", "GOARCH",
	"GOARM", "GOARM64", "GOAMD64", "GO386", "GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM",
	"GOEXPERIMENT", "GODEBUG", "GO_EXTLINK_ENABLED",
	"GOCLOBBERDEADHASH", "GOSSAFUNC", "GOSSADIR", "GOCOMPILEDEBUG",
}

// actionMetadataVersion is the version of Buck2's action metadata format
// that actionID reads.
const actionMetadataVersion = 1

// actionMetadata is the shape of the action metadata file Buck2 writes for
// metadata_env_var and metadata_path on actions.run. It lists each input
// file of the action once, and it lists a directory input as the files
// under it.
type actionMetadata struct {
	Version int                   `json:"version"`
	Digests []actionMetadataEntry `json:"digests"`
}

// actionMetadataEntry is one input file in Buck2's action metadata: its
// path in the action root and its digest.
type actionMetadataEntry struct {
	Path   string `json:"path"`
	Digest string `json:"digest"`
}

// unsetHashEnvError reports a hashEnv variable that the environment leaves
// unset. actionID hashes a variable set to the empty string as that empty
// value.
type unsetHashEnvError struct {
	Name string
}

func (e *unsetHashEnvError) Error() string {
	return fmt.Sprintf("hashed environment variable %q is unset", e.Name)
}

// namedPath pairs a path with the name actionID hashes in its place.
type namedPath struct {
	Name, Path string
}

// namedPathFormError reports a --named-path value outside the NAME=PATH
// form, or one with an empty name or path.
type namedPathFormError struct {
	Value string
}

func (e *namedPathFormError) Error() string {
	return fmt.Sprintf("value %q lacks the NAME=PATH form with a non-empty NAME and PATH", e.Value)
}

// parseNamedPath parses a --named-path value of the form NAME=PATH. The
// name ends at the first "=", and the path may hold further "=" characters.
func parseNamedPath(value string) (namedPath, error) {
	name, path, _ := strings.Cut(value, "=")
	if name == "" || path == "" {
		return namedPath{}, &namedPathFormError{Value: value}
	}
	return namedPath{Name: name, Path: path}, nil
}

// actionID hashes these inputs into a Go action ID:
//   - inputs.ToolID, and inputs.CCID when set;
//   - the input digests listed in Buck2's action metadata at
//     inputs.MetadataPath, apart from the text inputs: the argument files in
//     toolArgs and the files in inputs.HashedTextInputs;
//   - the text of each file in inputs.HashedTextInputs, with each named
//     path replaced by its name;
//   - the tool's arguments in toolArgs, with each @file argument replaced
//     by the lines of the file, each -o value emptied the way cmd/go leaves
//     the output path out of its own action IDs, and each named path
//     replaced by its name;
//   - the goBuildEnv variables set in inputs.Env;
//   - the values of the variables named in inputs.HashEnv, with each named
//     path replaced by its name, in an order independent of how
//     inputs.HashEnv lists them.
//
// Two actions whose named paths differ compute one ID when everything else
// matches, even where a text input holds those paths.
//
// actionID renders the hash in the form cmd/internal/buildid.HashToString
// produces. When inputs.Env leaves an inputs.HashEnv name unset, actionID
// returns an *unsetHashEnvError.
func actionID(toolArgs []string, inputs buildIDInputs) (string, error) {
	data, err := os.ReadFile(inputs.MetadataPath)
	if err != nil {
		return "", fmt.Errorf("reading action metadata %q: %w", inputs.MetadataPath, err)
	}
	var metadata actionMetadata
	if err := json.Unmarshal(data, &metadata); err != nil {
		return "", fmt.Errorf("parsing action metadata %q: %w", inputs.MetadataPath, err)
	}
	if metadata.Version != actionMetadataVersion {
		return "", fmt.Errorf("action metadata %q has version %d, and go_wrapper reads version %d", inputs.MetadataPath, metadata.Version, actionMetadataVersion)
	}
	args, argsFiles, err := expandArgsFiles(toolArgs)
	if err != nil {
		return "", fmt.Errorf("expanding argument files: %w", err)
	}
	texts := make([]string, len(inputs.HashedTextInputs))
	for i, file := range inputs.HashedTextInputs {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", fmt.Errorf("reading hashed text input %q: %w", file, err)
		}
		texts[i] = string(data)
	}
	textInputs := slices.Concat(argsFiles, inputs.HashedTextInputs)
	digests := make([]string, 0, len(metadata.Digests))
	for _, entry := range metadata.Digests {
		if !slices.Contains(textInputs, entry.Path) {
			digests = append(digests, entry.Digest)
		}
	}
	slices.Sort(digests)
	paths := newPathReplacer(inputs.NamedPaths)

	h := sha256.New()
	fmt.Fprintf(h, "tool %q\n", inputs.ToolID)
	if inputs.CCID != "" {
		fmt.Fprintf(h, "cc %q\n", inputs.CCID)
	}
	for _, digest := range digests {
		fmt.Fprintf(h, "input %q\n", digest)
	}
	for _, text := range texts {
		fmt.Fprintf(h, "text-input %q\n", paths.replace(text))
	}
	for _, arg := range hashedArgs(args) {
		fmt.Fprintf(h, "arg %q\n", paths.replace(arg))
	}
	for _, key := range goBuildEnv {
		if value, ok := inputs.Env[key]; ok {
			fmt.Fprintf(h, "env %s=%q\n", key, value)
		}
	}
	for _, key := range slices.Sorted(slices.Values(inputs.HashEnv)) {
		value, ok := inputs.Env[key]
		if !ok {
			return "", &unsetHashEnvError{Name: key}
		}
		fmt.Fprintf(h, "hashed-env %s=%q\n", key, paths.replace(value))
	}
	sum := h.Sum(nil)
	// The 20-character form of cmd/internal/buildid.HashToString.
	return base64.RawURLEncoding.EncodeToString(sum[:15]), nil
}

// expandArgsFiles returns args with each @file argument replaced by the
// lines of the file, one argument per line, and the paths of those files.
func expandArgsFiles(args []string) (expanded, files []string, err error) {
	for _, arg := range args {
		file, ok := strings.CutPrefix(arg, "@")
		if !ok {
			expanded = append(expanded, arg)
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, nil, fmt.Errorf("reading argument file %q: %w", file, err)
		}
		for line := range strings.Lines(string(data)) {
			expanded = append(expanded, strings.TrimSuffix(line, "\n"))
		}
		files = append(files, file)
	}
	return expanded, files, nil
}

// hashedArgs returns a copy of args with the value of each -o occurrence
// emptied and the flag itself kept.
func hashedArgs(args []string) []string {
	hashed := slices.Clone(args)
	for _, occurrence := range scanFlag(args, "o") {
		switch occurrence.Form {
		case flagValueNext:
			hashed[occurrence.Index+1] = ""
		case flagValueAttached:
			hashed[occurrence.Index] = strings.TrimSuffix(args[occurrence.Index], occurrence.Value)
		}
	}
	return hashed
}

// pathReplacer replaces each named path in a string with "$" and the
// path's name.
type pathReplacer struct {
	// paths lists the longest path first, so that a path inside another
	// path wins where both match.
	paths []namedPath
}

func newPathReplacer(paths []namedPath) pathReplacer {
	sorted := slices.Clone(paths)
	slices.SortStableFunc(sorted, func(a, b namedPath) int { return cmp.Compare(len(b.Path), len(a.Path)) })
	return pathReplacer{paths: sorted}
}

// replace returns s with each occurrence of a named path replaced by
// "$<name>". An occurrence counts when it ends a path segment: s ends there,
// or the next character is outside [A-Za-z0-9._+-]. The character before it
// may be anything, so a path inside "-I<path>/include" or "%cwd%/<path>"
// matches.
func (r pathReplacer) replace(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if named, ok := r.pathAt(s, i); ok {
			b.WriteString("$" + named.Name)
			i += len(named.Path)
			continue
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// pathAt returns the longest named path that occurs in s at index i and
// ends a path segment there.
func (r pathReplacer) pathAt(s string, i int) (namedPath, bool) {
	for _, named := range r.paths {
		end := i + len(named.Path)
		if strings.HasPrefix(s[i:], named.Path) && (end == len(s) || !continuesPathSegment(s[end])) {
			return named, true
		}
	}
	return namedPath{}, false
}

// continuesPathSegment reports whether c can continue a file or directory
// name, as in "goroot2" or "goroot.bak".
func continuesPathSegment(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("._+-", c) >= 0
}

// emptyFirstLineError reports a program whose standard output starts with
// an empty line, or that printed nothing.
type emptyFirstLineError struct {
	Program string
	Args    []string
}

func (e *emptyFirstLineError) Error() string {
	return fmt.Sprintf("%q with arguments %q printed nothing on its first line", e.Program, e.Args)
}

// develVersionLineError reports a version line from a development toolchain
// whose last field lacks a usable content ID: the field is missing the
// buildID= prefix, or the content ID after its last "/" is empty.
type develVersionLineError struct {
	Tool string
	Line string
}

func (e *develVersionLineError) Error() string {
	return fmt.Sprintf("devel version line %q from %q lacks a content ID in a trailing buildID= field", e.Line, e.Tool)
}

// blankCCError reports a CC value that holds only white space.
type blankCCError struct {
	Value string
}

func (e *blankCCError) Error() string {
	return fmt.Sprintf("CC value %q is blank", e.Value)
}

// firstOutputLine runs program with args and env as its whole environment,
// and returns the first line of its standard output with surrounding white
// space trimmed. The program's standard error goes to the wrapper's. When
// the first line is empty, firstOutputLine returns an *emptyFirstLineError.
func firstOutputLine(program string, args, env []string) (string, error) {
	cmd := exec.Command(program, args...)
	// A nil Env would give the program the wrapper's environment.
	cmd.Env = append([]string{}, env...)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("running %q: %w", program, err)
	}
	line, _, _ := strings.Cut(string(stdout), "\n")
	line = strings.TrimSpace(line)
	if line == "" {
		return "", &emptyFirstLineError{Program: program, Args: args}
	}
	return line, nil
}

// toolID returns the identity of a Go tool, the way cmd/go's Builder.toolID
// computes it: tool runs with args, such as -V=full, and env as its whole
// environment. For a release toolchain, the whole first output line is the
// identity, and that line is the same on every build machine. A line with a
// "devel" field identifies the tool by the content ID in its trailing
// buildID= field. When a devel line lacks a content ID there, toolID returns
// a *develVersionLineError.
func toolID(tool string, args, env []string) (string, error) {
	line, err := firstOutputLine(tool, args, env)
	if err != nil {
		return "", fmt.Errorf("reading version line: %w", err)
	}
	fields := strings.Fields(line)
	if !slices.Contains(fields, "devel") {
		return line, nil
	}
	buildID, ok := strings.CutPrefix(fields[len(fields)-1], "buildID=")
	contentID := buildID[strings.LastIndex(buildID, "/")+1:]
	if !ok || contentID == "" {
		return "", &develVersionLineError{Tool: tool, Line: line}
	}
	return contentID, nil
}

// ccID returns the identity of the C compiler in cc, a CC value that holds
// the compiler and its flags. The identity is the first line of
// `<compiler> --version`, which states a release compiler's version. ccID
// replaces %cwd% with cwd in the compiler path, and the compiler runs with
// env as its whole environment.
func ccID(cc, cwd string, env []string) (string, error) {
	fields := strings.Fields(strings.ReplaceAll(cc, cwdPlaceholder, cwd))
	if len(fields) == 0 {
		return "", &blankCCError{Value: cc}
	}
	line, err := firstOutputLine(fields[0], []string{"--version"}, env)
	if err != nil {
		return "", fmt.Errorf("reading version line: %w", err)
	}
	return line, nil
}

// errCCUnset reports --cc-id with the CC variable unset.
var errCCUnset = errors.New("--cc-id needs CC in the environment, and CC is unset")

// identifyTools returns the identities f selects for the action ID. When
// f.ToolIDArgs is set, tool is the identity toolID returns for wrapped.
// When f.HashCC is ccVersionHashed, cc is the line ccID returns for the CC
// variable in env. Each result is empty when f leaves it out. Both programs
// run in the environment childEnv builds for the wrapped tool. identifyTools
// returns errCCUnset if f.HashCC is ccVersionHashed and env leaves CC unset.
func identifyTools(f buildIDFlags, wrapped string, env map[string]string, cwd string) (tool, cc string, err error) {
	toolEnv := childEnv(env, f.HashEnv, cwd)
	if len(f.ToolIDArgs) > 0 {
		tool, err = toolID(wrapped, f.ToolIDArgs, toolEnv)
		if err != nil {
			return "", "", fmt.Errorf("identifying tool %q: %w", wrapped, err)
		}
	}
	if f.HashCC == ccVersionHashed {
		value, ok := env["CC"]
		if !ok {
			return "", "", errCCUnset
		}
		cc, err = ccID(value, cwd, toolEnv)
		if err != nil {
			return "", "", fmt.Errorf("identifying C compiler in CC %q: %w", value, err)
		}
	}
	return tool, cc, nil
}

// runBuildIDTool runs the buildid tool at buildIDTool with args, inheriting
// the wrapper's environment, and sends its output to the wrapper's standard
// error. The result of cmd/buildid depends only on its arguments and the
// files they name.
func runBuildIDTool(buildIDTool string, args ...string) error {
	cmd := exec.Command(buildIDTool, args...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("running %q: %w", buildIDTool, err)
	}
	return nil
}

// readBuildID returns the build ID that `go tool buildid` reads from file.
// When file records an empty build ID, readBuildID returns an
// *emptyFirstLineError.
func readBuildID(buildIDTool, file string) (string, error) {
	id, err := firstOutputLine(buildIDTool, []string{file}, os.Environ())
	if err != nil {
		return "", fmt.Errorf("reading build ID of %q: %w", file, err)
	}
	return id, nil
}

// writeContentID sets the content ID, the last component of file's build
// ID, to the hash of the file's contents, the way `go build` does after it
// links.
func writeContentID(buildIDTool, file string) error {
	if err := runBuildIDTool(buildIDTool, "-w", file); err != nil {
		return fmt.Errorf("writing content ID of %q: %w", file, err)
	}
	return nil
}

// cwdPlaceholder marks the working directory in tool arguments and in the
// values of hashEnv variables. The wrapper hashes them with the placeholder
// in place and expands it afterward. Workers with different working
// directories then compute the same action ID. Must equal
// GO_WRAPPER_CWD_PLACEHOLDER in go/toolchain.bzl.
const cwdPlaceholder = "%cwd%"

// buildIDPlacement selects where toolArgs puts the -buildid flag.
type buildIDPlacement int

const (
	// With buildIDLeadingArg, -buildid=<id> leads the tool's arguments.
	// Flag parsing in compile and link stops at the first source or archive.
	buildIDLeadingArg buildIDPlacement = iota
	// With buildIDInLdflags, toolArgs puts -buildid=<id> at the front of
	// the -ldflags value, and go build passes that value to its link.
	buildIDInLdflags
)

var (
	errNoLdflags       = errors.New("go build arguments lack an -ldflags value")
	errLdflagsBuildID  = errors.New("-ldflags value already sets -buildid")
	errMultipleLdflags = errors.New("go build arguments have more than one -ldflags")
	// errLdflagsPattern reports an -ldflags value in the per-package
	// pattern=flags form. A -buildid in front of it makes cmd/go pass the
	// pattern to the linker as a flag.
	errLdflagsPattern = errors.New("-ldflags value has the per-package pattern=flags form")
)

// buildIDFlags holds the parsed wrapper flags that control the -buildid and
// the content ID.
type buildIDFlags struct {
	Placement        buildIDPlacement
	HashEnv          []string
	NamedPaths       []namedPath
	HashedTextInputs []string
	ToolIDArgs       []string
	HashCC           ccHashMode
	ActionIDEnv      string
	MainExport       string
	WriteContentID   bool
	BuildIDTool      string
}

// ccHashMode selects whether the action ID includes the C compiler's
// identity.
type ccHashMode int

const (
	// ccUnhashed leaves the C compiler out of the action ID.
	ccUnhashed ccHashMode = iota
	// ccVersionHashed puts the line ccID returns for the CC variable into the
	// action ID.
	ccVersionHashed
)

// missingFlagError reports wrapper flags that need a flag the command line
// leaves out.
type missingFlagError struct {
	// Flags lists the flags that require the missing one, such as
	// "--main-export".
	Flags []string
	// Needs is the missing flag, such as "--action-id-env".
	Needs string
}

func (e *missingFlagError) Error() string {
	quoted := make([]string, len(e.Flags))
	for i, name := range e.Flags {
		quoted[i] = fmt.Sprintf("%q", name)
	}
	verb := "needs"
	if len(e.Flags) > 1 {
		verb = "need"
	}
	return fmt.Sprintf("%s %s %q", strings.Join(quoted, " and "), verb, e.Needs)
}

// checkBuildIDFlags returns a *missingFlagError when a flag is set without
// a flag it requires. --buildid-ldflags, --hash-env, --named-path,
// --hashed-text-input, --tool-id-arg, --cc-id, --main-export and
// --write-content-id each require --action-id-env. The last two also
// require --buildid-tool. --action-id-env requires --tool-id-arg, so every
// action ID depends on the identity of the tool that runs.
func checkBuildIDFlags(f buildIDFlags) error {
	if f.Placement == buildIDInLdflags && f.ActionIDEnv == "" {
		return &missingFlagError{Flags: []string{"--buildid-ldflags"}, Needs: "--action-id-env"}
	}
	var hashed []string
	if len(f.HashEnv) > 0 {
		hashed = append(hashed, "--hash-env")
	}
	if len(f.NamedPaths) > 0 {
		hashed = append(hashed, "--named-path")
	}
	if len(f.HashedTextInputs) > 0 {
		hashed = append(hashed, "--hashed-text-input")
	}
	if len(f.ToolIDArgs) > 0 {
		hashed = append(hashed, "--tool-id-arg")
	}
	if f.HashCC == ccVersionHashed {
		hashed = append(hashed, "--cc-id")
	}
	if len(hashed) > 0 && f.ActionIDEnv == "" {
		return &missingFlagError{Flags: hashed, Needs: "--action-id-env"}
	}
	if f.ActionIDEnv != "" && len(f.ToolIDArgs) == 0 {
		return &missingFlagError{Flags: []string{"--action-id-env"}, Needs: "--tool-id-arg"}
	}
	if f.MainExport != "" || f.WriteContentID {
		contentIDFlags := []string{"--main-export", "--write-content-id"}
		if f.BuildIDTool == "" {
			return &missingFlagError{Flags: contentIDFlags, Needs: "--buildid-tool"}
		}
		if f.ActionIDEnv == "" {
			return &missingFlagError{Flags: contentIDFlags, Needs: "--action-id-env"}
		}
	}
	return nil
}

// buildIDInputs holds the values a -buildid is composed from. With an
// empty MetadataPath, toolArgs leaves the -buildid out.
type buildIDInputs struct {
	MetadataPath string
	Env          map[string]string
	HashEnv      []string
	NamedPaths   []namedPath
	// HashedTextInputs lists input files whose text contains paths, such as
	// an embedcfg. actionID hashes each file's text in place of its digest.
	HashedTextInputs []string
	// ToolID is the identity toolID returns for the wrapped tool.
	ToolID string
	// CCID is the line ccID returns for the CC variable, or empty when the
	// action ID leaves the C compiler out.
	CCID        string
	MainBuildID string
	Placement   buildIDPlacement
}

// toolArgs returns the wrapped tool's arguments with every %cwd% replaced by
// cwd. When inputs.MetadataPath is set, toolArgs also adds a -buildid at
// inputs.Placement. actionID computes its action ID from args and inputs
// before the %cwd% replacement (see cwdPlaceholder). With a non-empty
// inputs.MainBuildID, the -buildid value is
// <actionID>/<MainBuildID>/<actionID>.
// buildIDInLdflags needs exactly one -ldflags argument with a value. That
// value must lack a -buildid and must not take the per-package
// pattern=flags form.
func toolArgs(args []string, inputs buildIDInputs, cwd string) ([]string, error) {
	if inputs.MetadataPath != "" {
		var place func(buildIDArg string) []string
		switch inputs.Placement {
		case buildIDInLdflags:
			var err error
			place, err = ldflagsPlacer(args)
			if err != nil {
				return nil, fmt.Errorf("placing build ID in -ldflags: %w", err)
			}
		case buildIDLeadingArg:
			place = func(buildIDArg string) []string {
				return append([]string{buildIDArg}, args...)
			}
		default:
			return nil, fmt.Errorf("placing build ID: unknown placement %d", inputs.Placement)
		}
		id, err := actionID(args, inputs)
		if err != nil {
			return nil, fmt.Errorf("computing action ID: %w", err)
		}
		buildID := id + "/" + id
		if inputs.MainBuildID != "" {
			buildID = id + "/" + inputs.MainBuildID + "/" + id
		}
		args = place("-buildid=" + buildID)
	}
	expanded := make([]string, len(args))
	for i, arg := range args {
		expanded[i] = strings.ReplaceAll(arg, cwdPlaceholder, cwd)
	}
	return expanded, nil
}

// ldflagsPlacer finds the one -ldflags argument in args and returns a
// function that copies args with a -buildid flag at the front of the
// -ldflags value. Like cmd/go, ldflagsPlacer trims white space around the
// value before reading it. The check for an existing -buildid splits the
// value on white space and ignores quoting: it also rejects a -buildid
// token inside a quoted -X value.
func ldflagsPlacer(args []string) (func(buildIDArg string) []string, error) {
	found := scanFlag(args, "ldflags")
	switch {
	case len(found) == 0:
		return nil, fmt.Errorf("arguments %q: %w", args, errNoLdflags)
	case len(found) > 1:
		return nil, fmt.Errorf("arguments %q and %q: %w", args[found[0].Index], args[found[1].Index], errMultipleLdflags)
	}
	ldflags := found[0]
	if ldflags.Form == flagValueAbsent {
		return nil, fmt.Errorf("%q ends arguments %q without a value: %w", args[ldflags.Index], args, errNoLdflags)
	}
	value := strings.TrimSpace(ldflags.Value)
	if !strings.HasPrefix(value, "-") && strings.Contains(value, "=") {
		return nil, fmt.Errorf("-ldflags value %q: %w", value, errLdflagsPattern)
	}
	for _, field := range strings.Fields(value) {
		if name, _, _ := strings.Cut(strings.TrimLeft(field, "-"), "="); name == "buildid" {
			return nil, fmt.Errorf("-ldflags field %q: %w", field, errLdflagsBuildID)
		}
	}
	return func(buildIDArg string) []string {
		placed := slices.Clone(args)
		flags := buildIDArg
		if value != "" {
			flags += " " + value
		}
		if ldflags.Form == flagValueAttached {
			placed[ldflags.Index] = strings.TrimSuffix(args[ldflags.Index], ldflags.Value) + flags
		} else {
			placed[ldflags.Index+1] = flags
		}
		return placed
	}, nil
}

// childEnv returns env as the KEY=value list for the wrapped tool. It
// replaces %cwd% with cwd only in the values of the hashEnv variables.
func childEnv(env map[string]string, hashEnv []string, cwd string) []string {
	list := make([]string, 0, len(env))
	for k, v := range env {
		if slices.Contains(hashEnv, k) {
			v = strings.ReplaceAll(v, cwdPlaceholder, cwd)
		}
		list = append(list, k+"="+v)
	}
	return list
}
