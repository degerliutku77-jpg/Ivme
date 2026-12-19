#!/bin/sh
# Regenerates the Windows resource objects that Go links into Ivme.exe.
# Needs llvm-windres (part of LLVM). Run from the repository root.
set -e
cd "$(dirname "$0")"
WINDRES=${WINDRES:-llvm-windres}
$WINDRES --codepage=65001 --target=pe-x86-64 -O coff -i ivme.rc -o ../../cmd/ivme/rsrc_windows_amd64.syso
$WINDRES --codepage=65001 --target=aarch64-w64-mingw32 -O coff -i ivme.rc -o ../../cmd/ivme/rsrc_windows_arm64.syso
