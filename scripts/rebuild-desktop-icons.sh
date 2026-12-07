#!/bin/sh
set -eu
cd "$(dirname "$0")/.."

# Run on macOS with librsvg, ImageMagick, and Go installed.
brand=assets/brand/desktop
mark=internal/bridge/web/logo.svg
badge=internal/bridge/web/favicon.svg
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT HUP INT TERM
mkdir -p "$brand" "$work/WebDeviceCable.iconset"

rsvg-convert -w 1024 -h 1024 "$badge" > "$work/badge.png"
magick "$work/badge.png" -resize 824x824 -background none -gravity center \
  -extent 1024x1024 "$work/mac-app.png"
for size in 16 32 128 256 512; do
  magick "$work/mac-app.png" -resize "${size}x${size}" -strip \
    "$work/WebDeviceCable.iconset/icon_${size}x${size}.png"
  retina=$((size * 2))
  magick "$work/mac-app.png" -resize "${retina}x${retina}" -strip \
    "$work/WebDeviceCable.iconset/icon_${size}x${size}@2x.png"
done
iconutil -c icns -o "$brand/WebDeviceCable.icns" "$work/WebDeviceCable.iconset"

# The unboxed menu-bar mark lets macOS apply the appropriate foreground color.
rsvg-convert -w 72 -h 72 -o "$brand/macos-menu-bar.png" "$mark"
magick -size 132x124 xc:none \( "$work/badge.png" -resize 88x88 \) \
  -gravity southeast -geometry +20+18 -composite -depth 8 -strip "$brand/macos-installer.png"

magick "$work/badge.png" -resize 256x256 \
  -define icon:auto-resize=256,128,64,48,32,24,16 "$brand/WebDeviceCable.ico"
"${BRIDGE_GO:-go}" run github.com/tc-hib/go-winres@v0.3.3 simply \
  --arch amd64,arm64 --manifest none --icon "$brand/WebDeviceCable.ico" \
  --out cmd/webdevicecable/brand
