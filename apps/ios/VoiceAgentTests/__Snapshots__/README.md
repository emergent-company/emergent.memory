# Golden pixel baselines

One committed PNG per catalogued state and colour scheme, compared pixel by
pixel in `SnapshotCaptureTests.goldenBaselines`. A frame that changes without
the baseline changing fails `ios-test`; a baseline that changes without a
recorded reason is a review finding.

## File names

```
<screen>-<state>-<scheme>@<device>-iOS-<version>.png
```

e.g. `chat-empty-dark@iPhone-17-Pro-iOS-27.2.png`.

The device/OS key is part of the **file name** on purpose. Text is rasterised
per simulator runtime, so a render on iOS 27.3 is not comparable with a baseline
recorded on 27.2 — a global baseline would fail every state the day the runner
updates, and reusing one across runtimes would accept a font change. A run on an
unrecorded runtime reports `no golden … for device <key> (recorded device
key(s): …)` and names the keys that are recorded.

The key is `<device name>-iOS-<runtime version>` (`SIMULATOR_DEVICE_NAME` and
`SIMULATOR_RUNTIME_VERSION`, falling back to `UIDevice`). Both are visible in
the runner log (`Clone 1 of iPhone 17 Pro`, `iOS SDK 27.2`), so a baseline can be
named without opening Xcode. The `Clone N of ` prefix is stripped: parallel
testing runs the `ios-test` suite on a clone, and a clone rasterises text
identically to its base device.

## Recording

Recording is an explicit, local action on the pinned simulator
(**iPhone 17 Pro**, the same device the workflows boot), never something CI does
for itself:

```sh
cd apps/ios
SNAPSHOT_RECORD=1 xcodebuild -project VoiceAgent.xcodeproj -scheme VoiceAgent \
  -destination 'platform=iOS Simulator,name=iPhone 17 Pro' \
  -parallel-testing-enabled NO \
  CODE_SIGNING_ALLOWED=NO \
  -only-testing:VoiceAgentTests/SnapshotCaptureTests/goldenBaselines test
git status apps/ios/VoiceAgentTests/__Snapshots__
```

`SNAPSHOT_RECORD=1` is refused when `CI` is set: a pipeline that records the
pixels it is supposed to verify cannot fail. The command above writes into this
directory (the test resolves it from `#filePath`), so the diff of the commit *is*
the visual change under review.

The rendered PNGs are also copied off the simulator by `ios-snapshots.yml`, so a
baseline can be taken from that artifact and renamed to the key above when the
Mac runner, not a local machine, is the only recording host.

Until the first baseline for the running device/OS is committed,
`goldenBaselines` is **skipped** (the reason is shown in the test report) rather
than failing every iOS PR. Once any baseline exists, a missing one fails, so a
half-recorded catalogue cannot pass silently.

## What the comparison tolerates

- **Per-channel tolerance 3/255.** The renderer produces 16-bit extended-range
  pixels and the PNG is 8-bit, so the same frame can round differently by a
  unit or two. A brand-token change moves tens.
- **Zero differing pixels beyond that.** A moved caret is a few hundred pixels;
  any allowance large enough to absorb raster noise would hide it.

A changed frame size fails outright — that is a layout change, not a rounding
change. A mismatch writes `<name>-actual.png` and a red-on-greyscale
`<name>-diff.png` under `NSHomeDirectory()/snapshot-diffs`.

The existing brightness assertions (`avg`, `min`, `max` per scheme) stay in
`captureCatalog`: they catch "rendered black", which a comparison against a
black baseline would happily accept.
