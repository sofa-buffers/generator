FROM ubuntu:26.04

# renovate: datasource=golang-version depName=go
ARG GO_VERSION=1.27.5
# Keep in lockstep with the mlugg/setup-zig version pinned by the lang-zig job
# in .github/workflows/ci.yml and the zig bench row in .github/workflows/bench.yml.
ARG ZIG_VERSION=0.16.0
# Must be at least the Kotlin that built corelib-kotlin-mp: an older compiler
# refuses its jar on a metadata check. Only _review/check.sh uses it.
# renovate: datasource=github-releases depName=JetBrains/kotlin extractVersion=^v(?<version>.+)$
ARG KOTLINC_VERSION=2.5.0

ENV DEBIAN_FRONTEND=noninteractive
ENV GOPATH=/root/go
ENV PATH=/usr/local/go/bin:/root/go/bin:$PATH

# Base tooling
#
# Beyond the fetch/build essentials, this carries the tools the repository's own
# workflow leans on:
#
#   ripgrep / fd-find  searching a tree that holds eleven generated-code backends
#                      plus their harnesses. fd-find installs its binary as
#                      `fdfind` on Debian/Ubuntu (a name clash with another
#                      package), so it is linked to `fd`, which is what everyone
#                      and every snippet actually types.
#   shellcheck/shfmt   every conformance harness and every bench recipe is a
#                      shell script -- tests/conformance/<lang>/run.sh,
#                      tests/bench/lang/<x>.sh -- and they are the layer with no
#                      compiler to catch a typo.
#   xxd                the format is a BINARY wire format. Reading a fixture, a
#                      failing vector or a hand-forged header means dumping
#                      bytes, and the specs are written in hex throughout.
#   jq                 tests/bench/rows.json, the generator's JSON config and
#                      `gh ... --json` output. Nothing in the tree shells out to
#                      it, but every ad-hoc inspection of those three does.
#   cmake              generators/c/project.go EMITS a CMakeLists.txt, so a
#                      generated C project is built with cmake even though the
#                      conformance harness itself drives make.
#   file               reading what a cross-compile actually produced when a
#                      footprint row misbehaves (an ELF for the wrong target
#                      still links and still has a `size` output).
RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        curl \
        wget \
        git \
        build-essential \
        gnupg \
        xz-utils \
        unzip \
        ripgrep \
        fd-find \
        shellcheck \
        shfmt \
        xxd \
        jq \
        cmake \
        file \
    && rm -rf /var/lib/apt/lists/* \
    && ln -sf /usr/bin/fdfind /usr/local/bin/fd \
    && fd --version > /dev/null

# Go toolchain
RUN ARCH="$(dpkg --print-architecture)" \
    && curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz" -o /tmp/go.tar.gz \
    && tar -C /usr/local -xzf /tmp/go.tar.gz \
    && rm /tmp/go.tar.gz

# Zig toolchain — the Zig backend (generators/zig) has its own conformance
# harness (tests/conformance/zig/run.sh) and bench row, both of which shell out
# to `zig build`. Installed from the official tarball because apt carries no
# Zig package. Note the archive name puts the arch first
# (zig-x86_64-linux-<ver>), which is the post-0.15 naming convention.
RUN ZIG_ARCH="$(dpkg --print-architecture)" \
    && case "$ZIG_ARCH" in \
         amd64) ZIG_ARCH=x86_64 ;; \
         arm64) ZIG_ARCH=aarch64 ;; \
         *) echo "unsupported arch for zig: $ZIG_ARCH" >&2; exit 1 ;; \
       esac \
    && curl -fsSL "https://ziglang.org/download/${ZIG_VERSION}/zig-${ZIG_ARCH}-linux-${ZIG_VERSION}.tar.xz" \
       -o /tmp/zig.tar.xz \
    && mkdir -p /usr/local/zig \
    && tar -C /usr/local/zig --strip-components=1 -xJf /tmp/zig.tar.xz \
    && rm /tmp/zig.tar.xz \
    && ln -sf /usr/local/zig/zig /usr/local/bin/zig

# Dart SDK — the Dart backend (generators/dart) has its own conformance harness
# (tests/conformance/dart/run.sh) and bench row (tests/bench/lang/dart.sh), both
# of which shell out to `dart pub get`, `dart analyze` and `dart compile exe`.
# apt carries no Dart package, so install from the official archive (the `stable`
# channel's `latest`, mirroring the lang-dart CI job's dart-lang/setup-dart
# `sdk: stable`). Dart ships a .zip only (no tarball), extracted with unzip so the
# stored unix permissions are preserved; the extra chmod is defensive — some of
# the SDK's helper binaries (dartvm, utils/gen_snapshot) fail silently without the
# exec bit, which a zip extractor that drops external attributes would strip.
RUN DART_ARCH="$(dpkg --print-architecture)" \
    && case "$DART_ARCH" in \
         amd64) DART_ARCH=x64 ;; \
         arm64) DART_ARCH=arm64 ;; \
         *) echo "unsupported arch for dart: $DART_ARCH" >&2; exit 1 ;; \
       esac \
    && curl -fsSL "https://storage.googleapis.com/dart-archive/channels/stable/release/latest/sdk/dartsdk-linux-${DART_ARCH}-release.zip" \
       -o /tmp/dartsdk.zip \
    && unzip -q /tmp/dartsdk.zip -d /usr/local \
    && rm /tmp/dartsdk.zip \
    && chmod -R +x /usr/local/dart-sdk/bin \
    && ln -sf /usr/local/dart-sdk/bin/dart /usr/local/bin/dart
ENV PATH=/usr/local/dart-sdk/bin:$PATH

# Language toolchains for the per-language conformance harnesses
# (tests/conformance/<lang>/run.sh). C/C++ (gcc/g++/make) come from
# build-essential above; Go, Zig and Dart are installed above; Node (TypeScript)
# is installed below. This adds Python and Java + Maven; Rust is installed via
# rustup below (the footprint bench needs bare-metal targets apt rustc cannot
# add); the .NET SDK (C#) is installed separately below because Ubuntu's apt does
# not carry the .NET versions the generated C# project and corelib-cs target.
#
# cython3 + python3-dev + python3-setuptools are for corelib-py's ACCELERATOR, not
# for the conformance harness (which is pure Python and needs none of them).
# corelib-py ships `sofab._speedups`, a Cython extension, and `sofab/__init__.py`
# imports it whenever it is importable — silently falling back otherwise. Without a
# compiler for it the bench measures the fallback engine and cannot see the
# accelerator at all: a corelib release noting "encode 3.0x, decode 1.5x" moved the
# python row by zero instructions. With these three the extension can be built
# (`python3 setup.py build_ext --inplace` in the corelib checkout), and the engine
# that actually ran is recorded in results.txt as `sofab-engine`.
#
# python3-pip + python3-venv are for the human, not for the harness: the python
# conformance run prints `missing build dependency: <mod> (pip install <mod>)`
# when corelib-py's accelerator cannot be built, and that instruction needs a pip
# to exist. This base is PEP 668 ("externally managed"), so a bare
# `pip install` into the system interpreter is refused -- python3-venv is what
# makes the documented way out (`python3 -m venv`) available.
RUN apt-get update && apt-get install -y --no-install-recommends \
        python3 \
        python3-dev \
        python3-setuptools \
        python3-pip \
        python3-venv \
        cython3 \
        default-jdk \
        maven \
    && rm -rf /var/lib/apt/lists/*
ENV JAVA_HOME=/usr/lib/jvm/default-java

# A SECOND JDK, for Kotlin only. The Kotlin Gradle plugin refuses to run on a JDK
# newer than it knows, and `default-jdk` on this base is well past that window --
# so the Kotlin conformance harness and bench row need one that is inside it.
#
# It is deliberately NOT JAVA_HOME. Pointing the whole image at another JVM would
# rebuild the java and csharp bench rows on a different runtime and move their
# Ir/op for a reason no generator change caused; both the harness
# (tests/conformance/kotlin/run.sh) and the recipe (tests/bench/lang/kotlin.sh)
# read SOFAB_KOTLIN_JDK instead, and tests/bench/lib/format.py records which JVM
# the kotlin row actually used. apt's alternatives keep the newer JDK as the
# default `java`/`javac`, so nothing else on PATH changes.
#
# The symlink exists because the install path carries the architecture
# (java-21-openjdk-amd64 / -arm64) and the env var must not.
RUN apt-get update && apt-get install -y --no-install-recommends \
        openjdk-21-jdk-headless \
    && rm -rf /var/lib/apt/lists/* \
    && ln -s /usr/lib/jvm/java-21-openjdk-* /usr/lib/jvm/kotlin-jdk
ENV SOFAB_KOTLIN_JDK=/usr/lib/jvm/kotlin-jdk

# The Kotlin COMPILER, for _review/check.sh only.
#
# Nothing the project ships needs it: the conformance harness and the bench row
# build through the corelib's own Gradle wrapper, which brings its own compiler.
# _review/check.sh calls every target's compiler directly instead (that is what
# keeps it a ~6-minute script rather than eleven project builds), so the Kotlin
# row needs a kotlinc on disk.
#
# The version is COUPLED to the corelib: a compiler older than the Kotlin that
# built corelib-kotlin-mp refuses its jar outright ("incompatible version of
# Kotlin", a metadata check, not a type error). Bump this when the corelib bumps
# Kotlin; _review/check.sh reports it as `kotlinc` rather than as a type error.
RUN curl -fsSL -o /tmp/kotlinc.zip \
        "https://github.com/JetBrains/kotlin/releases/download/v${KOTLINC_VERSION}/kotlin-compiler-${KOTLINC_VERSION}.zip" \
    && unzip -q /tmp/kotlinc.zip -d /opt \
    && rm /tmp/kotlinc.zip
ENV PATH=/opt/kotlinc/bin:$PATH

# Rust via rustup (not apt cargo/rustc). The conformance harnesses only need
# host cargo/rustc, but the footprint bench (tests/bench/lang/rust.sh) links the
# generated crate for thumbv6m-none-eabi and sizes it with llvm-size, which
# require `rustup target add thumbv6m-none-eabi` and the llvm-tools-preview
# component — apt's rustc has no way to add either. One rustup toolchain serves
# both harnesses. The Rust suite also runs clippy and rustfmt over generated code.
ENV RUSTUP_HOME=/root/.rustup CARGO_HOME=/root/.cargo
ENV PATH=/root/.cargo/bin:$PATH
RUN curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs \
       | sh -s -- -y --default-toolchain stable --profile minimal \
    && rustup component add clippy rustfmt llvm-tools-preview \
    && rustup target add thumbv6m-none-eabi

# Bench toolchain (tests/bench/run.sh, ARCHITECTURE §15). Not needed by the
# conformance harnesses, but the bench measures two axes that need extra tools:
#   * Ir/op via Callgrind for every row            -> valgrind
#   * footprint (.text/.data/.bss) cross-compiled to the embedded targets the
#     footprint profiles ship to (rows c, cpp-c-cpp) -> arm-none-eabi and
#     riscv64-unknown-elf GCC + binutils (`size`). The C library headers each
#     cross-target needs are NOT pulled in by the bare gcc package under
#     --no-install-recommends, and the corelib headers include <stdlib.h> et al.
#     even in the -ffreestanding build, so they must be named explicitly:
#       - ARM:   libnewlib-arm-none-eabi (C) + libstdc++-arm-none-eabi-newlib
#                (C++, for the cpp-c-cpp row's arm-none-eabi-g++).
#       - RISC-V: picolibc-riscv64-unknown-elf.
#     Without them the cross-compile fails with "stdlib.h: No such file". (The
#     rust-rs-no-std footprint uses the rustup thumbv6m target added above.)
# Without these a bench run records `!` for the affected cells and overwrites the
# committed results.txt (tests/bench/lib/format.py does not preserve prior values
# on a failed measurement).
RUN apt-get update && apt-get install -y --no-install-recommends \
        valgrind \
        gcc-arm-none-eabi \
        libnewlib-arm-none-eabi \
        libstdc++-arm-none-eabi-newlib \
        gcc-riscv64-unknown-elf \
        picolibc-riscv64-unknown-elf \
    && rm -rf /var/lib/apt/lists/*

# .NET SDK 8 + 10 — Ubuntu's apt does not provide either, so install from
# Microsoft's official script (self-contained under /usr/share/dotnet). BOTH are
# required: the generated C# harness targets net8.0 (so the net8.0 runtime must be
# present to run it), while corelib-cs multi-targets net8.0;net10.0 — and an SDK
# that predates net10.0 cannot even evaluate that TFM (NETSDK1045), so `dotnet
# build` of the harness fails during restore of the referenced corelib without the
# .NET 10 SDK. Installing both channels into the same dir yields one `dotnet` that
# offers the 8.0 and 10.0 SDKs and the 8.0 + 10.0 runtimes.
RUN curl -fsSL https://dot.net/v1/dotnet-install.sh -o /tmp/dotnet-install.sh \
    && bash /tmp/dotnet-install.sh --channel 8.0 --install-dir /usr/share/dotnet \
    && bash /tmp/dotnet-install.sh --channel 10.0 --install-dir /usr/share/dotnet \
    && rm /tmp/dotnet-install.sh \
    && ln -sf /usr/share/dotnet/dotnet /usr/local/bin/dotnet
ENV DOTNET_ROOT=/usr/share/dotnet
ENV PATH=/usr/share/dotnet:$PATH
# .NET needs this where ICU/locale data is absent (the C# csproj also sets
# InvariantGlobalization, but the env var keeps ad-hoc `dotnet` runs working).
ENV DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1

# Node.js (LTS) for Claude Code
RUN curl -fsSL https://deb.nodesource.com/setup_lts.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*

# The formatters the Python and TypeScript suites hold generated code to. Both
# suites refuse any other version: keep these in step with RUFF_VERSION and
# PRETTIER_VERSION in tests/conformance/{python,typescript}/run.sh and with the
# install steps in .github/workflows/ci.yml.
RUN python3 -m pip install --no-cache-dir --break-system-packages ruff==0.16.8 \
    && npm install -g prettier@3.9.8

# Claude Code
RUN npm install -g @anthropic-ai/claude-code

# GitHub CLI (gh) — installed from GitHub's official apt repository
RUN mkdir -p -m 755 /etc/apt/keyrings \
    && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
       -o /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
       > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends gh \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /workspace

CMD ["/bin/bash"]
