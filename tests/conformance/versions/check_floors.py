#!/usr/bin/env python3
"""The minimum versions a generated project declares are its corelib's.

Usage: check_floors.py LANG PROJECT CORELIB

A generated project that asks for more than its corelib shuts users out for
nothing; one that asks for less promises what cannot work. Prints the versions
both agree on, one "name version" per line, or fails naming the difference.
"""
import json
import re
import sys
from pathlib import Path


def find(path, pattern):
    text = path.read_text()
    match = re.search(pattern, text, re.M)
    if not match:
        sys.exit(f"FAIL: {path} no longer declares a version matching {pattern!r}")
    return match.group(1)


def lowest_net(path):
    names = find(path, r"<TargetFrameworks?>([^<]+)<").split(";")
    return min((n.removeprefix("net") for n in names), key=lambda v: [int(x) for x in v.split(".")])


CMAKE = r"cmake_minimum_required\(VERSION ([\d.]+)"
KOTLIN = r'^\s*kotlin\("\w+"\) version "(\d+\.\d+)'
JVM = r"JvmTarget\.JVM_(\d+)"


def declared(lang, project, corelib):
    """{what: (generated, corelib)}"""
    p, c = Path(project), Path(corelib)
    if lang == "c":
        return {"cmake": (find(p / "CMakeLists.txt", CMAKE), find(c / "CMakeLists.txt", CMAKE))}
    if lang == "csharp":
        return {"net": (lowest_net(p / "harness.csproj"), lowest_net(c / "src/SofaBuffers/SofaBuffers.csproj"))}
    if lang == "dart":
        sdk = r"^\s*sdk:\s*\"?[\^>=]*([\d.]+)"
        return {"dart": (find(p / "pubspec.yaml", sdk), find(c / "pubspec.yaml", sdk))}
    if lang == "go":
        return {"go": (find(p / "go.mod", r"^go ([\d.]+)"), find(c / "go.mod", r"^go ([\d.]+)"))}
    if lang == "java":
        release = r"<maven\.compiler\.release>(\d+)<"
        return {"jdk": (find(p / "pom.xml", release), find(c / "pom.xml", release))}
    if lang == "kotlin":
        g, k = p / "build.gradle.kts", c / "build.gradle.kts"
        return {"kotlin": (find(g, KOTLIN), find(k, KOTLIN)), "jdk": (find(g, JVM), find(k, JVM))}
    if lang == "python":
        py = r'^requires-python = ">=([\d.]+)"'
        return {"python": (find(p / "pyproject.toml", py), find(c / "pyproject.toml", py))}
    if lang == "rust":
        # A crate with heapless 0.9 needs more than the corelib without it, and
        # says so; the corelib states that floor in its README.
        toml = (p / "Cargo.toml").read_text()
        if "rust-version" not in toml:
            return {}
        return {
            "rust": (find(p / "Cargo.toml", r'^rust-version = "([\d.]+)"'),
                     find(c / "README.md", r"\*\*([\d.]+)\*\* or newer with the `heapless09` feature")),
            "heapless": (find(p / "Cargo.toml", r'^heapless = \{ version = "([\d.]+)"'),
                         find(c / "Cargo.toml", r'^heapless09 = .*version = "([\d.]+)"')),
        }
    if lang == "typescript":
        dev = json.loads((p / "package.json").read_text())["devDependencies"]
        node = json.loads((c / "package.json").read_text())["engines"]["node"]
        major = lambda spec: re.search(r"\d+", spec).group(0)
        return {"node": (major(dev["@types/node"]), major(node))}
    if lang == "zig":
        zig = r'^\s*\.minimum_zig_version = "([\d.]+)"'
        return {"zig": (find(p / "build.zig.zon", zig), find(c / "build.zig.zon", zig))}
    return {}  # cpp: a Makefile, which declares no version


def main(lang, project, corelib):
    bad = 0
    for what, (generated, wanted) in declared(lang, project, corelib).items():
        pad = lambda v: ([int(x) for x in v.split(".")] + [0, 0, 0])[:3]
        if pad(generated) != pad(wanted):
            print(f"FAIL: {lang}: the generated project needs {what} {generated}, its corelib {wanted}")
            bad = 1
        else:
            print(f"    {what} {generated}: generated project and corelib agree")
    return bad


if __name__ == "__main__":
    sys.exit(main(*sys.argv[1:4]))
