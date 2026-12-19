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
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// loadArgs returns args with each @file argument before the first "--"
// replaced by the lines of the file, one argument per line. The arguments
// before "--" are the wrapper's own. The arguments from "--" on reach the
// wrapped tool as written. cmd/compile, cmd/asm and cmd/link read an @file
// argument themselves, and actionID hashes it as the lines of its file.
func loadArgs(args []string) ([]string, error) {
	end := slices.Index(args, "--")
	if end < 0 {
		end = len(args)
	}
	loaded, _, err := expandArgsFiles(args[:end])
	if err != nil {
		return nil, fmt.Errorf("expanding wrapper arguments: %w", err)
	}
	return append(loaded, args[end:]...), nil
}

func jsonStreamToArray(r io.Reader, w io.Writer) error {
	var objs []any
	for dec := json.NewDecoder(r); dec.More(); {
		var obj any
		if err := dec.Decode(&obj); err != nil {
			return fmt.Errorf("failed to decode json: %w", err)
		}
		objs = append(objs, obj)
	}
	if err := json.NewEncoder(w).Encode(objs); err != nil {
		return fmt.Errorf("failed to encode json: %w", err)
	}
	return nil
}

func main() {
	args, err := loadArgs(os.Args)
	if err != nil {
		log.Fatalf("Parsing flags: %v", err)
	}
	os.Args = args
	var wrappedBinary = flag.String("go", "", "wrapped go binary")
	var goRoot = flag.String("goroot", "", "go root")
	var defaultGoOS = flag.String("default-goos", "", "default GOOS (if not set by env)")
	var defaultGoArch = flag.String("default-goarch", "", "default GOARCH (if not set by env)")
	var outputFile = flag.String("output", "", "file to redirect stdout to")
	var convertJsonStream = flag.Bool("convert-json-stream", false, "convert json stream to array")
	var gnuBuildID = flag.Bool("gnu-build-id", false, "rewrite a zeroed .note.gnu.build-id in the linked output with the sha256 of that output")
	var actionIDEnv = flag.String("action-id-env", "", "environment variable that holds the path of Buck2's action metadata. The wrapper passes the tool a -buildid. Its action ID is a hash of the metadata's input digests, the tool's arguments, the Go build variables and the --hash-env variables. The wrapper hashes each --hashed-text-input file and argument file by its text, in place of its digest, and adds the identities --tool-id-arg and --cc-id select. Needs --tool-id-arg")
	var buildIDTool = flag.String("buildid-tool", "", "path of the cmd/buildid binary, which the wrapper runs for --main-export and --write-content-id")
	var mainExport = flag.String("main-export", "", "export file of the main package in a link; the wrapper reads that file's build ID and sets the link's -buildid to <action ID>/<that build ID>/<action ID>")
	var writeContentIDFlag = flag.Bool("write-content-id", false, "after the wrapped tool succeeds, cmd/buildid -w writes the -o output's content ID, the last part of its build ID")
	var buildIDLdflags = flag.Bool("buildid-ldflags", false, "put -buildid at the front of the go build -ldflags value, which go build passes to its link. Needs --action-id-env. The go build arguments must hold exactly one -ldflags, and its value must lack a -buildid and must not take the per-package pattern=flags form")
	var hashEnv []string
	flag.Func("hash-env", "environment variable `NAME` whose value the wrapper hashes into the action ID with %cwd% unexpanded, then passes to the tool with %cwd% expanded. Repeat the flag for each variable. Each must be set, and the flag needs --action-id-env", func(name string) error {
		hashEnv = append(hashEnv, name)
		return nil
	})
	var namedPaths []namedPath
	flag.Func("named-path", "named path `NAME=PATH`: the wrapper hashes $NAME in place of each occurrence of PATH that ends a path segment. It replaces occurrences in the arguments, the --hash-env values and the --hashed-text-input texts. Repeat the flag for each path; where two paths match, the longer one wins. Needs --action-id-env", func(value string) error {
		named, err := parseNamedPath(value)
		if err != nil {
			return err
		}
		namedPaths = append(namedPaths, named)
		return nil
	})
	var hashedTextInputs []string
	flag.Func("hashed-text-input", "input file `PATH` whose text contains paths, such as an embedcfg: the wrapper hashes the file's text in place of its digest, with each named path replaced by $NAME. Repeat the flag for each file. Needs --action-id-env", func(path string) error {
		hashedTextInputs = append(hashedTextInputs, path)
		return nil
	})
	var toolIDArgs []string
	flag.Func("tool-id-arg", "argument `ARG` for a run of the wrapped binary ahead of the wrapped command. The wrapper hashes the first line that run prints as the tool's identity, or for a devel toolchain the line's content ID. Repeat the flag for each argument, such as -V=full, or env and GOVERSION. Needs --action-id-env, and --action-id-env needs it", func(arg string) error {
		toolIDArgs = append(toolIDArgs, arg)
		return nil
	})
	var hashCCID = flag.Bool("cc-id", false, "hash the first line the C compiler prints for --version into the action ID. The compiler is the first word of CC, with %cwd% expanded. Needs CC in the environment and --action-id-env")
	flag.Parse()
	unknownArgs := flag.Args()

	if *wrappedBinary == "" {
		log.Fatal("No wrapped binary specified")
	}
	checked := buildIDFlags{
		Placement:        buildIDLeadingArg,
		HashEnv:          hashEnv,
		NamedPaths:       namedPaths,
		HashedTextInputs: hashedTextInputs,
		ToolIDArgs:       toolIDArgs,
		ActionIDEnv:      *actionIDEnv,
		MainExport:       *mainExport,
		WriteContentID:   *writeContentIDFlag,
		BuildIDTool:      *buildIDTool,
	}
	if *buildIDLdflags {
		checked.Placement = buildIDInLdflags
	}
	if *hashCCID {
		checked.HashCC = ccVersionHashed
	}
	if err := checkBuildIDFlags(checked); err != nil {
		log.Fatalf("Parsing flags: %v", err)
	}

	absWrappedBinary, err := filepath.Abs(*wrappedBinary)
	if err != nil {
		log.Fatalf("Resolving wrapped binary %q: %v", *wrappedBinary, err)
	}

	envs := make(map[string]string)
	for _, e := range os.Environ() {
		pair := strings.SplitN(e, "=", 2)
		envs[pair[0]] = pair[1]
	}

	goroot := *goRoot
	if goroot == "" {
		goroot = envs["GOROOT"]
	}

	if os.Getenv("GOOS") == "" && *defaultGoOS != "" {
		envs["GOOS"] = *defaultGoOS
	}
	if os.Getenv("GOARCH") == "" && *defaultGoArch != "" {
		envs["GOARCH"] = *defaultGoArch
	}

	if goroot != "" {
		absGoroot, err := filepath.Abs(goroot)
		if err != nil {
			log.Fatalf("Resolving GOROOT %q: %v", goroot, err)
		}
		envs["GOROOT"] = absGoroot
	}

	if buckScratchPath, ok := envs["BUCK_SCRATCH_PATH"]; ok {
		absBuckScratchPath, err := filepath.Abs(buckScratchPath)
		if err != nil {
			log.Fatalf("Resolving BUCK_SCRATCH_PATH %q: %v", buckScratchPath, err)
		}
		envs["GOCACHE"] = absBuckScratchPath
		envs["TMPDIR"] = absBuckScratchPath
	}

	metadataPath := ""
	if *actionIDEnv != "" {
		metadataPath = envs[*actionIDEnv]
		if metadataPath == "" {
			log.Fatalf("Computing action ID: environment variable %q is unset or empty", *actionIDEnv)
		}
	}

	mainBuildID := ""
	if *mainExport != "" {
		var err error
		mainBuildID, err = readBuildID(*buildIDTool, *mainExport)
		if err != nil {
			log.Fatalf("Computing link build ID: %v", err)
		}
	}

	cwd, err := os.Getwd()
	if err != nil {
		log.Fatalf("Getting current working directory: %v", err)
	}

	wrappedToolID, compilerID, err := identifyTools(checked, absWrappedBinary, envs, cwd)
	if err != nil {
		log.Fatalf("Computing action ID: %v", err)
	}

	unknownArgs, err = toolArgs(unknownArgs, buildIDInputs{
		MetadataPath:     metadataPath,
		Env:              envs,
		HashEnv:          checked.HashEnv,
		NamedPaths:       checked.NamedPaths,
		HashedTextInputs: checked.HashedTextInputs,
		ToolID:           wrappedToolID,
		CCID:             compilerID,
		MainBuildID:      mainBuildID,
		Placement:        checked.Placement,
	}, cwd)
	if err != nil {
		log.Fatalf("Composing tool arguments: %v", err)
	}

	var output *os.File
	if *outputFile == "" {
		output = os.Stdout
	} else {
		output, err = os.Create(*outputFile)
		if err != nil {
			log.Fatalf("Creating output file %q: %v", *outputFile, err)
		}
		defer output.Close()
	}

	cmd := exec.Command(absWrappedBinary, unknownArgs...)
	cmd.Env = childEnv(envs, checked.HashEnv, cwd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Fatalf("Creating stdout pipe: %v", err)
	}
	defer stdout.Close()

	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		log.Fatalf("Starting %q: %v", absWrappedBinary, err)
	}

	if *convertJsonStream {
		if err := jsonStreamToArray(stdout, output); err != nil {
			log.Fatalf("Converting JSON stream: %v", err)
		}
	} else {
		if _, err := io.Copy(output, stdout); err != nil {
			log.Fatalf("Copying stdout: %v", err)
		}
	}

	err = cmd.Wait()
	if err != nil {
		exitCode := 1
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		}
		fmt.Fprintf(os.Stderr, "Running %q: %v\n", absWrappedBinary, err)
		os.Exit(exitCode)
	}

	if *gnuBuildID || *writeContentIDFlag {
		out := outputPath(unknownArgs)
		if out == "" {
			log.Fatalf("Writing build IDs: the tool arguments %q lack an -o output", unknownArgs)
		}
		if *gnuBuildID {
			if err := setGNUBuildID(out); err != nil {
				log.Fatalf("Setting GNU build ID in %q: %v", out, err)
			}
		}
		if *writeContentIDFlag {
			if err := writeContentID(*buildIDTool, out); err != nil {
				log.Fatalf("Finishing link output %q: %v", out, err)
			}
		}
	}
}
