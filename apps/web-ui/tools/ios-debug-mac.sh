#!/usr/bin/env bash
# Debug the Memory iOS app at runtime on the Mac build machine.
#
# Workflow: rsync local repo changes to the Mac (run subcommand), boot the
# simulator, then drive the installed app via simctl/log/lldb over SSH.
# The app process name is "Memory" (PRODUCT_NAME); bundle id com.emergent.memory.
#
# Usage:
#   tools/ios-debug-mac.sh boot                       # boot the simulator
#   tools/ios-debug-mac.sh run [--no-sync] [--dry-run]  # sync, build, install, launch
#   tools/ios-debug-mac.sh sim [--scenario NAME|FILE] [--base URL --token T]
#                              [--no-sync] [--no-build] [--detach] [--fresh]
#                                                     # the chat dev loop: build,
#                                                     # point at chatsim (or a real
#                                                     # instance), launch, log
#   tools/ios-debug-mac.sh test [Filter] [--no-build]  # filtered unit tests
#   tools/ios-debug-mac.sh test --uitests              # XCUITest loop vs chatsim
#   tools/ios-debug-mac.sh timeline                   # chatsim's frame timeline
#   tools/ios-debug-mac.sh --dry-run                  # print the rsync plan only
#   tools/ios-debug-mac.sh log [predicate]            # live os_log stream for process "Memory"
#   tools/ios-debug-mac.sh logs [predicate] [--last 10m]  # historical log show
#   tools/ios-debug-mac.sh screenshot [outfile]       # png; '-' or omitted streams raw to stdout
#   tools/ios-debug-mac.sh crash [--latest N]         # list recent .ips crash reports
#   tools/ios-debug-mac.sh crash --symbolicate <path> # symbolicate a .ips report
#   tools/ios-debug-mac.sh bt [name|pid]              # LLDB backtrace of running app
#   tools/ios-debug-mac.sh terminate                  # kill app on booted simulator
#   tools/ios-debug-mac.sh app                        # print resolved config + simulator state
#
# Target config (required, no repo-specific defaults — see
# apps/connector.mac/Scripts/lib/mac-remote.sh and apps/connector.mac/.env.example).
# Set in the environment or in apps/connector.mac/.env:
#   MEMORY_MAC_HOST        SSH host, e.g. my-mini.local (empty string = local dest)
#   MEMORY_MAC_PATH        project dir on Mac, e.g. ~/code/emergent.memory-macbuild (no spaces)
#   MEMORY_MAC_IOS_SUBDIR  iOS subtree under MEMORY_MAC_PATH (default: client/ios)
#
# Other env overrides:
#   SCHEME                 Xcode scheme (default: VoiceAgent)
#   VERBOSE=1              full xcodebuild output (default: -quiet, errors only)
#   BUNDLE_ID              app bundle id (default: com.emergent.memory)
#   UDID                   simulator device id (default: auto-detect)
#   APP_PATH               built .app path on Mac (default: build/DerivedData/Build/Products/Debug-iphonesimulator/Memory.app)
#   ALLOW_SYNC_INTO_GIT=1  permit syncing into a git-checkout root (dangerous)
#   ALLOW_DELETE_IN_GIT=1  permit --delete into a git work tree (dangerous)

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)" # monorepo root
MAC_SRC="$ROOT/apps/ios"

# shellcheck source=../../../apps/connector.mac/Scripts/lib/mac-remote.sh
# shellcheck disable=SC1091
. "$HERE/../../../apps/connector.mac/Scripts/lib/mac-remote.sh"

SCHEME="${SCHEME:-VoiceAgent}"
BUNDLE_ID="${BUNDLE_ID:-com.emergent.memory}"
APP_PATH="${APP_PATH:-build/DerivedData/Build/Products/Debug-iphonesimulator/Memory.app}"

# The scenario list is local, so answer it without a Mac to reach.
if [[ "${1:-}" == "--list-scenarios" || "${1:-}" == "sim" && "${2:-}" == "--list-scenarios" ]]; then
  exec python3 "$MAC_SRC/tools/chatsim.py" --list
fi

