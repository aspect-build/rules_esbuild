"# Public API"

load("@bazel_skylib//lib:types.bzl", "types")
load("@bazel_skylib//rules:write_file.bzl", "write_file")
load("//esbuild/private:esbuild.bzl", _esbuild = "esbuild_bundle")

esbuild_bundle = _esbuild

def esbuild(name, output_dir = False, splitting = False, config = None, **kwargs):
    """esbuild helper macro around the `esbuild_bundle` rule

    For a full list of attributes, see the [`esbuild_bundle`](./esbuild.md) rule

    Args:
        name: The name used for this rule and output files
        output_dir: If `True`, produce an output directory
        splitting: If `True`, produce a code split bundle in the output directory
        config: an esbuild configuration file
            Can be a dictionary.
            In this case it is converted to json, and a config file is generated
            which exports the resulting object, e.g.
            `export default {...}`
        **kwargs: All other args from `esbuild_bundle`.
            `minify` defaults to `None`, which minifies only when building with `--compilation_mode=opt`.
            Set it to `True` or `False` to always or never minify.
    """
    srcs = kwargs.pop("srcs", [])
    deps = kwargs.pop("deps", [])
    entry_points = kwargs.get("entry_points", None)
    tsconfig = kwargs.pop("tsconfig", Label("@aspect_rules_esbuild//esbuild/private:empty-json"))

    target = kwargs.pop("target", ["es2015"])
    if type(target) == "string":
        target = [target]

    if types.is_dict(config):
        config_file = "_%s_config.mjs" % name
        write_file(
            name = "_%s_write_config" % name,
            out = config_file,
            content = ["export default", json.encode(config)],
        )
        config = config_file

    if type(output_dir) != "bool":
        fail("output_dir expected to be a bool")
    if type(splitting) != "bool":
        fail("splitting expected to be a bool")

    # minify = None follows --compilation_mode: minify only for `-c opt`.
    minify = kwargs.pop("minify", None)
    if minify == None:
        minify = select({
            Label("//esbuild/private:compilation_mode_opt"): True,
            "//conditions:default": False,
        })
    kwargs.update([["minify", minify]])

    sourcemap = kwargs.pop("sourcemap", "linked")
    if sourcemap:
        kwargs.update([["sourcemap", sourcemap]])

    if output_dir or entry_points or splitting:
        _esbuild(
            name = name,
            config = config,
            tsconfig = tsconfig,
            target = target,
            srcs = srcs,
            splitting = splitting,
            output_dir = True,
            deps = deps,
            **kwargs
        )
    else:
        output = "%s.js" % name
        if "output" in kwargs:
            output = kwargs.pop("output")

        # Default sourcemaps to "linked".
        # Leave undefined if set to a False-y value.
        output_map = None
        if sourcemap and sourcemap != "inline":
            output_map = "%s.map" % output

        _esbuild(
            name = name,
            srcs = srcs,
            config = config,
            tsconfig = tsconfig,
            target = target,
            output = output,
            output_map = output_map,
            deps = deps,
            **kwargs
        )
