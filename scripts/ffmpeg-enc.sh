#!/usr/bin/env bash
# Build ffmpeg-enc, the ffmpeg ODM downloads for Windows when someone asks
# for a finished video to be converted to H.265 in MP4 (New Download,
# Convert). ffmpeg-min.sh builds the small ffmpeg that only copies streams;
# this one encodes, so it adds:
#   - x265 (H.265 on the processor), 8 and 10 bit in one library;
#   - the graphics cards' own H.265 encoders: NVIDIA NVENC
#     (nv-codec-headers), AMD AMF (AMF headers) and Intel Quick Sync
#     (libvpl). Their drivers bring the code that does the work; ODM tries
#     them first and falls back to x265 when none of them works here;
#   - the decoders for the video those files hold (H.264, H.265, MPEG-2,
#     MPEG-4 Part 2, VP8, VP9) and their audio, libswscale to change the
#     pixel format, and the AAC encoder for sound MP4 cannot carry.
# x265 is GPL 2 or later, so the result is too (--enable-gpl). The release
# ODM downloads carries the sources of everything linked in, this script
# and the licences.
#
# usage: scripts/ffmpeg-enc.sh <sources dir> <out dir> [cross prefix]
#   sources dir: the unpacked trees, named ffmpeg, x265, nv-codec-headers,
#   amf (the AMF headers release, holding AMF/) and libvpl;
#   cross prefix: "x86_64-w64-mingw32-" on Linux; empty when building with
#   MinGW on Windows itself (Git Bash with WinLibs, cmake, ninja and nasm).
set -euo pipefail

# pwd -W gives Git Bash's paths in Windows form ("C:/..."), which native
# tools (mingw32-make, cmake) can open; elsewhere it fails and pwd is used.
abs() { (cd "$1" && (pwd -W 2>/dev/null || pwd)); }
srcs="$(abs "$1")"
mkdir -p "$2"
out="$(abs "$2")"
cross="${3:-}"
make="${MAKE:-make}"
jobs="${JOBS:-$(nproc 2>/dev/null || echo 4)}"
prefix="$out/prefix"
build="$out/build"
mkdir -p "$prefix/include" "$prefix/lib/pkgconfig" "$build"

list() { local IFS=,; echo "$*"; }

cmake_args=(-G Ninja -DCMAKE_BUILD_TYPE=Release -DCMAKE_INSTALL_PREFIX="$prefix"
  # x265's CMakeLists asks for a CMake older than 3.5, which CMake 4 refuses.
  -DCMAKE_POLICY_VERSION_MINIMUM=3.5)
if [ -n "$cross" ]; then
  cmake_args+=(-DCMAKE_SYSTEM_NAME=Windows -DCMAKE_SYSTEM_PROCESSOR=x86_64
    -DCMAKE_C_COMPILER="${cross}gcc" -DCMAKE_CXX_COMPILER="${cross}g++"
    -DCMAKE_RC_COMPILER="${cross}windres" -DCMAKE_AR="$(command -v "${cross}ar")"
    -DCMAKE_RANLIB="$(command -v "${cross}ranlib")"
    -DCMAKE_FIND_ROOT_PATH="$prefix")
fi
ar="${cross}ar"
command -v "$ar" >/dev/null || ar=ar

# x265: the 10-bit library is built on its own and linked into the 8-bit
# one, x265's "multilib" build, so one encoder takes both depths.
cmake -S "$srcs/x265/source" -B "$build/x265-10" "${cmake_args[@]}" \
  -DHIGH_BIT_DEPTH=ON -DEXPORT_C_API=OFF -DENABLE_SHARED=OFF -DENABLE_CLI=OFF
cmake --build "$build/x265-10" -j "$jobs"
mkdir -p "$build/x265-8"
cp "$build/x265-10/libx265.a" "$build/x265-8/libx265_main10.a"
cmake -S "$srcs/x265/source" -B "$build/x265-8" "${cmake_args[@]}" \
  -DLINKED_10BIT=ON -DEXTRA_LIB=x265_main10.a -DEXTRA_LINK_FLAGS=-L. \
  -DENABLE_SHARED=OFF -DENABLE_CLI=OFF
cmake --build "$build/x265-8" -j "$jobs"
cmake --install "$build/x265-8"
# The installed libx265.a has the 8-bit code only: put the 10-bit in it.
(
  cd "$build/x265-8"
  printf 'CREATE libx265-all.a\nADDLIB libx265.a\nADDLIB libx265_main10.a\nSAVE\nEND\n' | "$ar" -M
  cp libx265-all.a "$prefix/lib/libx265.a"
)
# x265.pc asks for libgcc_s, which has no static library: -static links
# libgcc instead.
sed -i 's/ -lgcc_s//g' "$prefix/lib/pkgconfig/x265.pc"

