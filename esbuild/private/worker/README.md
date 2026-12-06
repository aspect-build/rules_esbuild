# Experimental esbuild 0.27.2 clone-private worker

This is experimental source for a standalone Go prototype, not a registered
Bazel toolchain or an opt-in rule implementation. The implementation and its
[tests](worker_test.go) are in this nested Go module, alongside pinned
[dependencies](go.mod) and [module checksums](go.sum). It adds no Go dependencies
to the root `MODULE.bazel` and changes no default actions.

The worker accepts Bazel's length-delimited protobuf worker protocol. Its
`--mode=stock` profile covers a single bundled browser/ES2015 JS entry and an
adjacent linked `.js.map` with esbuild 0.27.2 defaults. An optional `--metrics`
publishes the stock launcher's compact, bin-relative JSON metafile as a third
output. Startup requires
`--private-input-root=../../inputs --persistent_worker` in the private
`execroot/_main` directory. A request names one `--entry`, one `--js`, one
`--map` and `--mode=stock`. It rejects other stock-profile options and output
layouts. When `--js` lies under Bazel's bin directory, stock mode builds from
that directory even if the staged entry lies outside it. This keeps metafile
keys and nested source-map paths relative to the published JS/map directory.
The Go API builds synchronously without starting an esbuild service child.
Small outputs are returned inline; larger outputs require
patched Bazel support for `clone_private_direct_file_outputs` and a confined
private `out/` directory. It is not a general replacement for the released JS
launcher: custom config/tsconfig, plugins (including the JS sandbox plugin),
CSS, minify, splitting, and other options are unsupported. Warnings are
reported while publishing successful outputs; warning text over 64 KiB fails
closed instead of sending an unbounded worker response.
Each request walks the entire private input tree to reject escaping symlinks;
that work grows with the staged tree size. No large-input speedup is established.
Keep this fail-closed check; benchmark and test scaling on representative large
JS trees before making performance claims.

For local source checks, use Go 1.23 and run `CGO_ENABLED=0 go test ./...` from
this directory. To also compare stock outputs and diagnostics with the released
0.27.2 npm JS launcher, set `ESBUILD_STOCK_JS_CLI` to the absolute path of its
`bin/esbuild` and ensure Node is available; the test skips when unset. The
[PR-only workflow](../../../.github/workflows/esbuild-worker-pr.yaml)
installs the pinned npm launcher for this parity check and cross-builds Darwin
arm64 and amd64 with CGO disabled. Its downloadable
Actions artifacts are **untrusted test outputs**, not release assets: no native
execution of the arm64 artifact or upstream provenance attestation is supplied
here. The PR workflow checks the amd64 artifact on a macos-15 Intel runner,
including its checksum, build metadata, and worker protocol output.
Do not publish, pin as a distribution binary, or enable the worker in a
toolchain solely because this workflow passes.
