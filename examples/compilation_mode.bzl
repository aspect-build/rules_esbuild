"Test helper: build a target under a specific --compilation_mode."

def _mode_transition_impl(_settings, attr):
    return {"//command_line_option:compilation_mode": attr.mode}

_mode_transition = transition(
    implementation = _mode_transition_impl,
    inputs = [],
    outputs = ["//command_line_option:compilation_mode"],
)

def _with_compilation_mode_impl(ctx):
    files = ctx.attr.target[0][DefaultInfo].files
    return [DefaultInfo(files = files, runfiles = ctx.runfiles(transitive_files = files))]

with_compilation_mode = rule(
    implementation = _with_compilation_mode_impl,
    attrs = {
        "mode": attr.string(mandatory = True, values = ["fastbuild", "dbg", "opt"]),
        "target": attr.label(mandatory = True, cfg = _mode_transition),
    },
    doc = "Forwards the files of `target`, built with `--compilation_mode=<mode>`.",
)
