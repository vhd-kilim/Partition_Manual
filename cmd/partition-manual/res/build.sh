#!/bin/sh
# Regenerates the .syso files (icon, manifest and version of the .exe). Needs binutils-mingw-w64.
set -eu
cd "$(dirname "$0")"
set -- --preprocessor=gcc --preprocessor-arg=-E --preprocessor-arg=-xc-header
x86_64-w64-mingw32-windres "$@" -O coff -i resources.rc -o ../rsrc_windows_amd64.syso
i686-w64-mingw32-windres "$@" -O coff -i resources.rc -o ../rsrc_windows_386.syso
