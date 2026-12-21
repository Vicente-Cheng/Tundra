# Run from the checkout root after demo/run.sh or downloading its transcript.
Output bin/tundra.mp4
Require python3
Set Shell bash
Set Width 1600
Set Height 1000
Set FontFamily "DejaVu Sans Mono"
Set FontSize 30
Set LineHeight 1.07
Set Padding 36
Set Framerate 12
Set Theme "TokyoNight"
Hide
Type "python3 demo/replay.py"
Enter
Wait+Screen@5s /Share an existing PVC/
Show
Wait+Screen@100s /Both Pods see the same two reports/
Sleep 5s
