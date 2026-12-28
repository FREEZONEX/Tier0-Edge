#!/usr/bin/env bash
# build.sh TARGET PAYLOAD CACHE  |  build.sh fetch CACHE
# The backend handles RTSP/RTP, sampling and JPEG. Only raw video crosses
# these pipes. Never autodetect libraries on a developer's build machine.
set -euo pipefail
version=8.1.1
sha256=b6863adde98898f42602017462871b5f6333e65aec803fdd7a6308639c52edf3
archive="ffmpeg-$version.tar.xz"
url="https://ffmpeg.org/releases/$archive"
target=${1:?missing target}
if [[ $target == fetch ]]; then
  cache=${2:?missing cache}
else
  payload=${2:?missing payload}
  cache=${3:?missing cache}
fi
if command -v cygpath >/dev/null; then
  cache=$(cygpath -u "$cache")
  if [[ $target != fetch ]]; then payload=$(cygpath -u "$payload"); fi
fi
mkdir -p "$cache"
cache=$(cd "$cache" && pwd)
work=$(mktemp -d "${TMPDIR:-/tmp}/tier0-ffmpeg.XXXXXXXX")
trap 'rm -r -- "$work"' EXIT
verify() {
  local actual
  if command -v sha256sum >/dev/null; then actual=$(sha256sum "$1"); else actual=$(shasum -a 256 "$1"); fi
  [[ ${actual%% *} == "$sha256" ]] || { echo "FFmpeg source checksum mismatch: $1" >&2; exit 1; }
}
if [[ ! -f "$cache/$archive" ]]; then
  curl -fsSL --retry 3 "$url" -o "$work/$archive"
  verify "$work/$archive"
  mv "$work/$archive" "$cache/$archive"
fi
verify "$cache/$archive"
if [[ $target == fetch ]]; then exit 0; fi

mkdir -p "$payload/backend" "$payload/licenses"
payload=$(cd "$payload" && pwd)
tar -xf "$cache/$archive" -C "$work"
cd "$work/ffmpeg-$version"
binary=ffmpeg
args=()
case "$target" in
  linux/amd64|linux/arm64)
    case "$target:$(uname -s):$(uname -m)" in
      linux/amd64:Linux:x86_64|linux/arm64:Linux:aarch64|linux/arm64:Linux:arm64) ;;
      *) echo "Build $target on a matching Linux host" >&2; exit 1 ;;
    esac
    ;;
  windows/amd64)
    binary=ffmpeg.exe
    args+=(--target-os=mingw32 --arch=x86_64 --extra-ldflags=-static)
    if [[ $(uname -s) == Linux ]]; then
      args+=(--enable-cross-compile --cross-prefix=x86_64-w64-mingw32-)
    fi
    ;;
  darwin/arm64|darwin/amd64)
    cpu=arm64
    if [[ $target == darwin/amd64 ]]; then cpu=x86_64; fi
    args+=(--target-os=darwin --arch="$cpu" --extra-ldflags=-Wl,-dead_strip)
    if [[ $(uname -s) == Linux ]]; then
      export PATH="/usr/lib/llvm-19/bin:$PATH"
      args+=(--enable-cross-compile --ar=llvm-ar --ranlib=llvm-ranlib --strip=llvm-strip --nm=llvm-nm)
      if [[ -n ${TIER0_MACOS_SDK:-} ]]; then
        clang="${TIER0_MACOS_SWIFT_ROOT:?}/bin/clang"
        args+=(--cc="$clang -target $cpu-apple-macosx13.0 -isysroot $TIER0_MACOS_SDK --ld-path=${TIER0_MACOS_LD64:-/usr/lib/llvm-19/bin/ld64.lld} -mlinker-version=1115.7.3")
      else
        args+=(--cc="${TIER0_MACOS_CLANG:-$cpu-apple-macos-clang}")
      fi
    else
      args+=(--cc="clang -target $cpu-apple-macosx13.0")
      if [[ $(uname -m) != "$cpu" ]]; then args+=(--enable-cross-compile); fi
    fi
    ;;
  *) echo "Unsupported camera decoder target: $target" >&2; exit 1 ;;
esac

./configure --disable-everything --disable-autodetect --disable-network --disable-doc \
  --disable-debug --disable-ffprobe --disable-ffplay --disable-avdevice --disable-swresample \
  --disable-shared --enable-static --enable-small --enable-ffmpeg --enable-protocol=pipe \
  --enable-demuxer=h264,hevc --enable-parser=h264,hevc --enable-decoder=h264,hevc \
  --enable-filter=scale,format,buffer,buffersink,null --enable-encoder=wrapped_avframe \
  --enable-muxer=yuv4mpegpipe "${args[@]}"
# configure may silently drop a requested component if a dependency is missing.
for component in H264_DECODER HEVC_DECODER H264_DEMUXER HEVC_DEMUXER H264_PARSER HEVC_PARSER \
  PIPE_PROTOCOL SCALE_FILTER WRAPPED_AVFRAME_ENCODER YUV4MPEGPIPE_MUXER; do
  grep -qx "#define CONFIG_${component} 1" config_components.h || { echo "Missing FFmpeg component: $component" >&2; exit 1; }
done
make -j"${TIER0_FFMPEG_JOBS:-4}" "$binary"
install -m 755 "$binary" "$payload/backend/$binary"
install -m 644 COPYING.LGPLv2.1 "$payload/licenses/FFmpeg-LGPL-2.1.txt"
printf 'FFmpeg %s (unmodified)\n%s\nSHA256 %s\n' "$version" "$url" "$sha256" > "$payload/licenses/FFmpeg-source.txt"
