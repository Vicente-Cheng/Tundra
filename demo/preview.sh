#!/usr/bin/env bash
# Pick a completed frame from each scene. Adjust the offsets after re-recording.
set -euo pipefail
frames=$(mktemp -d)
trap 'rm -rf "$frames"' EXIT
offsets=(7 17 25 37 50 62)
for i in "${!offsets[@]}"; do
  ffmpeg -v error -ss "${offsets[i]}" -i bin/tundra.mp4 -frames:v 1 \
    -vf scale=800:-1:flags=lanczos "$frames/$i.png"
  test -s "$frames/$i.png"
done
ffmpeg -v error -y -framerate 1/3 -i "$frames/%d.png" \
  -filter_complex 'split[a][b];[a]palettegen=max_colors=96[p];[b][p]paletteuse=dither=none' \
  -loop 0 -final_delay 300 bin/preview.gif
