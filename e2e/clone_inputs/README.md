# Stock esbuild under cloned macOS sandbox inputs

Run from this repository with a patched Bazel on macOS arm64:

```sh
bash e2e/clone_inputs/run.sh /absolute/path/to/patched-bazel
```

The fixture builds the unmodified `//examples:lib` stock `esbuild_bundle` action
in separate fresh output bases with ordinary symlinked inputs and with
`--experimental_darwin_sandbox_clone_inputs`. It checks that the generated
launcher and sandbox plugin are physical files, one esbuild action executes
per arm, and JS, map, and metafile outputs match byte-for-byte. The runner
pins the Bazel executable hash and retains logs, profiles, and output copies.

This is a correctness/containment compatibility gate, **not** a performance
claim or a clone-private persistent-worker test. It needs `jq` only for profile
checking; Bazel users need no extra daemon, mount, or system configuration.
