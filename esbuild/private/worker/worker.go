package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/evanw/esbuild/pkg/api"
	"golang.org/x/sys/unix"
)

const (
	maxInlineBytes  = 1 << 20
	maxRequestBytes = 64 << 20
	maxDiskBytes    = 512 << 20
	maxWarningBytes = 64 << 10
)

type request struct {
	args []string
	id   int32
}

type response struct {
	id     int32
	exit   int32
	output string
	inline []byte
	disk   bool
}

type options struct {
	entry, js, sourceMap, metrics, tree string
	stock                               bool
}

func main() {
	root, err := parseStartup(os.Args[1:])
	if err == nil {
		err = serve(os.Stdin, os.Stdout, root)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func parseStartup(args []string) (string, error) {
	var root string
	var persistent bool
	for _, arg := range args {
		switch {
		case arg == "--persistent_worker":
			if persistent {
				return "", errors.New("duplicate --persistent_worker")
			}
			persistent = true
		case strings.HasPrefix(arg, "--private-input-root="):
			if root != "" {
				return "", errors.New("duplicate --private-input-root")
			}
			root = strings.TrimPrefix(arg, "--private-input-root=")
		default:
			return "", fmt.Errorf("unknown startup argument %q", arg)
		}
	}
	if !persistent || root == "" || filepath.IsAbs(root) || strings.ContainsAny(root, "\x00\\") || filepath.Clean(root) != root {
		return "", errors.New("expected --persistent_worker and a normalized relative --private-input-root")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	privateRoot := filepath.Join(cwd, root)
	info, err := os.Lstat(privateRoot)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("private input root is not a directory")
	}
	return privateRoot, nil
}

// Only complete, length-delimited requests get a response. A corrupt frame
// cannot be resynchronized safely, so it terminates the worker.
func serve(in io.Reader, out io.Writer, privateRoot string) error {
	r := bufio.NewReader(in)
	w := bufio.NewWriter(out)
	for {
		frame, err := readFrame(r)
		if errors.Is(err, io.EOF) {
			return w.Flush()
		}
		if err != nil {
			return err
		}
		req, err := parseRequest(frame)
		resp := response{id: req.id}
		if err != nil {
			resp.exit, resp.output = 1, err.Error()
		} else {
			resp = build(req, privateRoot)
		}
		if err := writeFrame(w, encodeResponse(resp)); err != nil {
			return err
		}
		if err := w.Flush(); err != nil {
			return err
		}
	}
}

func readFrame(r *bufio.Reader) ([]byte, error) {
	var size uint64
	for i := 0; i < 5; i++ {
		b, err := r.ReadByte()
		if err != nil {
			if i != 0 && errors.Is(err, io.EOF) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if i == 4 && b > 15 {
			return nil, errors.New("invalid frame length")
		}
		size |= uint64(b&0x7f) << (7 * i)
		if b < 0x80 {
			if size > maxRequestBytes {
				return nil, errors.New("request frame too large")
			}
			frame := make([]byte, int(size))
			_, err := io.ReadFull(r, frame)
			return frame, err
		}
	}
	return nil, errors.New("invalid frame length")
}

func writeFrame(w io.Writer, data []byte) error {
	var prefix []byte
	prefix = appendVarint(prefix, uint64(len(data)))
	if _, err := w.Write(prefix); err != nil {
		return err
	}
	_, err := w.Write(data)
	return err
}

func appendVarint(dst []byte, n uint64) []byte {
	for n >= 0x80 {
		dst = append(dst, byte(n)|0x80)
		n >>= 7
	}
	return append(dst, byte(n))
}

func appendBytes(dst []byte, field uint64, value []byte) []byte {
	dst = appendVarint(dst, field<<3|2)
	dst = appendVarint(dst, uint64(len(value)))
	return append(dst, value...)
}

func appendInt(dst []byte, field uint64, value uint64) []byte {
	dst = appendVarint(dst, field<<3)
	return appendVarint(dst, value)
}

func readVarint(src []byte, pos *int) (uint64, error) {
	var value uint64
	for i := 0; i < 10; i++ {
		if *pos == len(src) {
			return 0, io.ErrUnexpectedEOF
		}
		b := src[*pos]
		*pos++
		if i == 9 && b > 1 {
			return 0, errors.New("protobuf varint overflow")
		}
		value |= uint64(b&0x7f) << (7 * i)
		if b < 0x80 {
			return value, nil
		}
	}
	return 0, errors.New("protobuf varint overflow")
}

func readBytes(src []byte, pos *int) ([]byte, error) {
	n, err := readVarint(src, pos)
	if err != nil {
		return nil, err
	}
	if n > uint64(len(src)-*pos) {
		return nil, io.ErrUnexpectedEOF
	}
	value := src[*pos : *pos+int(n)]
	*pos += int(n)
	return value, nil
}

func validateInput(data []byte) error {
	var seenPath, seenDigest bool
	for pos := 0; pos < len(data); {
		tag, err := readVarint(data, &pos)
		if err != nil {
			return err
		}
		if tag != 10 && tag != 18 {
			return fmt.Errorf("unknown input field %d", tag>>3)
		}
		if tag == 10 && seenPath || tag == 18 && seenDigest {
			return errors.New("duplicate input field")
		}
		if _, err := readBytes(data, &pos); err != nil {
			return err
		}
		seenPath, seenDigest = seenPath || tag == 10, seenDigest || tag == 18
	}
	return nil
}

func validatePrivateLink(data []byte) error {
	var seenPath, seenTarget bool
	for pos := 0; pos < len(data); {
		tag, err := readVarint(data, &pos)
		if err != nil {
			return err
		}
		if tag != 10 && tag != 18 {
			return fmt.Errorf("unknown private link field %d", tag>>3)
		}
		if tag == 10 && seenPath || tag == 18 && seenTarget {
			return errors.New("duplicate private link field")
		}
		if _, err := readBytes(data, &pos); err != nil {
			return err
		}
		seenPath, seenTarget = seenPath || tag == 10, seenTarget || tag == 18
	}
	return nil
}

func validateNamespace(data []byte) error {
	var seenSparse, seenReads bool
	for pos := 0; pos < len(data); {
		tag, err := readVarint(data, &pos)
		if err != nil {
			return err
		}
		switch tag {
		case 10, 18, 26: // files, links, staged_files
			value, err := readBytes(data, &pos)
			if err != nil {
				return err
			}
			if tag == 18 {
				if err := validatePrivateLink(value); err != nil {
					return err
				}
			}
		case 32, 40: // sparse_stage, collect_reads
			if tag == 32 && seenSparse || tag == 40 && seenReads {
				return errors.New("duplicate private namespace field")
			}
			value, err := readVarint(data, &pos)
			if err != nil || value > 1 {
				return errors.New("invalid private namespace boolean")
			}
			seenSparse, seenReads = seenSparse || tag == 32, seenReads || tag == 40
		default:
			return fmt.Errorf("unknown private namespace field %d", tag>>3)
		}
	}
	return nil
}

func parseRequest(data []byte) (request, error) {
	var req request
	var seenID, seenNamespace bool
	for pos := 0; pos < len(data); {
		tag, err := readVarint(data, &pos)
		if err != nil {
			return req, err
		}
		switch tag {
		case 10: // arguments
			value, err := readBytes(data, &pos)
			if err != nil {
				return req, err
			}
			req.args = append(req.args, string(value))
		case 18: // Bazel's optional input digests; not needed for the build.
			value, err := readBytes(data, &pos)
			if err != nil {
				return req, err
			}
			if err := validateInput(value); err != nil {
				return req, err
			}
		case 24: // request_id
			if seenID {
				return req, errors.New("duplicate request_id")
			}
			seenID = true
			id, err := readVarint(data, &pos)
			if err != nil || id > 0x7fffffff {
				return req, errors.New("invalid request_id")
			}
			req.id = int32(id)
		case 32: // cancellation is not supported by this singleplex worker.
			return req, errors.New("cancel requests are not supported")
		case 40: // verbosity
			if _, err := readVarint(data, &pos); err != nil {
				return req, err
			}
		case 58: // clone-private namespace; Bazel already validated the grant.
			if seenNamespace {
				return req, errors.New("duplicate private namespace")
			}
			seenNamespace = true
			value, err := readBytes(data, &pos)
			if err != nil {
				return req, err
			}
			if err := validateNamespace(value); err != nil {
				return req, err
			}
		default:
			return req, fmt.Errorf("unsupported WorkRequest field %d", tag>>3)
		}
	}
	return req, nil
}

func encodeResponse(resp response) []byte {
	var data []byte
	data = appendInt(data, 1, uint64(resp.exit))
	if resp.output != "" {
		data = appendBytes(data, 2, []byte(resp.output))
	}
	data = appendInt(data, 3, uint64(resp.id))
	if resp.inline != nil {
		data = appendBytes(data, 5, resp.inline)
	}
	if resp.disk {
		data = appendInt(data, 10, 1)
	}
	return data
}

func varintSize(n uint64) int {
	size := 1
	for n >= 0x80 {
		n >>= 7
		size++
	}
	return size
}

type outputDir struct {
	fd, parent int
	name       string
	created    bool
}

type outputFile struct {
	parent int
	name   string
}

// All filesystem operations after opening the cwd are relative to directory
// descriptors. O_NOFOLLOW rejects symlinked parents and leaves, but a held FD
// cannot prevent an external process from moving an already-open directory.
func writeDiskOutputs(privateRoot string, outputs map[string][]byte, names []string) (retErr error) {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	if filepath.Base(cwd) != "_main" || filepath.Base(filepath.Dir(cwd)) != "execroot" ||
		filepath.Clean(privateRoot) != filepath.Join(filepath.Dir(filepath.Dir(cwd)), "inputs") {
		return errors.New("disk outputs require private inputs at ../../inputs from execroot/_main")
	}
	cwdFD, err := unix.Open(".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(cwdFD)
	rootFD, err := unix.Openat(cwdFD, "../..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(rootFD)
	inputFD, err := unix.Openat(rootFD, "inputs", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	inputFile := os.NewFile(uintptr(inputFD), "inputs")
	inputInfo, statErr := inputFile.Stat()
	closeErr := inputFile.Close()
	privateInfo, err := os.Stat(privateRoot)
	if statErr != nil {
		return statErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err != nil || !os.SameFile(inputInfo, privateInfo) {
		return errors.New("private input root differs from worker inputs")
	}

	dirs := map[string]int{"": rootFD}
	var opened []outputDir
	var created []outputFile
	defer func() {
		if retErr != nil {
			for i := len(created) - 1; i >= 0; i-- {
				retErr = errors.Join(retErr, unix.Unlinkat(created[i].parent, created[i].name, 0))
			}
			for i := len(opened) - 1; i >= 0; i-- {
				if opened[i].created {
					retErr = errors.Join(retErr, unix.Unlinkat(opened[i].parent, opened[i].name, unix.AT_REMOVEDIR))
				}
			}
		}
		for i := len(opened) - 1; i >= 0; i-- {
			unix.Close(opened[i].fd)
		}
	}()
	for _, name := range names {
		if !normalizedRelative(name) {
			return fmt.Errorf("invalid disk output path %q", name)
		}
		parent := "out"
		if dir := path.Dir(name); dir != "." {
			parent += "/" + dir
		}
		current := ""
		for _, part := range strings.Split(parent, "/") {
			next := part
			if current != "" {
				next = current + "/" + part
			}
			if _, ok := dirs[next]; !ok {
				parentFD := dirs[current]
				fd, openErr := unix.Openat(parentFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				made := false
				if errors.Is(openErr, unix.ENOENT) {
					if err := unix.Mkdirat(parentFD, part, 0700); err != nil {
						if !errors.Is(err, unix.EEXIST) {
							return err
						}
					} else {
						made = true
					}
					fd, openErr = unix.Openat(parentFD, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				}
				if openErr != nil {
					return fmt.Errorf("unsafe output directory %q: %w", next, openErr)
				}
				dirs[next] = fd
				opened = append(opened, outputDir{fd: fd, parent: parentFD, name: part, created: made})
			}
			current = next
		}
		leaf := path.Base(name)
		fd, err := unix.Openat(dirs[current], leaf, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0666)
		if err != nil {
			return fmt.Errorf("unsafe or existing output %q: %w", name, err)
		}
		created = append(created, outputFile{parent: dirs[current], name: leaf})
		file := os.NewFile(uintptr(fd), name)
		_, writeErr := file.Write(outputs[name])
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return fmt.Errorf("writing output %q: %w", name, err)
		}
	}
	return nil
}

func normalizedRelative(value string) bool {
	return value != "" && value != "." && value != ".." &&
		!strings.HasPrefix(value, "../") && !strings.ContainsAny(value, "\\\x00") &&
		!strings.Contains(strings.Split(value, "/")[0], ":") &&
		!path.IsAbs(value) && !filepath.IsAbs(value) && path.Clean(value) == value
}

func stockMetafileBytes(raw string) ([]byte, error) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return nil, err
	}
	// esbuild's Go API indents and escapes Unicode; the stock JS launcher
	// writes JSON.stringify(result.metafile). Re-encode strings while retaining
	// esbuild's field order and numeric values.
	src := compact.Bytes()
	out := make([]byte, 0, len(src))
	const hex = "0123456789abcdef"
	for i := 0; i < len(src); i++ {
		if src[i] != '"' {
			out = append(out, src[i])
			continue
		}
		start := i
		for i++; i < len(src); i++ {
			if src[i] == '\\' {
				i++
			} else if src[i] == '"' {
				break
			}
		}
		if i >= len(src) {
			return nil, errors.New("unterminated esbuild metafile string")
		}
		if bytes.IndexByte(src[start:i+1], '\\') < 0 {
			out = append(out, src[start:i+1]...)
			continue
		}
		var text string
		if err := json.Unmarshal(src[start:i+1], &text); err != nil {
			return nil, err
		}
		if strings.ContainsRune(text, utf8.RuneError) &&
			bytes.Contains(bytes.ToLower(src[start:i+1]), []byte(`\ud`)) {
			return nil, errors.New("unsupported unpaired surrogate in esbuild metafile")
		}
		out = append(out, '"')
		for _, r := range text {
			switch r {
			case '"', '\\':
				out = append(out, '\\', byte(r))
			case '\b':
				out = append(out, '\\', 'b')
			case '\t':
				out = append(out, '\\', 't')
			case '\n':
				out = append(out, '\\', 'n')
			case '\f':
				out = append(out, '\\', 'f')
			case '\r':
				out = append(out, '\\', 'r')
			default:
				if r < 0x20 {
					out = append(out, '\\', 'u', '0', '0', hex[r>>4], hex[r&15])
				} else {
					var buf [utf8.UTFMax]byte
					n := utf8.EncodeRune(buf[:], r)
					out = append(out, buf[:n]...)
				}
			}
		}
		out = append(out, '"')
	}
	return out, nil
}

func parseOptions(args []string) (options, error) {
	var opts options
	seen := make(map[string]bool)
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if !ok || (key != "--entry" && key != "--js" && key != "--map" && key != "--metrics" && key != "--tree" && key != "--mode") {
			return opts, fmt.Errorf("unknown argument %q", arg)
		}
		if seen[key] {
			return opts, fmt.Errorf("duplicate argument %s", key)
		}
		seen[key] = true
		if key == "--mode" {
			if value != "stock" {
				return opts, fmt.Errorf("unsupported mode %q", value)
			}
			opts.stock = true
			continue
		}
		if !normalizedRelative(value) {
			return opts, fmt.Errorf("invalid relative path for %s: %q", key, value)
		}
		switch key {
		case "--entry":
			opts.entry = value
		case "--js":
			opts.js = value
		case "--map":
			opts.sourceMap = value
		case "--metrics":
			opts.metrics = value
		case "--tree":
			opts.tree = value
		}
	}
	if opts.entry == "" || opts.js == "" || opts.sourceMap == "" {
		return opts, errors.New("--entry, --js and --map are required")
	}
	if opts.stock && opts.sourceMap != opts.js+".map" {
		return opts, errors.New("stock mode requires --map to be --js plus .map")
	}
	if opts.stock && opts.tree != "" {
		return opts, errors.New("stock mode does not support output trees")
	}
	if opts.js == opts.sourceMap || (opts.metrics != "" && (opts.metrics == opts.js || opts.metrics == opts.sourceMap)) {
		return opts, errors.New("duplicate direct output path")
	}
	paths := []string{opts.js, opts.sourceMap, opts.metrics}
	if opts.tree != "" {
		for _, name := range paths {
			if name != "" && !strings.HasPrefix(name, opts.tree+"/") {
				return opts, fmt.Errorf("output %q is outside declared tree %q", name, opts.tree)
			}
		}
	}
	for i, a := range paths {
		if a == "" {
			continue
		}
		for _, b := range paths[i+1:] {
			if b != "" && (strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")) {
				return opts, errors.New("overlapping direct output paths")
			}
		}
	}
	return opts, nil
}

// Resolve a staged symlink component by component. Checking only Clean(link)
// is unsafe: "link/.." can escape after the OS follows link.
func resolveStagedLink(root, name string) error {
	rel, err := filepath.Rel(root, name)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("symlink escapes private input root: %s", name)
	}
	remaining := strings.Split(rel, string(filepath.Separator))
	var parts []string
	hops := 0
	for len(remaining) != 0 {
		part := remaining[0]
		remaining = remaining[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parts) == 0 {
				return fmt.Errorf("symlink escapes private input root: %s", name)
			}
			parts = parts[:len(parts)-1]
			continue
		}
		candidate := filepath.Join(root, filepath.Join(parts...), part)
		info, err := os.Lstat(candidate)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			parts = append(parts, part)
			continue
		}
		hops++
		if hops > 40 {
			return fmt.Errorf("symlink cycle in private input root: %s", name)
		}
		target, err := os.Readlink(candidate)
		if err != nil {
			return err
		}
		if filepath.IsAbs(target) {
			if target != root && !strings.HasPrefix(target, root+string(filepath.Separator)) {
				return fmt.Errorf("symlink escapes private input root: %s", name)
			}
			target = strings.TrimPrefix(strings.TrimPrefix(target, root), string(filepath.Separator))
			parts = nil
		}
		remaining = append(strings.Split(target, string(filepath.Separator)), remaining...)
	}
	return nil
}

func scanStagedDirectory(root, dir string, pending *[]string) (retErr error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), dir)
	defer func() { retErr = errors.Join(retErr, f.Close()) }()
	for {
		entries, readErr := f.ReadDir(256)
		for _, entry := range entries {
			name := filepath.Join(dir, entry.Name())
			if entry.Type()&os.ModeSymlink != 0 {
				if err := resolveStagedLink(root, name); err != nil {
					return err
				}
			} else if entry.IsDir() {
				*pending = append(*pending, name)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return readErr
		}
	}
}

func scanStagedLinks(root string) error {
	pending := []string{root}
	for len(pending) != 0 {
		last := len(pending) - 1
		dir := pending[last]
		pending = pending[:last]
		if err := scanStagedDirectory(root, dir, &pending); err != nil {
			return err
		}
	}
	return nil
}

func build(req request, privateRoot string) response {
	resp := response{id: req.id, exit: 1}
	opts, err := parseOptions(req.args)
	if err != nil {
		resp.output = err.Error()
		return resp
	}
	physicalRoot, err := filepath.EvalSymlinks(privateRoot)
	if err != nil {
		resp.output = err.Error()
		return resp
	}
	// Scan all inputs on each request, without following directory symlinks.
	if err := scanStagedLinks(physicalRoot); err != nil {
		resp.output = err.Error()
		return resp
	}
	// Match the stock launcher's bin-relative coordinates for metafile keys and
	// source maps; other profiles keep their private-root working directory.
	virtualOutput := opts.js
	workingDir := physicalRoot
	if opts.stock && strings.HasPrefix(virtualOutput, "bazel-out/") {
		parts := strings.SplitN(virtualOutput, "/", 4)
		if len(parts) != 4 || parts[1] == "" || parts[2] != "bin" {
			resp.output = "unsupported Bazel bin output path"
			return resp
		}
		binPrefix := strings.Join(parts[:3], "/") + "/"
		// The stock launcher runs from Bazel's bin directory. Keep that
		// coordinate system even if an entry lies outside the bin tree.
		workingDir = filepath.Join(physicalRoot, filepath.FromSlash(binPrefix))
		virtualOutput = parts[3]
	}
	jsFile := filepath.Join(workingDir, filepath.FromSlash(virtualOutput))
	buildOptions := api.BuildOptions{
		AbsWorkingDir:    workingDir,
		EntryPoints:      []string{filepath.Join(physicalRoot, filepath.FromSlash(opts.entry))},
		Outfile:          jsFile,
		Bundle:           true,
		Packages:         api.PackagesExternal,
		Platform:         api.PlatformNode,
		PreserveSymlinks: true,
		Sourcemap:        api.SourceMapExternal,
		Metafile:         opts.metrics != "",
		Write:            false,
		LogLevel:         api.LogLevelSilent,
	}
	if opts.stock {
		buildOptions.Packages = api.PackagesDefault
		buildOptions.Platform = api.PlatformBrowser
		buildOptions.Target = api.ES2015
		buildOptions.PreserveSymlinks = false
		buildOptions.Sourcemap = api.SourceMapLinked
		buildOptions.SourcesContent = api.SourcesContentExclude
		buildOptions.IgnoreAnnotations = true
		buildOptions.TsconfigRaw = "{}"
	}
	result := api.Build(buildOptions)
	if len(result.Errors) != 0 {
		resp.output = api.FormatMessages(result.Errors, api.FormatMessagesOptions{Kind: api.ErrorMessage, Color: false})[0]
		return resp
	}
	if len(result.Warnings) != 0 {
		resp.output = strings.Join(api.FormatMessages(result.Warnings, api.FormatMessagesOptions{Kind: api.WarningMessage, Color: false}), "")
		if len(resp.output) > maxWarningBytes {
			resp.output = "esbuild warnings exceed 64 KiB"
			return resp
		}
	}
	if len(result.OutputFiles) != 2 {
		resp.output = fmt.Sprintf("expected js and map from esbuild, got %d files", len(result.OutputFiles))
		return resp
	}
	outputs := map[string][]byte{}
	for _, file := range result.OutputFiles {
		switch filepath.Clean(file.Path) {
		case jsFile:
			outputs[opts.js] = file.Contents
		case jsFile + ".map":
			outputs[opts.sourceMap] = file.Contents
		default:
			resp.output = "undeclared esbuild output: " + file.Path
			return resp
		}
	}
	if len(outputs) != 2 {
		resp.output = "missing esbuild output"
		return resp
	}
	if opts.metrics != "" {
		if opts.stock {
			contents, err := stockMetafileBytes(result.Metafile)
			if err != nil {
				resp.output = "invalid esbuild metafile: " + err.Error()
				return resp
			}
			outputs[opts.metrics] = contents
		} else {
			outputs[opts.metrics] = []byte(result.Metafile)
		}
	}
	names := []string{opts.js, opts.sourceMap}
	if opts.metrics != "" {
		names = append(names, opts.metrics)
	}
	var inlineSize, diskSize uint64
	for _, name := range names {
		contentSize := uint64(len(outputs[name]))
		entrySize := uint64(1+varintSize(uint64(len(name)))+len(name)+1+varintSize(contentSize)) + contentSize
		inlineSize += uint64(1+varintSize(entrySize)) + entrySize
		diskSize += contentSize
	}
	if opts.tree != "" || inlineSize > maxInlineBytes {
		if diskSize > maxDiskBytes {
			resp.output = "disk output exceeds 512 MiB"
			return resp
		}
		if err := writeDiskOutputs(privateRoot, outputs, names); err != nil {
			resp.output = err.Error()
			return resp
		}
		resp.exit, resp.disk = 0, true
		return resp
	}
	var payload []byte
	for _, name := range names {
		var entry []byte
		entry = appendBytes(entry, 1, []byte(name))
		entry = appendBytes(entry, 2, outputs[name])
		next := appendBytes(nil, 1, entry)
		payload = append(payload, next...)
	}
	resp.exit = 0
	resp.inline = payload
	return resp
}