# Resolve/validate the remote target up front (fail fast).
mac_resolve_target client/ios MEMORY_MAC_IOS_SUBDIR

# Auto-detect the simulator UDID unless the caller overrides it.
detect_udid() {
  mac_ssh "xcrun simctl list devices available | grep -i iphone | head -1 | sed -E 's/.*\(([0-9A-F-]{36})\).*/\1/'"
}

UDID="${UDID:-$(detect_udid)}"

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d'; }

SIM_NAME="${IOS_SIM_NAME:-iPhone 17 Pro}"
CHATSIM_PORT="${CHATSIM_PORT:-8788}"
CHATSIM_REMOTE_LOG="/tmp/memory-chatsim.log"
CHATSIM_REMOTE_PID="/tmp/memory-chatsim.pid"

# A stable simulator: match the name exactly (grep for "iPhone 17 Pro" also
# matches "iPhone 17 Pro Max"), falling back to the first available iPhone.
resolve_udid_exact() {
  mac_ssh "xcrun simctl list devices available -j" | SIM_NAME="$SIM_NAME" python3 -c '
import json, os, sys
name = os.environ["SIM_NAME"]
data = json.load(sys.stdin)["devices"]
for runtime, devices in data.items():
    for device in devices:
        if device.get("name") == name and device.get("isAvailable", True):
            print(device["udid"]); raise SystemExit
for runtime, devices in data.items():
    for device in devices:
        if "iPhone" in device.get("name", "") and device.get("isAvailable", True):
            print(device["udid"]); raise SystemExit
raise SystemExit("no available iPhone simulator on the Mac")
'
}

# chatsim runs on the Mac (the simulator shares its loopback). It is reused
# across runs so a scenario change is a POST, not a restart — but only when the
# process is running the script that is on disk now. A stale server is the worst
# possible state to debug from: it answers, it looks healthy, and it serves the
# behaviour you just edited away.
chatsim_ensure() {
  local healthy running expected
  healthy="$(mac_ssh "curl -fsS --max-time 2 http://127.0.0.1:$CHATSIM_PORT/__health 2>/dev/null" || true)"
  if [[ -n "$healthy" ]]; then
    running="$(echo "$healthy" | python3 -c 'import json,sys; print(json.load(sys.stdin).get("source",""))' 2>/dev/null || true)"
    expected="$(mac_ssh "cd $MAC_CHECKOUT_PATH && shasum -a 256 '$MAC_SUBTREE/tools/chatsim.py' | cut -c1-16")"
    if [[ -n "$running" && "$running" == "$expected" ]]; then
      echo "==> chatsim already up on :$CHATSIM_PORT (source $running)"
      return 0
    fi
    echo "==> chatsim on :$CHATSIM_PORT is stale (running ${running:-?}, file $expected) — restarting"
    mac_ssh "pkill -f 'chatsim.py --port $CHATSIM_PORT' 2>/dev/null || true"
    for _ in $(seq 1 20); do
      mac_ssh "curl -fsS --max-time 1 http://127.0.0.1:$CHATSIM_PORT/__health >/dev/null 2>&1" || break
      sleep 0.1
    done
  fi
  echo "==> starting chatsim on the Mac (:$CHATSIM_PORT)"
  mac_ssh "cd $MAC_CHECKOUT_PATH && nohup python3 '$MAC_SUBTREE/tools/chatsim.py' --port $CHATSIM_PORT >'$CHATSIM_REMOTE_LOG' 2>&1 & echo \$! > '$CHATSIM_REMOTE_PID'"
  for _ in $(seq 1 40); do
    if mac_ssh "curl -fsS --max-time 1 http://127.0.0.1:$CHATSIM_PORT/__health >/dev/null 2>&1"; then
      return 0
    fi
    sleep 0.25
  done
  echo "::error:: chatsim did not come up; see $CHATSIM_REMOTE_LOG on $MAC_HOST" >&2
  mac_ssh "tail -20 '$CHATSIM_REMOTE_LOG' 2>/dev/null" >&2 || true
  return 1
}

