package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/evanw/esbuild/pkg/api"
	"golang.org/x/sys/unix"
)

func requestBytes(id uint64, args ...string) []byte {
	var data []byte
	for _, arg := range args {
		data = appendBytes(data, 1, []byte(arg))
	}
	return appendInt(data, 3, id)
}

func frameBytes(data []byte) []byte {
	var b bytes.Buffer
	_ = writeFrame(&b, data)
	return b.Bytes()
}

func decodeResponse(data []byte) (response, error) {
	var resp response
	var seenExit, seenID, seenInline, seenDisk bool
	for pos := 0; pos < len(data); {
		tag, err := readVarint(data, &pos)
		if err != nil {
			return resp, err
		}
		switch tag {
		case 8, 24:
			n, err := readVarint(data, &pos)
			if err != nil || n > 0x7fffffff {
				return resp, errors.New("invalid response integer")
			}
			if tag == 8 {
				if seenExit {
					return resp, errors.New("duplicate exit_code")
				}
				seenExit, resp.exit = true, int32(n)
			} else {
				if seenID {
					return resp, errors.New("duplicate request_id")
				}
				seenID, resp.id = true, int32(n)
			}
		case 18, 42:
			value, err := readBytes(data, &pos)
			if err != nil {
				return resp, err
			}
			if tag == 18 {
				resp.output = string(value)
			} else {
				if seenInline {
					return resp, errors.New("duplicate inline_output")
				}
				seenInline, resp.inline = true, value
			}
		case 80:
			value, err := readVarint(data, &pos)
			if err != nil || value != 1 || seenDisk {
				return resp, errors.New("invalid clone_private_direct_file_outputs")
			}
			seenDisk, resp.disk = true, true
		default:
			return resp, errors.New("unknown response field")
		}
	}
	if !seenExit || !seenID {
		return resp, errors.New("missing required response fields")
	}
	if seenDisk && (seenInline || resp.exit != 0) {
		return resp, errors.New("disk response cannot include inline output or an error")
	}
	return resp, nil
}

func decodeInline(payload []byte) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for pos := 0; pos < len(payload); {
		tag, err := readVarint(payload, &pos)
		if err != nil || tag != 10 {
			return nil, errors.New("invalid inline entry tag")
		}
		entry, err := readBytes(payload, &pos)
		if err != nil {
			return nil, err
		}
		var name string
		var content []byte
		for at := 0; at < len(entry); {
			field, err := readVarint(entry, &at)
			if err != nil {
				return nil, err
			}
			value, err := readBytes(entry, &at)
			if err != nil {
				return nil, err
			}
			switch field {
			case 10:
				name = string(value)
			case 18:
				content = value
			default:
				return nil, errors.New("invalid inline field")
			}
		}
		if name == "" || content == nil || files[name] != nil {
			return nil, errors.New("missing or duplicate output")
		}
		files[name] = content
	}
	return files, nil
}

type boundedOutput struct {
	bytes.Buffer
	limit int
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, errors.New("external worker output exceeded limit")
	}
	return b.Buffer.Write(p)
}