# libvpl, the Intel Quick Sync dispatcher (it loads the driver's runtime).
cmake -S "$srcs/libvpl" -B "$build/libvpl" "${cmake_args[@]}" \
  -DBUILD_SHARED_LIBS=OFF -DBUILD_TESTS=OFF -DBUILD_EXAMPLES=OFF \
  -DBUILD_TOOLS=OFF -DBUILD_DEV=ON -DINSTALL_EXAMPLES=OFF
cmake --build "$build/libvpl" -j "$jobs"
cmake --install "$build/libvpl"

# nv-codec-headers and the AMF headers are headers only.
mkdir -p "$prefix/include/ffnvcodec"
cp "$srcs/nv-codec-headers/include/ffnvcodec/"*.h "$prefix/include/ffnvcodec/"
nvver="$(sed -n 's/^VERSION *= *//p' "$srcs/nv-codec-headers/Makefile")"
sed -e "s#@@PREFIX@@#$prefix#" -e "s#@@VERSION@@#$nvver#" \
  "$srcs/nv-codec-headers/ffnvcodec.pc.in" > "$prefix/lib/pkgconfig/ffnvcodec.pc"
rm -rf "$prefix/include/AMF"
cp -r "$srcs/amf/AMF" "$prefix/include/AMF"

protocols=(file pipe)
demuxers=(mov matroska mpegts mpegps avi flv live_flv ogg aac mp3 flac ac3 eac3 wav concat)
muxers=(mp4 mov null)
parsers=(h264 hevc mpeg4video mpegvideo vp8 vp9 aac aac_latm ac3 mpegaudio opus vorbis flac)
bsfs=(aac_adtstoasc h264_mp4toannexb hevc_mp4toannexb extract_extradata vp9_superframe_split null)
decoders=(h264 hevc mpeg1video mpeg2video mpeg4 msmpeg4v3 vp8 vp9
  aac aac_latm ac3 eac3 mp2 mp3 opus vorbis flac alac pcm_s16le pcm_s24le pcm_f32le)
encoders=(libx265 hevc_nvenc hevc_amf hevc_qsv aac)
# What ffmpeg puts between a decoder and an encoder of another format.
filters=(null anull format aformat scale aresample)

args=(
  --enable-gpl --enable-libx265 --enable-ffnvcodec --enable-nvenc --enable-amf --enable-libvpl
  --disable-everything --disable-autodetect --disable-network
  --disable-doc --disable-debug --disable-ffplay --disable-ffprobe --disable-avdevice
  --enable-ffmpeg --enable-w32threads
  --enable-static --disable-shared
  --target-os=mingw32 --arch=x86_64
  --pkg-config-flags=--static
  --extra-cflags="-I$prefix/include"
  --extra-ldflags="-L$prefix/lib -static"
  --extra-libs="-lstdc++"
  --enable-protocol="$(list "${protocols[@]}")"
  --enable-demuxer="$(list "${demuxers[@]}")"
  --enable-muxer="$(list "${muxers[@]}")"
  --enable-parser="$(list "${parsers[@]}")"
  --enable-bsf="$(list "${bsfs[@]}")"
  --enable-decoder="$(list "${decoders[@]}")"
  --enable-encoder="$(list "${encoders[@]}")"
  --enable-filter="$(list "${filters[@]}")"
)
if [ -n "$cross" ]; then
  args+=(--enable-cross-compile --cross-prefix="$cross")
fi

export PKG_CONFIG_PATH="$prefix/lib/pkgconfig"
export PKG_CONFIG_LIBDIR="$prefix/lib/pkgconfig"
# The first pkg-config there is: a cross build would look only for
# "<cross prefix>pkg-config", which Ubuntu lacks, and WinLibs calls it
# pkgconf. PKG_CONFIG_LIBDIR above keeps it to the libraries built here.
for pc in "${cross}pkg-config" pkg-config pkgconf; do
  if command -v "$pc" >/dev/null; then
    args+=(--pkg-config="$pc")
    break
  fi
done
# configure's scratch files: Windows' TMPDIR has backslashes, which the
# shell takes for escapes.
mkdir -p "$build/tmp"
export TMPDIR="$build/tmp"
mkdir -p "$build/ffmpeg"
cd "$build/ffmpeg"
"$srcs/ffmpeg/configure" "${args[@]}" || { tail -40 ffbuild/config.log; exit 1; }
# configure records its own source path in Git Bash's form ("/tmp/..."),
# which a native make cannot open: write it the Windows way.
if win="$(cd "$srcs/ffmpeg" && pwd -W 2>/dev/null)"; then
  msys="$(cd "$srcs/ffmpeg" && pwd)"
  sed -i "s#$msys#$win#g" Makefile ffbuild/config.mak
fi
"$make" -j"$jobs"
strip=strip
[ -n "$cross" ] && strip="${cross}strip"
"$strip" ffmpeg.exe
cp ffmpeg.exe "$out/ffmpeg-enc.exe"
echo "built $out/ffmpeg-enc.exe"