# Accepts a built-in name or a scenario file; either way the Mac gets JSON.
chatsim_apply_scenario() {
  local scenario="$1" payload
  if [[ -f "$scenario" ]]; then
    payload="$(cat "$scenario")"
  else
    payload="$(ROOT="$ROOT" python3 - "$scenario" <<'PY'
import json, os, sys
sys.path.insert(0, os.path.join(os.environ["ROOT"], "apps/ios/tools"))
import chatsim
print(json.dumps(chatsim.SCENARIOS[sys.argv[1]]))
PY
)"
  fi
  # Compact so the whole scenario survives one remote shell word; it holds only
  # double quotes, so single-quoting it remotely is safe.
  payload="$(echo "$payload" | tr -d '\n')"
  mac_ssh "curl -fsS -X POST http://127.0.0.1:$CHATSIM_PORT/__scenario -H 'Content-Type: application/json' -d '$payload' >/dev/null"
  echo "==> scenario: $payload"
}

MAC_DRY_RUN=0

cmd="${1:-}"
shift || true

# `--dry-run` at the top level previews the sync plan (same as `run --dry-run`).
if [[ "$cmd" == "--dry-run" ]]; then
  MAC_DRY_RUN=1
  cmd="run"
fi

case "$cmd" in

  boot)
    # raw: xcrun simctl list devices available | grep -i iphone | head -1
    #      xcrun simctl boot <udid> && xcrun simctl bootstatus <udid> -b
    echo "==> booting simulator UDID=$UDID"
    mac_ssh "xcrun simctl boot '$UDID' 2>/dev/null || true; xcrun simctl bootstatus '$UDID' -b"
    ;;

  run)
    # raw: rsync ... && xcodebuild -project 'client/ios/VoiceAgent.xcodeproj' -scheme 'VoiceAgent' \
    #        -destination 'generic/platform=iOS Simulator' -derivedDataPath 'build/DerivedData' \
    #        CODE_SIGNING_ALLOWED=NO build -quiet \
    #      && xcrun simctl install booted '<APP_PATH>' \
    #      && xcrun simctl launch --console-pty booted 'com.emergent.memory'
    SYNC=1
    if [[ "${1:-}" == "--no-sync" ]]; then SYNC=0; shift || true; fi
    if [[ "${1:-}" == "--dry-run" ]]; then MAC_DRY_RUN=1; shift || true; fi
    if [[ "$SYNC" == 1 ]]; then mac_rsync_guarded "$MAC_SRC"; fi
    if [[ "$MAC_DRY_RUN" == 1 ]]; then echo "==> dry run: not building"; exit 0; fi

    BUILD_CMD="xcodebuild -project '$MAC_SUBTREE/VoiceAgent.xcodeproj'"
    BUILD_CMD="$BUILD_CMD -scheme '$SCHEME'"
    BUILD_CMD="$BUILD_CMD -destination 'generic/platform=iOS Simulator'"
    BUILD_CMD="$BUILD_CMD -derivedDataPath 'build/DerivedData'"
    BUILD_CMD="$BUILD_CMD CODE_SIGNING_ALLOWED=NO build"
    if [[ -z "${VERBOSE:-}" ]]; then BUILD_CMD="$BUILD_CMD -quiet"; fi

    echo "==> ssh $MAC_HOST: $BUILD_CMD"
    mac_ssh "cd $MAC_CHECKOUT_PATH && $BUILD_CMD"
    echo "==> install + launch (Ctrl-C stops; stdout streams via --console-pty)"
    mac_ssh "cd $MAC_CHECKOUT_PATH && xcrun simctl install booted '$APP_PATH' && xcrun simctl launch --console-pty booted '$BUNDLE_ID'"
    ;;

  sim)
    SCENARIO="healthy"
    BASE=""
    TOKEN="emt_chatsim"
    SYNC=1
    DO_BUILD=1
    DETACH=0
    KEEP_DATA=0
    while [[ $# -gt 0 ]]; do
      case "$1" in
        --scenario) SCENARIO="${2:?--scenario needs a name or file}"; shift 2 ;;
        --base) BASE="${2:?--base needs a URL}"; shift 2 ;;
        --token) TOKEN="${2:?--token needs a device credential}"; shift 2 ;;
        --no-sync) SYNC=0; shift ;;
        --no-build) DO_BUILD=0; shift ;;
        --detach) DETACH=1; shift ;;
        --keep-data) KEEP_DATA=1; shift ;;
        --list-scenarios) python3 "$MAC_SRC/tools/chatsim.py" --list; exit 0 ;;
        *) echo "unknown arg for sim: $1" >&2; exit 2 ;;
      esac
    done

    UDID="$(resolve_udid_exact)"
    echo "==> simulator: $SIM_NAME ($UDID)"

    # Sync before chatsim: the server is a file in the synced subtree.
    if [[ "$SYNC" == 1 ]]; then mac_rsync_guarded "$MAC_SRC"; fi

    # A real instance replaces chatsim entirely; otherwise the loop owns :8788.
    if [[ -n "$BASE" ]]; then
      echo "==> gateway: $BASE (real instance)"
    else
      BASE="http://127.0.0.1:$CHATSIM_PORT"
      chatsim_ensure
      chatsim_apply_scenario "$SCENARIO"
    fi

    if [[ "$DO_BUILD" == 1 ]]; then
      BUILD_CMD="xcodebuild -project '$MAC_SUBTREE/VoiceAgent.xcodeproj'"
      BUILD_CMD="$BUILD_CMD -scheme '$SCHEME'"
      BUILD_CMD="$BUILD_CMD -destination 'generic/platform=iOS Simulator'"
      BUILD_CMD="$BUILD_CMD -derivedDataPath 'build/DerivedData'"
      BUILD_CMD="$BUILD_CMD CODE_SIGNING_ALLOWED=NO build"
      if [[ -z "${VERBOSE:-}" ]]; then BUILD_CMD="$BUILD_CMD -quiet"; fi
      echo "==> ssh $MAC_HOST: $BUILD_CMD"
      mac_ssh "cd $MAC_CHECKOUT_PATH && $BUILD_CMD"
    fi

    # Seed the connection through the legacy single-connection path: a device
    # credential in `alfred.apiKey` with no stored project list makes
    # MemoryProjectStore synthesize the connection on first launch. Uninstall
    # first, or the previous run's stored list wins and the new base is ignored.
    LAUNCH_ARGS="-alfred.apiBaseURL $BASE -alfred.tokenEndpoint $BASE/api/token -alfred.apiKey $TOKEN -alfred.serverURL ws://127.0.0.1:7880"
    mac_ssh "set -x; xcrun simctl boot '$UDID' 2>/dev/null || true; xcrun simctl bootstatus '$UDID' -b" >/dev/null
    if [[ "$KEEP_DATA" == 0 ]]; then
      mac_ssh "xcrun simctl uninstall '$UDID' '$BUNDLE_ID' >/dev/null 2>&1 || true"
    fi
    mac_ssh "cd $MAC_CHECKOUT_PATH && set -x; xcrun simctl install '$UDID' '$APP_PATH' && xcrun simctl terminate '$UDID' '$BUNDLE_ID' 2>/dev/null; xcrun simctl launch '$UDID' '$BUNDLE_ID' $LAUNCH_ARGS"

    if [[ "$DETACH" == 1 ]]; then
      echo "==> launched. Logs: tools/ios-debug-mac.sh log"
      exit 0
    fi

    echo "==> log stream (subsystem com.emergent.memory) — Ctrl-C to stop"
    mac_ssh "xcrun simctl spawn '$UDID' log stream --info --debug --predicate 'subsystem == \"com.emergent.memory\"' --style compact"
    ;;

  test)
    FILTER=""
    DO_BUILD=1
    USE_CHATSIM=0
    SYNC=1
    UNINSTALL=0
    while [[ $# -gt 0 ]]; do
      case "$1" in
        --no-build) DO_BUILD=0; shift ;;
        --no-sync) SYNC=0; shift ;;
        --chatsim) USE_CHATSIM=1; shift ;;
        --uitests) USE_CHATSIM=1; UNINSTALL=1; FILTER="VoiceAgentUITests"; shift ;;
        -*) echo "unknown arg for test: $1" >&2; exit 2 ;;
        *) FILTER="$1"; shift ;;
      esac
    done
    if [[ "$SYNC" == 1 ]]; then mac_rsync_guarded "$MAC_SRC"; fi
    UDID="$(resolve_udid_exact)"
    mac_ssh "xcrun simctl boot '$UDID' 2>/dev/null || true; xcrun simctl bootstatus '$UDID' -b" >/dev/null
    # The UI loop's launch arguments seed the connection through the legacy
    # single-connection path, which only runs with no stored project list.
    if [[ "$UNINSTALL" == 1 ]]; then
      mac_ssh "xcrun simctl uninstall '$UDID' '$BUNDLE_ID' >/dev/null 2>&1 || true"
    fi

    TEST_CMD="xcodebuild -project '$MAC_SUBTREE/VoiceAgent.xcodeproj' -scheme '$SCHEME'"
    TEST_CMD="$TEST_CMD -destination 'platform=iOS Simulator,id=$UDID'"
    # The scheme marks the test action parallelizable, which makes xcodebuild
    # CLONE the pinned destination and run classes in parallel — so anything a
    # test writes into the app's data container (the snapshot catalogue's PNGs)
    # lands in a clone whose container is deleted at the end of the run. The
    # loop collects from the pinned device, so keep it the one that runs.
    TEST_CMD="$TEST_CMD -parallel-testing-enabled NO"
    TEST_CMD="$TEST_CMD -derivedDataPath 'build/DerivedData' CODE_SIGNING_ALLOWED=NO"
    if [[ -n "$FILTER" ]]; then TEST_CMD="$TEST_CMD -only-testing:$FILTER"; fi
    if [[ "$DO_BUILD" == 1 ]]; then TEST_CMD="$TEST_CMD test"; else TEST_CMD="$TEST_CMD test-without-building"; fi
    if [[ -z "${VERBOSE:-}" ]]; then TEST_CMD="$TEST_CMD -quiet"; fi
    # `TEST_RUNNER_*` is how xcodebuild forwards a variable into the test host:
    # the integration suite is disabled unless CHATSIM_BASE names a server.
    if [[ "$USE_CHATSIM" == 1 ]]; then
      chatsim_ensure
      TEST_CMD="TEST_RUNNER_CHATSIM_BASE=http://127.0.0.1:$CHATSIM_PORT $TEST_CMD"
    fi
    echo "==> ssh $MAC_HOST: $TEST_CMD"
    mac_ssh "cd $MAC_CHECKOUT_PATH && $TEST_CMD"
    ;;

  timeline)
    echo "==> chatsim timeline"
    mac_ssh "curl -fsS http://127.0.0.1:$CHATSIM_PORT/__timeline" | python3 -m json.tool
    ;;

  log)
    # raw: xcrun simctl spawn booted log stream --predicate 'process == "Memory"' --style compact
    PRED="${1:-process == \"Memory\"}"
    UDID="$(resolve_udid_exact)"
    echo "==> log stream on $UDID (predicate: $PRED) — Ctrl-C to stop"
    mac_ssh "xcrun simctl spawn '$UDID' log stream --info --predicate '$PRED' --style compact"
    ;;

  logs)
    # raw: xcrun simctl spawn booted log show --last 10m --predicate 'process == "Memory"'
    PRED='process == "Memory"'
    LAST="10m"
    while [[ $# -gt 0 ]]; do
      case "$1" in
        --last) LAST="${2:?--last needs a value}"; shift 2 ;;
        *) PRED="$1"; shift ;;
      esac
    done
    UDID="$(resolve_udid_exact)"
    echo "==> log show --last $LAST on $UDID (predicate: $PRED)"
    mac_ssh "xcrun simctl spawn '$UDID' log show --info --last '$LAST' --predicate '$PRED'"
    ;;

  screenshot)
    # raw (remote file): xcrun simctl io booted screenshot /tmp/memory-<ts>.png
    # raw (stdout):      xcrun simctl io booted screenshot /tmp/memory-<ts>.png > file
    TS="$(date +%Y%m%d-%H%M%S)"
    REMOTE="/tmp/memory-$TS.png"
    UDID="$(resolve_udid_exact)"
    OUT="${1:-}"
    if [[ -z "$OUT" || "$OUT" == "-" ]]; then
      # stream raw PNG bytes over ssh stdout; caller redirects: ... > shot.png
      mac_ssh "xcrun simctl io '$UDID' screenshot '$REMOTE' >/dev/null 2>&1; cat '$REMOTE'"
    else
      # capture on Mac, then scp back to the local path
      mac_ssh "xcrun simctl io '$UDID' screenshot '$REMOTE'"
      scp -q "$MAC_HOST:$REMOTE" "$OUT"
      mac_ssh "rm -f '$REMOTE'"
      echo "==> screenshot: $OUT"
    fi
    ;;

  crash)
    # raw: ls -t ~/Library/Logs/DiagnosticReports/*.ips | head -N
    #      ls -t ~/Library/Developer/CoreSimulator/Devices/<UDID>/data/Library/Logs/CrashReporter/*.ips | head -N
    #      xcrun symbolicatecrash <path> Memory.app.dSYM
    if [[ "${1:-}" == "--symbolicate" ]]; then
      CRASH_PATH="${2:?--symbolicate needs a path}"
      # dSYM lives next to the built app in DerivedData
      DSYM="$(dirname "$APP_PATH")/Memory.app.dSYM"
      echo "==> symbolicating $CRASH_PATH with $DSYM"
      mac_ssh "cd $MAC_CHECKOUT_PATH && if [ ! -d '$DSYM' ]; then echo 'WARNING: dSYM missing at $DSYM — rebuild with run (Debug build) to preserve symbols'; fi; xcrun symbolicatecrash '$CRASH_PATH' '$DSYM'"
    else
      N=5
      if [[ "${1:-}" == "--latest" ]]; then N="${2:?--latest needs a count}"; fi
      echo "==> recent crash reports (last $N)"
      mac_ssh "ls -t ~/Library/Logs/DiagnosticReports/*.ips 2>/dev/null | head -$N; echo '--- simulator CrashReporter ---'; ls -t ~/Library/Developer/CoreSimulator/Devices/'$UDID'/data/Library/Logs/CrashReporter/*.ips 2>/dev/null | head -$N"
    fi
    ;;

  bt)
    # raw (app not running): xcrun simctl launch --wait-for-debugger booted 'com.emergent.memory' & sleep 2
    #      lldb --batch -o 'process attach --pid $(pgrep -f Memory)' -o 'bt all' -o 'detach' -o 'quit'
    # raw (app running):     lldb --batch -o 'process attach --pid $(pgrep -f Memory)' -o 'bt all' -o 'detach' -o 'quit'
    # Note: $(pgrep -f ...) must expand REMOTELY, hence escaped inside single quotes.
    TARGET="${1:-Memory}"
    mac_ssh "if ! pgrep -f '$TARGET' >/dev/null 2>&1; then xcrun simctl launch --wait-for-debugger booted '$BUNDLE_ID' & sleep 2; fi; PID=\$(pgrep -f $TARGET); lldb --batch -o \"process attach --pid \$PID\" -o 'bt all' -o 'detach' -o 'quit'"
    ;;

  terminate)
    # raw: xcrun simctl terminate booted com.emergent.memory
    echo "==> terminate $BUNDLE_ID"
    mac_ssh "xcrun simctl terminate booted '$BUNDLE_ID'"
    ;;

  app)
    # print resolved debug config for sanity-checking
    echo "BUNDLE_ID=$BUNDLE_ID"
    echo "UDID=$UDID"
    echo "APP_PATH=$APP_PATH"
    echo "MAC_HOST=$MAC_HOST"
    echo "MAC_PATH=$MAC_CHECKOUT_PATH"
    echo "MAC_SUBTREE=$MAC_SUBTREE"
    echo "SCHEME=$SCHEME"
    echo "--- simulator state ---"
    mac_ssh "xcrun simctl list devices | grep -i booted || echo '(none booted — run: tools/ios-debug-mac.sh boot)'"
    ;;

  -h|--help)
    usage
    exit 0
    ;;

  *)
    echo "unknown command: $cmd" >&2
    usage >&2
    exit 2
    ;;
esac