func TestCrossBuiltWorkerBinary(t *testing.T) {
	bin, set := os.LookupEnv("ESBUILD_WORKER_BIN")
	if !set {
		t.Skip("set ESBUILD_WORKER_BIN to smoke-test a cross-built executable")
	}
	if !filepath.IsAbs(bin) {
		t.Fatalf("ESBUILD_WORKER_BIN must be an absolute path: %q", bin)
	}
	fixture, err := os.MkdirTemp(".", "artifact-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	if err := os.WriteFile(filepath.Join(fixture, "main.js"), []byte("console.log('artifact-smoke-42');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const js, sourceMap = "dist/app.js", "dist/app.js.map"
	var input bytes.Buffer
	for _, data := range [][]byte{
		requestBytes(81, "--entry=main.js", "--js="+js, "--map="+sourceMap),
		requestBytes(82, "--entry=../outside.js", "--js="+js, "--map="+sourceMap),
	} {
		if err := writeFrame(&input, data); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--private-input-root="+filepath.Base(fixture), "--persistent_worker")
	cmd.Stdin = &input
	cmd.WaitDelay = time.Second
	stdout := &boundedOutput{limit: 2 << 20}
	stderr := &boundedOutput{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("cross-built worker failed: %v (stderr: %s)", err, stderr.String())
	}
	r := bufio.NewReader(bytes.NewReader(stdout.Bytes()))
	frame, err := readFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := decodeResponse(frame)
	if err != nil || resp.id != 81 || resp.exit != 0 || resp.output != "" || resp.disk {
		t.Fatalf("bad success response: %+v, %v", resp, err)
	}
	files, err := decodeInline(resp.inline)
	if err != nil || len(files) != 2 || !bytes.Contains(files[js], []byte("artifact-smoke-42")) {
		t.Fatalf("missing JS/map outputs: %v, %v", files, err)
	}
	var source struct {
		Sources []string `json:"sources"`
	}
	if err := json.Unmarshal(files[sourceMap], &source); err != nil || len(source.Sources) != 1 || source.Sources[0] != "../main.js" {
		t.Fatalf("invalid source map: %+v, %v", source, err)
	}
	frame, err = readFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = decodeResponse(frame)
	if err != nil || resp.id != 82 || resp.exit != 1 || !strings.Contains(resp.output, "invalid relative path for --entry") || resp.inline != nil || resp.disk {
		t.Fatalf("traversal was not rejected: %+v, %v", resp, err)
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing protocol data: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture, "dist")); !os.IsNotExist(err) {
		t.Fatalf("worker wrote output files: %v", err)
	}
}

func TestWorkerOutputParitySameProcess(t *testing.T) {
	// Make fixtures only inside the prototype directory, not a global temp root.
	fixture, err := os.MkdirTemp(".", "fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	dir := filepath.Base(fixture)
	if err := os.WriteFile(filepath.Join(fixture, "dep.js"), []byte("export const x = 42;\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "main.js"), []byte("import {x} from './dep.js'; import fs from 'fs'; console.log(x, fs);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	entry, js, sourceMap := "main.js", dir+"/dist/app.js", dir+"/dist/app.js.map"
	baseArgs := []string{"--entry=" + entry, "--js=" + js, "--map=" + sourceMap}
	metrics := dir + "/dist/meta.json"
	var input bytes.Buffer
	namespace := appendBytes(nil, 1, []byte("main.js"))
	namespace = appendBytes(namespace, 1, []byte("dep.js"))
	first := appendBytes(requestBytes(12, append(baseArgs, "--metrics="+metrics)...), 7, namespace)
	if err := writeFrame(&input, first); err != nil {
		t.Fatal(err)
	}
	second := appendBytes(requestBytes(13, baseArgs...), 7, namespace)
	if err := writeFrame(&input, second); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	privateRoot, err := parseStartup([]string{"--private-input-root=" + dir, "--persistent_worker"})
	if err != nil {
		t.Fatal(err)
	}
	if err := serve(&input, &output, privateRoot); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(&output)
	for _, tc := range []struct {
		id      int32
		metrics bool
	}{{12, true}, {13, false}} {
		frame, err := readFrame(r)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := decodeResponse(frame)
		if err != nil || resp.id != tc.id || resp.exit != 0 || resp.output != "" || resp.disk {
			t.Fatalf("bad response: %+v, %v", resp, err)
		}
		files, err := decodeInline(resp.inline)
		if err != nil {
			t.Fatal(err)
		}
		want := api.Build(api.BuildOptions{
			AbsWorkingDir: privateRoot, EntryPoints: []string{filepath.Join(privateRoot, entry)},
			Outfile: filepath.Join(privateRoot, js), Bundle: true, Packages: api.PackagesExternal,
			Platform: api.PlatformNode, PreserveSymlinks: true, Sourcemap: api.SourceMapExternal,
			Metafile: tc.metrics, Write: false, LogLevel: api.LogLevelSilent,
		})
		if len(want.Errors) != 0 || len(want.Warnings) != 0 || len(want.OutputFiles) != 2 {
			t.Fatalf("reference build had errors or warnings: errors=%+v warnings=%+v", want.Errors, want.Warnings)
		}
		count := 2
		if tc.metrics {
			count++
			if !bytes.Equal(files[metrics], []byte(want.Metafile)) {
				t.Fatal("metafile differs from direct esbuild build")
			}
		}
		if len(files) != count {
			t.Fatalf("expected %d inline files, got %v", count, files)
		}
		for _, f := range want.OutputFiles {
			name := js
			if strings.HasSuffix(f.Path, ".map") {
				name = sourceMap
			}
			if !bytes.Equal(files[name], f.Contents) {
				t.Fatalf("%s differs from direct esbuild build", name)
			}
		}
		var parsed struct {
			Sources []string `json:"sources"`
		}
		if err := json.Unmarshal(files[sourceMap], &parsed); err != nil {
			t.Fatalf("invalid source map: %v", err)
		}
		if len(parsed.Sources) == 0 {
			t.Fatal("source map has no sources")
		}
		for _, source := range parsed.Sources {
			if filepath.IsAbs(source) || strings.Contains(source, "/inputs/") {
				t.Fatalf("staging path leaked into source map: %q", source)
			}
		}
		entrySource, err := filepath.Rel(filepath.Dir(filepath.Join(privateRoot, js)), filepath.Join(privateRoot, entry))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(parsed.Sources, "\n"), filepath.ToSlash(entrySource)) {
			t.Fatalf("source map %v does not refer to entry as %q", parsed.Sources, entrySource)
		}
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing protocol data: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fixture, "dist")); !os.IsNotExist(err) {
		t.Fatalf("worker wrote output files: %v", err)
	}
}

func TestStockModeOutputParity(t *testing.T) {
	fixture, err := os.MkdirTemp(".", "stock-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	const binDir = "bazel-out/darwin_arm64-fastbuild/bin"
	for _, dir := range []string{"src", "node_modules", "store/pkg", binDir} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "src/main.tsx"), []byte("import { value } from 'pkg'; const element = <div>{value}</div>; async function read() { return value; } console.log(element, read());\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src/tsconfig.json"), []byte(`{"compilerOptions":{"jsx":"preserve"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "store/pkg/index.js"), []byte("export const value = 42;\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../store/pkg", filepath.Join(root, "node_modules/pkg")); err != nil {
		t.Fatal(err)
	}
	entry, js := "src/main.tsx", binDir+"/dist/app.js"
	sourceMap := js + ".map"
	args := []string{"--entry=" + entry, "--js=" + js, "--map=" + sourceMap, "--mode=stock"}
	resp := build(request{id: 40, args: args}, root)
	if resp.id != 40 || resp.exit != 0 || resp.output != "" || resp.disk || resp.inline == nil {
		t.Fatalf("stock mode failed: %+v", resp)
	}
	files, err := decodeInline(resp.inline)
	if err != nil || len(files) != 2 {
		t.Fatalf("invalid stock outputs: %v, %v", files, err)
	}
	want := api.Build(api.BuildOptions{
		AbsWorkingDir: filepath.Join(root, binDir), EntryPoints: []string{filepath.Join(root, entry)},
		Outfile: filepath.Join(root, js), Bundle: true, Packages: api.PackagesDefault,
		Platform: api.PlatformBrowser, Target: api.ES2015, PreserveSymlinks: false,
		Sourcemap: api.SourceMapLinked, SourcesContent: api.SourcesContentExclude,
		IgnoreAnnotations: true, TsconfigRaw: "{}", Write: false, LogLevel: api.LogLevelSilent,
	})
	if len(want.Errors) != 0 || len(want.Warnings) != 0 || len(want.OutputFiles) != 2 {
		t.Fatalf("reference build had errors or warnings: errors=%+v warnings=%+v", want.Errors, want.Warnings)
	}
	for _, f := range want.OutputFiles {
		name := js
		wantPath := filepath.Join(root, js)
		if strings.HasSuffix(f.Path, ".map") {
			name = sourceMap
			wantPath += ".map"
		}
		if filepath.Clean(f.Path) != wantPath {
			t.Fatalf("unexpected esbuild API output path: %s", f.Path)
		}
		if !bytes.Equal(files[name], f.Contents) {
			t.Fatalf("stock output %s differs from esbuild API", name)
		}
	}
	if !bytes.Contains(files[js], []byte("sourceMappingURL=app.js.map")) ||
		!bytes.Contains(files[js], []byte("42")) || !bytes.Contains(files[js], []byte("React.createElement")) ||
		bytes.Contains(files[js], []byte("async function read")) {
		t.Fatalf("stock defaults were not applied: %s", files[js])
	}
	var parsed struct {
		Sources        []string `json:"sources"`
		SourcesContent []string `json:"sourcesContent"`
	}
	if err := json.Unmarshal(files[sourceMap], &parsed); err != nil || parsed.SourcesContent != nil {
		t.Fatalf("stock map must exclude sourcesContent: %+v, %v", parsed, err)
	}
	if len(parsed.Sources) == 0 {
		t.Fatal("stock map has no sources")
	}
	var foundEntry bool
	wantSource, err := filepath.Rel(filepath.Join(root, filepath.Dir(js)), filepath.Join(root, entry))
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range parsed.Sources {
		if source == filepath.ToSlash(wantSource) {
			foundEntry = true
		}
		if filepath.IsAbs(source) || strings.Contains(source, "/inputs/") {
			t.Fatalf("stock map leaks a private staging path: %q", source)
		}
		if _, err := os.Stat(filepath.Join(root, filepath.Dir(js), filepath.FromSlash(source))); err != nil {
			t.Fatalf("stock map source %q does not resolve from output directory: %v", source, err)
		}
	}
	if !foundEntry {
		t.Fatalf("stock map does not refer to the source relative to the published dist/: %v", parsed.Sources)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.Dir(js))); !os.IsNotExist(err) {
		t.Fatalf("stock mode wrote output files: %v", err)
	}
}

func TestStockModeNestedStagedOutputAndWarning(t *testing.T) {
	for _, tc := range []struct {
		name, source        string
		warning, outsideBin bool
	}{
		{"clean", "console.log('nested-output');\n", false, false},
		{"warning", "console.log({x: 1, x: 2});\n", true, false},
		{"entry outside bin", "console.log('outside-bin');\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := os.MkdirTemp(".", "stock-nested-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(fixture) })
			root, err := filepath.Abs(fixture)
			if err != nil {
				t.Fatal(err)
			}
			const binDir = "bazel-out/darwin_arm64-fastbuild/bin"
			entry := binDir + "/pkg/src/main.js"
			js := binDir + "/pkg/nested/dist/app.js"
			mapName := js + ".map"
			if tc.outsideBin {
				entry = "src/main.js"
			}
			wantSource, err := filepath.Rel(filepath.Join(root, filepath.Dir(js)), filepath.Join(root, entry))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, binDir), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(filepath.Join(root, entry)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, entry), []byte(tc.source), 0600); err != nil {
				t.Fatal(err)
			}
			resp := build(request{id: 41, args: []string{
				"--entry=" + entry, "--js=" + js, "--map=" + mapName, "--mode=stock",
			}}, root)
			if resp.id != 41 || resp.exit != 0 || resp.disk || resp.inline == nil ||
				(tc.warning && (!strings.Contains(resp.output, "[WARNING]") || !strings.Contains(resp.output, "Duplicate key \"x\""))) ||
				(!tc.warning && resp.output != "") {
				t.Fatalf("stock build failed or misreported warnings: %+v", resp)
			}
			files, err := decodeInline(resp.inline)
			if err != nil || len(files) != 2 {
				t.Fatalf("missing nested JS/map: %v, %v", files, err)
			}
			want := api.Build(api.BuildOptions{
				AbsWorkingDir: filepath.Join(root, binDir), EntryPoints: []string{filepath.Join(root, entry)},
				Outfile: filepath.Join(root, js), Bundle: true, Packages: api.PackagesDefault,
				Platform: api.PlatformBrowser, Target: api.ES2015, PreserveSymlinks: false,
				Sourcemap: api.SourceMapLinked, SourcesContent: api.SourcesContentExclude,
				IgnoreAnnotations: true, TsconfigRaw: "{}", Write: false, LogLevel: api.LogLevelSilent,
			})
			if len(want.Errors) != 0 || len(want.OutputFiles) != 2 || (len(want.Warnings) != 0) != tc.warning {
				t.Fatalf("reference build: errors=%v warnings=%v outputs=%v", want.Errors, want.Warnings, want.OutputFiles)
			}
			for _, file := range want.OutputFiles {
				name := js
				wantPath := filepath.Join(root, js)
				if strings.HasSuffix(file.Path, ".map") {
					name = mapName
					wantPath += ".map"
				}
				if filepath.Clean(file.Path) != wantPath {
					t.Fatalf("unexpected esbuild API output path: %s", file.Path)
				}
				if !bytes.Equal(files[name], file.Contents) {
					t.Fatalf("stock output %s differs from esbuild API", name)
				}
			}
			var parsed struct {
				Sources []string `json:"sources"`
			}
			if err := json.Unmarshal(files[mapName], &parsed); err != nil ||
				len(parsed.Sources) != 1 || parsed.Sources[0] != wantSource {
				t.Fatalf("nested source map does not resolve from output: %+v, %v", parsed, err)
			}
			if _, err := os.Stat(filepath.Join(root, filepath.Dir(js), filepath.FromSlash(parsed.Sources[0]))); err != nil {
				t.Fatalf("nested source map entry is missing: %v", err)
			}
			if _, err := os.Stat(filepath.Join(root, filepath.Dir(js))); !os.IsNotExist(err) {
				t.Fatalf("stock mode wrote output files: %v", err)
			}
		})
	}

}

func TestStockMetafileJSONStringEscapes(t *testing.T) {
	got, err := stockMetafileBytes(`{"input":"\uFEFF\u000B\u2028\uD83D\uDE00\/\u003c\u003e\u0026"}`)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\"input\":\"\ufeff\\u000b\u2028\U0001f600/<>&\"}"
	if string(got) != want {
		t.Fatalf("metafile differs from JSON.stringify: %q, want %q", got, want)
	}
	if _, err := stockMetafileBytes(`{"path":"\uD800"}`); err == nil {
		t.Fatal("unpaired surrogate must fail closed rather than change metadata bytes")
	}
}

func stockModeReleasedMetafileParity(t *testing.T, launcher, node, sourceName string, outsideBin bool) {
	fixture, err := os.MkdirTemp(".", "stock-meta-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	const binDir = "bazel-out/darwin_arm64-fastbuild/bin"
	entry := binDir + "/pkg/src/" + sourceName
	if outsideBin {
		entry = "src/" + sourceName
	}
	js := binDir + "/pkg/nested/dist/app.js"
	meta := binDir + "/pkg/nested/app_metadata.json"
	if err := os.MkdirAll(filepath.Join(root, binDir), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(root, entry)), 0700); err != nil {
		t.Fatal(err)
	}
	sourceKey, err := filepath.Rel(filepath.Join(root, binDir), filepath.Join(root, entry))
	if err != nil {
		t.Fatal(err)
	}
	sourceKey = filepath.ToSlash(sourceKey)
	if err := os.WriteFile(filepath.Join(root, entry), []byte("console.log('metafile');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	resp := build(request{id: 61, args: []string{
		"--entry=" + entry, "--js=" + js, "--map=" + js + ".map",
		"--metrics=" + meta, "--mode=stock",
	}}, root)
	if resp.id != 61 || resp.exit != 0 || resp.output != "" || resp.disk || resp.inline == nil {
		t.Fatalf("stock metafile build failed: %+v", resp)
	}
	files, err := decodeInline(resp.inline)
	if err != nil || len(files) != 3 {
		t.Fatalf("expected JS, map, and metafile: %v, %v", files, err)
	}
	var parsed struct {
		Inputs  map[string]json.RawMessage `json:"inputs"`
		Outputs map[string]json.RawMessage `json:"outputs"`
	}
	if err := json.Unmarshal(files[meta], &parsed); err != nil {
		t.Fatal(err)
	}
	if _, ok := parsed.Inputs[sourceKey]; !ok {
		t.Fatalf("metafile input is not bin-relative: %s", files[meta])
	}
	if _, ok := parsed.Outputs["pkg/nested/dist/app.js"]; !ok {
		t.Fatalf("metafile output is not bin-relative: %s", files[meta])
	}
	for _, name := range []string{js, js + ".map", meta} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("worker wrote %s: %v", name, err)
		}
	}
	const program = `const esbuild = require(process.argv[1]);
const fs = require('fs');
esbuild.build({entryPoints: [process.argv[2]], outfile: process.argv[3], bundle: true,
  platform: 'browser', target: 'es2015', sourcemap: 'linked', sourcesContent: false,
  ignoreAnnotations: true, tsconfigRaw: '{}', metafile: true,
  preserveSymlinks: false, logLevel: 'silent', logLimit: 0})
  .then(result => fs.writeFileSync(process.argv[4], JSON.stringify(result.metafile)))
  .catch(err => { console.error(err); process.exit(1); });`
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "-e", program,
		filepath.Dir(filepath.Dir(launcher)), sourceKey,
		"pkg/nested/dist/app.js", "pkg/nested/app_metadata.json")
	cmd.Dir = filepath.Join(root, binDir)
	cmd.Env = append(os.Environ(), "ESBUILD_BINARY_PATH=")
	stdout := &boundedOutput{limit: 64 << 10}
	stderr := &boundedOutput{limit: 64 << 10}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil || ctx.Err() != nil || stdout.String() != "" || stderr.String() != "" {
		t.Fatalf("released JS API failed: %v, %v, %q, %q", err, ctx.Err(), stdout, stderr)
	}
	for name, relative := range map[string]string{
		js: "pkg/nested/dist/app.js", js + ".map": "pkg/nested/dist/app.js.map",
		meta: "pkg/nested/app_metadata.json",
	} {
		contents, err := os.ReadFile(filepath.Join(root, binDir, relative))
		if err != nil || !bytes.Equal(files[name], contents) {
			t.Fatalf("%s differs from released JS API: %v; worker=%q js=%q", name, err, files[name], contents)
		}
	}
}

func TestStockModeReleasedJSLauncherParity(t *testing.T) {
	launcher, ok := os.LookupEnv("ESBUILD_STOCK_JS_CLI")
	if !ok {
		t.Skip("set ESBUILD_STOCK_JS_CLI to the published esbuild 0.27.2 npm bin/esbuild launcher")
	}
	if !filepath.IsAbs(launcher) || filepath.Base(launcher) != "esbuild" || filepath.Base(filepath.Dir(launcher)) != "bin" {
		t.Fatalf("ESBUILD_STOCK_JS_CLI must be an absolute npm bin/esbuild path: %q", launcher)
	}
	packageJSON, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(launcher)), "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pkg struct {
		Name, Version string
	}
	if err := json.Unmarshal(packageJSON, &pkg); err != nil || pkg.Name != "esbuild" || pkg.Version != "0.27.2" {
		t.Fatalf("expected published esbuild 0.27.2 package, got %+v: %v", pkg, err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	runCLI := func(dir string, args ...string) (string, string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, node, append([]string{launcher}, args...)...)
		cmd.Dir = dir
		cmd.Stdin = bytes.NewReader(nil)
		cmd.Env = append(os.Environ(), "ESBUILD_BINARY_PATH=")
		stdout := &boundedOutput{limit: 64 << 10}
		stderr := &boundedOutput{limit: 64 << 10}
		cmd.Stdout, cmd.Stderr = stdout, stderr
		err := cmd.Run()
		if ctx.Err() != nil {
			t.Fatalf("released JS launcher timed out: %v", ctx.Err())
		}
		return stdout.String(), stderr.String(), err
	}
	version, diagnostic, err := runCLI("", "--version")
	if err != nil || strings.TrimSpace(version) != "0.27.2" || diagnostic != "" {
		t.Fatalf("npm launcher/native binary version mismatch: %q, %q, %v", version, diagnostic, err)
	}

	const binDir = "bazel-out/darwin_arm64-fastbuild/bin"
	for _, tc := range []struct {
		name, entry, js, source string
		warning, failed         bool
	}{
		{"adjacent", "src/main.tsx", binDir + "/dist/app.js", "const node = <div>hello</div>; async function read() { return 42; } console.log(node, read());\n", false, false},
		{"nested", binDir + "/pkg/src/main.js", binDir + "/pkg/nested/dist/app.js", "console.log('nested-output');\n", false, false},
		{"nested outside bin", "src/main.js", binDir + "/pkg/nested/dist/app.js", "console.log('outside-bin');\n", false, false},
		{"warning", binDir + "/pkg/src/main.js", binDir + "/pkg/nested/dist/app.js", "console.log({x: 1, x: 2});\n", true, false},
		{"error", binDir + "/pkg/src/main.js", binDir + "/pkg/nested/dist/app.js", "import './missing.js';\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, err := os.MkdirTemp(".", "stock-npm-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(fixture) })
			root, err := filepath.Abs(fixture)
			if err != nil {
				t.Fatal(err)
			}
			cliRoot := filepath.Join(root, binDir)
			cliEntry, err := filepath.Rel(cliRoot, filepath.Join(root, tc.entry))
			if err != nil {
				t.Fatal(err)
			}
			cliJS := strings.TrimPrefix(tc.js, binDir+"/")
			if err := os.MkdirAll(cliRoot, 0700); err != nil {
				t.Fatal(err)
			}
			entryFile := filepath.Join(root, tc.entry)
			if err := os.MkdirAll(filepath.Dir(entryFile), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(entryFile, []byte(tc.source), 0600); err != nil {
				t.Fatal(err)
			}
			input := frameBytes(requestBytes(60,
				"--entry="+tc.entry, "--js="+tc.js, "--map="+tc.js+".map", "--mode=stock",
			))
			var output bytes.Buffer
			if err := serve(bytes.NewReader(input), &output, root); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(&output)
			frame, err := readFrame(r)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := decodeResponse(frame)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected worker protocol data: %v", err)
			}
			for _, name := range []string{tc.js, tc.js + ".map"} {
				if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
					t.Fatalf("worker wrote %s: %v", name, err)
				}
			}
			stdout, stderr, cliErr := runCLI(cliRoot,
				cliEntry, "--outfile="+cliJS, "--bundle", "--platform=browser", "--target=es2015",
				"--sourcemap=linked", "--sources-content=false", "--ignore-annotations", "--tsconfig-raw={}",
				"--log-level=warning", "--log-limit=0", "--color=false",
			)
			if stdout != "" {
				t.Fatalf("unexpected launcher stdout: %q", stdout)
			}
			if tc.failed {
				var exit *exec.ExitError
				if resp.id != 60 || resp.exit != 1 || resp.inline != nil || resp.disk ||
					!errors.As(cliErr, &exit) || exit.ExitCode() != 1 ||
					!strings.Contains(resp.output, "Could not resolve") || !strings.Contains(stderr, "Could not resolve") {
					t.Fatalf("error parity: worker=%+v, launcher=%q, %v", resp, stderr, cliErr)
				}
				for _, name := range []string{cliJS, cliJS + ".map"} {
					if _, err := os.Stat(filepath.Join(cliRoot, name)); !os.IsNotExist(err) {
						t.Fatalf("failed launcher wrote %s: %v", name, err)
					}
				}
				return
			}
			if resp.id != 60 || resp.exit != 0 || resp.inline == nil || resp.disk || cliErr != nil {
				t.Fatalf("success parity: worker=%+v, launcher=%q, %v", resp, stderr, cliErr)
			}
			if tc.warning {
				for _, diagnostic := range []string{"[WARNING]", "Duplicate key \"x\""} {
					if !strings.Contains(resp.output, diagnostic) || !strings.Contains(stderr, diagnostic) {
						t.Fatalf("warning parity: worker=%q, launcher=%q", resp.output, stderr)
					}
				}
			} else if resp.output != "" || stderr != "" {
				t.Fatalf("unexpected diagnostics: worker=%q, launcher=%q", resp.output, stderr)
			}
			files, err := decodeInline(resp.inline)
			if err != nil || len(files) != 2 {
				t.Fatalf("expected adjacent worker JS/map: %v, %v", files, err)
			}
			for _, suffix := range []string{"", ".map"} {
				published := tc.js + suffix
				cliFile := cliJS + suffix
				contents, err := os.ReadFile(filepath.Join(cliRoot, cliFile))
				if err != nil || !bytes.Equal(files[published], contents) {
					t.Fatalf("%s differs from released JS launcher output %s: %v", published, cliFile, err)
				}
			}
		})
	}
	t.Run("stock metafile", func(t *testing.T) {
		stockModeReleasedMetafileParity(t, launcher, node, "main.js", false)
	})
	t.Run("stock metafile Unicode", func(t *testing.T) {
		stockModeReleasedMetafileParity(t, launcher, node, "\ufeffmain.js", false)
	})
	t.Run("stock metafile control", func(t *testing.T) {
		stockModeReleasedMetafileParity(t, launcher, node, "control\vmain.js", false)
	})
	t.Run("stock metafile outside bin", func(t *testing.T) {
		stockModeReleasedMetafileParity(t, launcher, node, "main.js", true)
	})
}

func TestWarningsReportedOnSuccessfulBuild(t *testing.T) {
	fixture, err := os.MkdirTemp(".", "warning-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "warning.js"), []byte("console.log({x: 1, x: 2});\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "clean.js"), []byte("console.log(42);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"normal", "stock"} {
		t.Run(mode, func(t *testing.T) {
			args := []string{"--js=dist/app.js", "--map=dist/app.js.map"}
			if mode == "stock" {
				args = append(args, "--mode=stock")
			}
			warningArgs := append([]string{"--entry=warning.js"}, args...)
			var requests bytes.Buffer
			for _, data := range [][]byte{
				requestBytes(50, warningArgs...),
				requestBytes(51, append([]string{"--entry=clean.js"}, args...)...),
			} {
				if err := writeFrame(&requests, data); err != nil {
					t.Fatal(err)
				}
			}
			var output bytes.Buffer
			if err := serve(&requests, &output, root); err != nil {
				t.Fatal(err)
			}
			r := bufio.NewReader(&output)
			frame, err := readFrame(r)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := decodeResponse(frame)
			if err != nil || resp.id != 50 || resp.exit != 0 || resp.inline == nil || resp.disk ||
				!strings.Contains(resp.output, "[WARNING]") || !strings.Contains(resp.output, "Duplicate key \"x\"") ||
				!strings.Contains(resp.output, "warning.js") {
				t.Fatalf("warning did not accompany successful output: %+v, %v", resp, err)
			}
			if files, err := decodeInline(resp.inline); err != nil || len(files) != 2 {
				t.Fatalf("warning build did not publish JS and map: %v, %v", files, err)
			}
			frame, err = readFrame(r)
			if err != nil {
				t.Fatal(err)
			}
			resp, err = decodeResponse(frame)
			if err != nil || resp.id != 51 || resp.exit != 0 || resp.output != "" || resp.inline == nil || resp.disk {
				t.Fatalf("worker did not serve request after warning: %+v, %v", resp, err)
			}
			if _, err := decodeInline(resp.inline); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, "dist")); !os.IsNotExist(err) {
				t.Fatalf("worker wrote outputs despite Write:false: %v", err)
			}
		})
	}
}

func TestInvalidRequestsAndResponses(t *testing.T) {
	base := []string{"--entry=src/a.js", "--js=out/a.js", "--map=out/a.js.map"}
	cases := []struct {
		name string
		data []byte
	}{
		{"unknown arg", requestBytes(7, append(base, "--extra=x")...)},
		{"duplicate arg", requestBytes(7, append(base, base[1])...)},
		{"outside path", requestBytes(7, "--entry=../src/a.js", base[1], base[2])},
		{"absolute path", requestBytes(7, base[0], "--js=/tmp/a.js", base[2])},
		{"non-normalized", requestBytes(7, "--entry=src/./a.js", base[1], base[2])},
		{"duplicate output", requestBytes(7, base[0], base[1], "--map=out/a.js")},
		{"overlapping output", requestBytes(7, base[0], "--js=out/a.js", "--map=out/a.js/map")},
		{"tree output outside root", requestBytes(7, base[0], base[1], base[2], "--tree=elsewhere")},
		{"tree metrics outside root", requestBytes(7, base[0], base[1], base[2], "--tree=out", "--metrics=elsewhere/meta.json")},
		{"tree traversal", requestBytes(7, base[0], base[1], base[2], "--tree=out/../elsewhere")},
		{"unknown mode", requestBytes(7, append(base, "--mode=browser")...)},
		{"duplicate mode", requestBytes(7, append(base, "--mode=stock", "--mode=stock")...)},
		{"unsupported stock flag", requestBytes(7, append(base, "--mode=stock", "--platform=browser")...)},
		{"misnamed linked map", requestBytes(7, base[0], base[1], "--map=out/other.js.map", "--mode=stock")},
		{"stock tree", requestBytes(7, append(base, "--tree=out", "--mode=stock")...)},
		{"malformed protobuf", append(requestBytes(7, base...), 10, 9)},
		{"unknown field", append(requestBytes(7, base...), 64, 0)},
		{"duplicate id", appendInt(requestBytes(7, base...), 3, 8)},
		{"malformed namespace", appendBytes(requestBytes(7, base...), 7, []byte{18, 4, 10})},
		{"duplicate namespace", appendBytes(appendBytes(requestBytes(7, base...), 7, nil), 7, nil)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			if err := serve(bytes.NewReader(frameBytes(tc.data)), &output, "."); err != nil {
				t.Fatal(err)
			}
			frame, err := readFrame(bufio.NewReader(&output))
			if err != nil {
				t.Fatal(err)
			}
			resp, err := decodeResponse(frame)
			if err != nil || resp.id != 7 || resp.exit != 1 || resp.output == "" || resp.inline != nil || resp.disk {
				t.Fatalf("bad error response: %+v, %v", resp, err)
			}
		})
	}
	for _, bad := range [][]byte{{0x80}, {0x80, 0x80, 0x80, 0x80, 0x10}, {5, 1}} {
		var output bytes.Buffer
		if err := serve(bytes.NewReader(bad), &output, "."); err == nil || output.Len() != 0 {
			t.Fatalf("bad outer frame accepted: %x (%v)", bad, err)
		}
	}
	for _, bad := range [][]byte{{0x80}, {3, 1}} {
		if _, err := readFrame(bufio.NewReader(bytes.NewReader(bad))); err == nil {
			t.Fatalf("invalid frame accepted: %x", bad)
		}
	}
	for _, bad := range [][]byte{
		nil,
		appendInt(encodeResponse(response{id: 1}), 1, 2),
		appendBytes(appendBytes(encodeResponse(response{id: 1}), 5, []byte("a")), 5, []byte("b")),
		append(encodeResponse(response{id: 1}), 42, 9),
		appendInt(encodeResponse(response{id: 1}), 10, 0),
		appendInt(encodeResponse(response{id: 1, disk: true}), 10, 1),
		encodeResponse(response{id: 1, disk: true, inline: []byte{1}}),
	} {
		if _, err := decodeResponse(bad); err == nil {
			t.Fatalf("malformed response accepted: %x", bad)
		}
	}
}

func diskFixture(t *testing.T) (string, string) {
	t.Helper()
	fixture, err := os.MkdirTemp(".", "large-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(root, "inputs")
	cwd := filepath.Join(root, "execroot", "_main")
	for _, dir := range []string{input, cwd} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	previous, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(previous) })
	return root, input
}

func TestOversizeDiskOutputsAndRecovery(t *testing.T) {
	root, input := diskFixture(t)
	if err := os.WriteFile(filepath.Join(input, "main.js"), []byte("console.log('"+strings.Repeat("x", maxInlineBytes)+"');"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(input, "small.js"), []byte("console.log(42);"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"--entry=main.js", "--js=dist/main.js", "--map=dist/main.js.map", "--metrics=dist/meta.json"}
	var requests bytes.Buffer
	for _, data := range [][]byte{requestBytes(23, args...), requestBytes(24, "--entry=small.js", "--js=dist/small.js", "--map=dist/small.js.map")} {
		if err := writeFrame(&requests, data); err != nil {
			t.Fatal(err)
		}
	}
	var responses bytes.Buffer
	if err := serve(&requests, &responses, input); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(&responses)
	frame, err := readFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := decodeResponse(frame)
	if err != nil || resp.id != 23 || resp.exit != 0 || !resp.disk || resp.inline != nil || resp.output != "" {
		t.Fatalf("expected disk-only success: %+v, %v", resp, err)
	}
	if !bytes.Contains(frame, []byte{80, 1}) {
		t.Fatalf("missing field 10 wire tag 80: %x", frame)
	}
	for _, name := range []string{"dist/main.js", "dist/main.js.map", "dist/meta.json"} {
		path := filepath.Join(root, "out", name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing regular output %s: %v", path, err)
		}
		if contents, err := os.ReadFile(path); err != nil || len(contents) == 0 {
			t.Fatalf("empty output %s: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "out", "dist", "small.js")); !os.IsNotExist(err) {
		t.Fatalf("small output unexpectedly on disk: %v", err)
	}
	frame, err = readFrame(r)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = decodeResponse(frame)
	if err != nil || resp.id != 24 || resp.exit != 0 || resp.disk || resp.inline == nil {
		t.Fatalf("worker did not recover for inline request: %+v, %v", resp, err)
	}
	if _, err := decodeInline(resp.inline); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadByte(); !errors.Is(err, io.EOF) {
		t.Fatalf("extra response: %v", err)
	}
}

func TestWarningsWithDiskOutputs(t *testing.T) {
	root, input := diskFixture(t)
	source := "console.log({x: 1, x: 2}); console.log('" + strings.Repeat("x", maxInlineBytes) + "');\n"
	if err := os.WriteFile(filepath.Join(input, "main.js"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	resp := build(request{id: 25, args: []string{
		"--entry=main.js", "--js=dist/main.js", "--map=dist/main.js.map", "--mode=stock",
	}}, input)
	if resp.id != 25 || resp.exit != 0 || !resp.disk || resp.inline != nil ||
		!strings.Contains(resp.output, "Duplicate key \"x\"") {
		t.Fatalf("warning did not accompany disk output: %+v", resp)
	}
	for _, name := range []string{"main.js", "main.js.map"} {
		if info, err := os.Lstat(filepath.Join(root, "out", "dist", name)); err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing regular disk output %s: %v", name, err)
		}
	}
}

func TestSmallTreeOutputUsesConfinedDiskResponse(t *testing.T) {
	root, input := diskFixture(t)
	if err := os.WriteFile(filepath.Join(input, "main.js"), []byte("console.log('tree');\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"--entry=main.js", "--tree=dist.bundle", "--js=dist.bundle/assets/main.js",
		"--map=dist.bundle/assets/main.js.map", "--metrics=dist.bundle/reports/metrics.json",
	}
	resp := build(request{id: 31, args: args}, input)
	if resp.id != 31 || resp.exit != 0 || !resp.disk || resp.inline != nil || resp.output != "" {
		t.Fatalf("tree output did not use disk response: %+v", resp)
	}
	tree := filepath.Join(root, "out", "dist.bundle")
	for _, name := range []string{"assets/main.js", "assets/main.js.map", "reports/metrics.json"} {
		file := filepath.Join(tree, name)
		info, err := os.Lstat(file)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("missing regular tree file %s: %v", file, err)
		}
		if content, err := os.ReadFile(file); err != nil || len(content) == 0 {
			t.Fatalf("empty tree file %s: %v", file, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "out")); err != nil || len(entries) != 1 || entries[0].Name() != "dist.bundle" {
		t.Fatalf("unexpected output outside tree: %v, %v", entries, err)
	}
}

func TestDiskOutputConfinementAndRollback(t *testing.T) {
	for _, tc := range []struct {
		name, bad string
		setup     func(t *testing.T, root string)
	}{
		{"symlink parent", "dist/link/bad.map", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "out", "dist"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(root, filepath.Join(root, "out", "dist", "link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink output root", "dist/bad.map", func(t *testing.T, root string) {
			if err := os.Mkdir(filepath.Join(root, "outside"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "out")); err != nil {
				t.Fatal(err)
			}
		}},
		{"symlink leaf", "dist/bad.map", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "out", "dist"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(root, "outside"), filepath.Join(root, "out", "dist", "bad.map")); err != nil {
				t.Fatal(err)
			}
		}},
		{"existing leaf", "dist/bad.map", func(t *testing.T, root string) {
			if err := os.MkdirAll(filepath.Join(root, "out", "dist"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "out", "dist", "bad.map"), []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"traversal", "../bad.map", func(t *testing.T, root string) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, input := diskFixture(t)
			tc.setup(t, root)
			names := []string{"dist/good.js", tc.bad}
			outputs := map[string][]byte{names[0]: []byte("ok"), names[1]: []byte("bad")}
			if err := writeDiskOutputs(input, outputs, names); err == nil {
				t.Fatal("unsafe output accepted")
			}
			if _, err := os.Lstat(filepath.Join(root, "out", names[0])); !os.IsNotExist(err) {
				t.Fatalf("partial output left behind: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(root, "outside", "dist", "good.js")); !os.IsNotExist(err) {
				t.Fatalf("wrote outside output root: %v", err)
			}
			if tc.name == "existing leaf" {
				contents, err := os.ReadFile(filepath.Join(root, "out", "dist", "bad.map"))
				if err != nil || string(contents) != "keep" {
					t.Fatalf("existing output changed: %q, %v", contents, err)
				}
			}
			if tc.name != "symlink output root" {
				if err := writeDiskOutputs(input, map[string][]byte{"dist/retry.js": []byte("ok")}, []string{"dist/retry.js"}); err != nil {
					t.Fatalf("worker failed to recover: %v", err)
				}
			}
		})
	}
}

func TestDiskOutputsRespectUmask(t *testing.T) {
	root, input := diskFixture(t)
	previous := unix.Umask(0077)
	defer unix.Umask(previous)
	if err := writeDiskOutputs(input, map[string][]byte{"dist/app.js": []byte("ok")}, []string{"dist/app.js"}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(root, "out", "dist", "app.js"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("disk output ignored umask: %v, %v", info, err)
	}
}

func TestStartupAndSymlinkRejection(t *testing.T) {
	for _, args := range [][]string{{"--persistent_worker"}, {"--private-input-root=/tmp", "--persistent_worker"}, {"--private-input-root=../x/../y", "--persistent_worker"}, {"--private-input-root=.", "--persistent_worker", "--other"}} {
		if _, err := parseStartup(args); err == nil {
			t.Fatalf("accepted invalid startup args: %v", args)
		}
	}
	fixture, err := os.MkdirTemp(".", "symlink-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	if err := os.Symlink("/etc/passwd", filepath.Join(fixture, "main.js")); err != nil {
		t.Fatal(err)
	}
	resp := build(request{id: 2, args: []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}}, fixture)
	if resp.exit != 1 || resp.inline != nil || !strings.Contains(resp.output, "symlink") {
		t.Fatalf("unsafe symlink was not rejected: %+v", resp)
	}
	if err := os.Remove(filepath.Join(fixture, "main.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "real.js"), []byte("import { x } from './alias/entry.js'; console.log(x);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture, "value.js"), []byte("export const x = 1;\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real.js", filepath.Join(fixture, "main.js")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(fixture, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("pkg", filepath.Join(fixture, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../value.js", filepath.Join(fixture, "pkg", "entry.js")); err != nil {
		t.Fatal(err)
	}
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	resp = build(request{id: 3, args: []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}}, root)
	if resp.exit != 0 {
		t.Fatalf("contained symlink was rejected: %s", resp.output)
	}
	if err := resolveStagedLink(root, filepath.Join(root, "alias")); err != nil {
		t.Fatalf("contained directory symlink was rejected: %v", err)
	}
	if err := resolveStagedLink(root, filepath.Join(root, "pkg", "entry.js")); err != nil {
		t.Fatalf("contained relative symlink was rejected: %v", err)
	}
	if err := os.Symlink("escape", filepath.Join(fixture, "nested")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../outside", filepath.Join(fixture, "escape")); err != nil {
		t.Fatal(err)
	}
	resp = build(request{id: 4, args: []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}}, root)
	if resp.exit != 1 || resp.inline != nil || !strings.Contains(resp.output, "symlink") {
		t.Fatalf("chained escape was not rejected: %+v", resp)
	}
}

func TestUnusedSymlinkRetargetedBetweenRequestsIsRejected(t *testing.T) {
	fixture, err := os.MkdirTemp(".", "retarget-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	root, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.js"), []byte("console.log(1);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "safe.js"), []byte("console.log(2);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "unused.js")
	if err := os.Symlink("safe.js", link); err != nil {
		t.Fatal(err)
	}
	args := []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}
	if first := build(request{id: 1, args: args}, root); first.exit != 0 {
		t.Fatalf("contained first request failed: %s", first.output)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	second := build(request{id: 2, args: args}, root)
	if second.exit != 1 || second.inline != nil || second.disk || !strings.Contains(second.output, "symlink") {
		t.Fatalf("unused retargeted symlink escaped: %+v", second)
	}
}

func TestLargeFlatInputScanRejectsRetargetedLink(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.js"), []byte("console.log(1);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 600; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%04d.js", i)), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "unused.js")
	if err := os.Symlink("main.js", link); err != nil {
		t.Fatal(err)
	}
	args := []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}
	if first := build(request{args: args}, root); first.exit != 0 {
		t.Fatalf("contained link in large directory rejected: %s", first.output)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", link); err != nil {
		t.Fatal(err)
	}
	second := build(request{args: args}, root)
	if second.exit != 1 || second.inline != nil || second.disk || !strings.Contains(second.output, "symlink escapes private input root") {
		t.Fatalf("unused retargeted link in large directory was not rejected: %+v", second)
	}
}

func TestNestedEscapingLinkRejected(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "main.js"), []byte("console.log(1);\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "nested", "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "nested", "safe"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("safe", filepath.Join(root, "nested", "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../safe/../../..", filepath.Join(root, "nested", "pkg", "unused")); err != nil {
		t.Fatal(err)
	}
	resp := build(request{args: []string{"--entry=main.js", "--js=out/main.js", "--map=out/main.js.map"}}, root)
	if resp.exit != 1 || resp.inline != nil || resp.disk || !strings.Contains(resp.output, "symlink escapes private input root") {
		t.Fatalf("nested link escaping through parent components was not rejected: %+v", resp)
	}
}

func BenchmarkStagedLinkScanLargeTree(b *testing.B) {
	root := b.TempDir()
	for i := 0; i < 16384; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("file-%05d.js", i)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	for i := 0; i < 32; i++ {
		dir := filepath.Join(root, fmt.Sprintf("dir-%02d", i))
		if err := os.Mkdir(dir, 0700); err != nil {
			b.Fatal(err)
		}
		for j := 0; j < 32; j++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("file-%02d.js", j)), nil, 0600); err != nil {
				b.Fatal(err)
			}
		}
		if err := os.Symlink("../file-00000.js", filepath.Join(dir, "link.js")); err != nil {
			b.Fatal(err)
		}
	}
	walkDirScan := func() error {
		return filepath.WalkDir(root, func(name string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return resolveStagedLink(root, name)
			}
			return nil
		})
	}
	if err := walkDirScan(); err != nil {
		b.Fatal(err)
	}
	if err := scanStagedLinks(root); err != nil {
		b.Fatal(err)
	}
	b.Run("WalkDir", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := walkDirScan(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("ReadDir256", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := scanStagedLinks(root); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestPrivateRootRelativeToWorkerDirectory(t *testing.T) {
	fixture, err := os.MkdirTemp(".", "startup-fixture-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(fixture) })
	workerDir := filepath.Join(fixture, "workspace", "worker")
	inputs := filepath.Join(fixture, "inputs")
	for _, dir := range []string{workerDir, inputs} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	want, err := filepath.Abs(inputs)
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(workerDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(old) })
	root, err := parseStartup([]string{"--private-input-root=../../inputs", "--persistent_worker"})
	if err != nil {
		t.Fatal(err)
	}
	if root != want {
		t.Fatalf("private input root = %q, want %q", root, want)
	}
}
