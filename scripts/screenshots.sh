#!/bin/sh
# Regenerates the README screenshots in docs/img from demo traffic.
# Needs Go, Google Chrome (or set CHROME) and ImageMagick.
set -eu
cd "$(dirname "$0")/.."

chrome=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
out=docs/img
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

DATACAT_SHOTS="$tmp" go test ./internal/ui -run '^TestScreenshots$' -count=1 >/dev/null
mkdir -p "$out"
# the shots the README uses; the test renders every tab
for name in overview errors performance geo report explore; do
	f="$tmp/$name.html"
	"$chrome" --headless --disable-gpu --hide-scrollbars --force-device-scale-factor=2 \
		--default-background-color=00000000 --window-size=1520,1060 \
		--screenshot="$tmp/$name.png" "file://$f" 2>/dev/null
	# cut the transparent margin, keeping room for the window shadow
	magick "$tmp/$name.png" -trim +repage -bordercolor none -border 24 -strip "$out/$name.png"
	echo "$out/$name.png"
done
