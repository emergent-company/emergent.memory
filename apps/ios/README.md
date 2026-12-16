# Memory iOS Client

Native iOS client for talking to **Memory** (`alfred`). Two transports, one
conversation:

- **Text** goes over the gateway's HTTP chat stream (`POST /api/chat`, SSE) with
  the device credential. It needs no LiveKit server, no token endpoint and no
  bridge worker, so it works on a project with voice disabled and on a
  deployment with no voice stack.
- **Voice** goes over the self-hosted LiveKit infrastructure (a server-minted
  room token, agent dispatch, mic capture). No camera, no screen share.

The Text | Voice switch joins or leaves the room for the same conversation;
leaving a call keeps the chat.

## Provenance

Forked from [`livekit-examples/agent-starter-swift`](https://github.com/livekit-examples/agent-starter-swift) (MIT).

- Upstream commit: `79ac0292dd8d691c13fa144a611184d7f977ccf7`
  (2026-08-04, "Add audio options panel with voice processing mode picker (#48)")
- Dependency pins are kept exactly as upstream (`Package.resolved`):
  - `livekit/client-sdk-swift` **2.16.0** (`79fb2beee98e45556bffebefa50b5d05c3382af1`)
  - `livekit/components-swift` **0.1.7** (`9f28db3ae5d2b51f3033ea725c952ddacb5657d0`)
- Targets: iOS 18.0+, Swift 6.0 (strict concurrency). Pure SwiftUI.

## What this app does

Text turns (`HTTPChatTransport`) POST `{ agentDefinitionId?, conversationId?, message }`
to the gateway's `/api/chat` and render the SSE frames (`meta`, `token`,
`thinking`, `subagent`, `mcp_tool`, `question`, `approval`, `ui`, `error`,
`done`) through the same transcript, activity and A2UI stores voice uses.
`citations` is decoded and then ignored — this client has no citation UI, so it
does not pretend to have one.
Decisions go to `/api/chat/questions/{id}/respond|cancel`. A device credential
can now stop an agent-backed text run over the gateway's
`POST /api/chat/runs/{runId}/cancel` (owner-checked server-side), and the SSE
`meta` frame carries the `runId` once the run exists. This client's text
composer does not yet render a stop control; closing the HTTP stream still only
detaches the client while the run continues, so the stop action is follow-up
work (#81 step 3).

Voice turns:

1. Reads connection settings from `UserDefaults` (see `MemoryConfig` below).
2. POSTs `{ identity, room, agent }` to the Memory token endpoint
   (`POST /api/token`, guarded by an `X-API-Key` header) and receives
   `{ server_url, participant_token }`.
3. Joins the room with a server-minted token. Agent dispatch is baked into the
   token server-side (`room_config.agents`), so the app never holds LiveKit
   credentials.
4. Publishes the mic with **echo cancellation enabled** from the first captured
   frame (`RoomOptions.defaultAudioCaptureOptions`); Memory uses Gemini-native
   activity detection (no server VAD), so client AEC is what makes barge-in work.
5. Consumes Memory's text-stream signals:
   - `lk.agent.ready` → cue-to-speak chime (system sound `1057` "Tink",
     configurable via `MemoryConfig.chimeSoundID`)
   - `lk.agent.events` → `user_state_changed` / `new_state == "away"` ends the
     session
   - `lk.transcription` → final *user* transcripts scanned for exit keywords
     (default `["goodbye"]`, configurable) end the session
6. Ends the session and returns to idle when the agent participant leaves.

## Configuration (`MemoryConfig`)

Stable, public API the settings screen binds to. All keys live in
`UserDefaults` (standard suite); property names are stable — do not rename.

| Property | UserDefaults key | Default |
|---|---|---|
| `serverURL` | `alfred.serverURL` | `ws://localhost:7880` |
| `agentName` | `alfred.agentName` | `alfred` |
| `tokenEndpoint` | `alfred.tokenEndpoint` | `http://localhost:8095/api/token` |
| `apiKey` | `alfred.apiKey` | `""` (a scoped `emt_` device credential, sent as `X-API-Key`) |
| `exitKeywords` | `alfred.exitKeywords` | `["goodbye"]` |
| `agentConnectTimeout` | `alfred.agentConnectTimeout` | `20` (seconds) |
| `chimeSoundID` | `alfred.chimeSoundID` | `1057` |
| `participantIdentity` | `alfred.participantIdentity` | generated once per install (not for the settings UI) |

API: `MemoryConfig()` loads from `UserDefaults`; `config.save()` persists;
`MemoryConfig.reset()` restores build-time defaults. The configuration is read
once when `MemorySessionController` is created — the settings screen must
recreate the controller (or relaunch the app) after saving changes.

## Token endpoint contract

`POST {tokenEndpoint}` with header `X-API-Key: {apiKey}` and body:

```json
{ "identity": "...", "agent": "alfred" }
```

`room` is optional: when omitted the server derives a fresh per-token room
(`<agent>-ios-<hex8>`) and bakes it into the JWT grant, so the client never
manages a room name.

Response: `{ "server_url": "...", "participant_token": "..." }` (the SDK's
`TokenSourceResponse` shape). Non-2xx responses and unreachable endpoints are
surfaced as a "token fetch" failure with a Retry button.

## Project layout

- `VoiceAgent/VoiceAgentApp.swift` — `@main` app entry point.
- `VoiceAgent/Memory/MemoryConfig.swift` — config + UserDefaults keys.
- `VoiceAgent/Memory/MemoryTokenSource.swift` — `EndpointTokenSource` for the
  Memory token endpoint.
- `VoiceAgent/Memory/MemorySessionController.swift` — session lifecycle, failure
  classification, signal handling (ready chime / away / exit keywords /
  agent-left).
- `VoiceAgent/App/FailureBannerView.swift` — the app-wide failure presentation
  (media-error snackbar, connection-failure card, failed-turn card, history
  error banner; state is a plain `MemoryFailure` enum).
- `Shared/` — compiled into **both** the app and the share extension: the App
  Group connection mirror, the capture model, the on-disk queue, and the
  remember client. Foundation/ImageIO only, no app types, so it can build in a
  ~30 s extension.
- `MemoryShare/` — the share extension (`com.apple.share-services`): item
  extraction, HEIC→JPEG transcode, the compose sheet.
- `VoiceAgent/Share/` — the app side of sharing: the drain that uploads queued
  captures and the inbox the picker's tray badge opens.
- Renaming policy: project/target/folder names keep the upstream `VoiceAgent`
  names; only the **user-visible** product name (`Memory`), bundle id
  (`com.emergent.memory`), and display name were changed, via `VoiceAgent.xcconfig`
  and `Info.plist`.

## Sharing into Memory

Memory appears in the iOS share sheet for a **link** (Safari, or any app that
shares a URL), a **photo**, a **document** (PDF and friends), an **audio file**
and **selected text**. Every share carries one comment field — the note is what
makes a bare photo useful, and it is the fallback document text when the parser
finds nothing to extract.

Where a share goes:

| Shared | Path |
|---|---|
| Link / text | Posted straight from the extension to `POST /api/projects/{id}/remember`; Memory answers `202 {run_id}` as soon as the run exists. |
| Photo / document / audio | Written to the shared queue and uploaded by the **app** to `POST /api/projects/{id}/remember/file`. |
| Anything, while offline | Queued; uploaded the next time the app is open and connected. |

Files never upload from inside the extension: Memory polls document conversion
for up to 120 s before it answers a file remember, and a share extension is
killed at about 30 s. The app drains the queue on launch and on every return to
the foreground, and the picker shows a tray badge with the pending count; the
sheet behind it lists each capture with its state, its failure count once it has
failed more than once, and offers Retry only when the recorded refusal is one a
retry could change (a transport failure or a 5xx), Remove always.

Photos are transcoded to JPEG (downsampled to 2400 px) in the extension.
iPhone photos are HEIC and Memory's document converter has no HEIC support, so
shipping the original would be refused `415 unsupported_media_type`.

### Operator prerequisite — App Group

The extension is a separate process with its own container. The only thing it
shares with the app is the App Group **`group.com.emergent.memory`**, which
carries the active connection (`alfred.share.apiBaseURL`, `…apiKey`,
`…projectID`, `…projectName`) and the capture queue
(`<container>/ShareQueue/`). Both targets declare the entitlement in
`VoiceAgent/VoiceAgent.entitlements` and `MemoryShare/MemoryShare.entitlements`.

Before a **signed** build (device or TestFlight), enable **App Groups** with that
identifier on **both** App IDs — `com.emergent.memory` and
`com.emergent.memory.share` — in the Apple developer portal. Provisioning
profiles regenerate automatically, but an App Group cannot be created by a build:
without it the app's `containerURL(forSecurityApplicationGroupIdentifier:)` is
nil, sharing is disabled, and the app still runs normally. Simulator builds do
not enforce entitlements.


## Mac operator checklist (before first build)

Do these once in Xcode (or by editing `VoiceAgent.xcconfig`):

1. **Signing team** — set `DEVELOPMENT_TEAM` in
   `VoiceAgent/VoiceAgent.xcconfig` to your Apple Developer Team ID
   (currently an empty placeholder; simulator builds work without it).
2. **Bundle id** — optional: replace `com.emergent.memory` if your account needs a
   unique id (same file).
3. **`BroadcastExtension` target removed** (done). The app is audio-only, so the
   screen-share surface was unreachable; the target, its sources/entitlements,
   the `Embed Foundation Extensions` copy phase, the ReplayKit framework link
   and the `BroadcastExtension` scheme were removed from the Xcode project.
   Nothing to do here.
4. **Scheme/product name** — the shared scheme `VoiceAgent.xcscheme` was
   already updated to `Memory.app` (matching `PRODUCT_NAME = Memory`). If Xcode
   ever reports a stale buildable name, delete the derived scheme and let Xcode
   regenerate it.
5. **Build & run** — open `VoiceAgent.xcodeproj`, select the `VoiceAgent`
   scheme, and run on a physical iPhone (voice needs a real mic + Tailscale on
   the device; see below).

Before talking to Memory, set the `emt_` device credential in the app (settings
screen or `MemoryConfig`), and confirm the token endpoint is reachable from the
device.

## Build on your own Mac

This Linux server has no Xcode, so iOS builds run on a Mac. The remote build
scripts in `apps/web-ui/tools/` target it via one shared config — nothing is
hardcoded, so a fork points them at its own machine without editing tracked
files. Full reference: `apps/web-ui/tools/README.md`.

Set these in the gitignored `apps/connector.mac/.env` (or export them); see
`apps/connector.mac/.env.example`:

| Variable | Meaning |
|---|---|
| `MEMORY_MAC_HOST` | SSH host of your Mac (`ssh` alias or `user@host`). |
| `MEMORY_MAC_PATH` | Project dir on the Mac, e.g. `~/code/emergent.memory`. |
| `MEMORY_MAC_IOS_SUBDIR` | iOS subtree under `MEMORY_MAC_PATH` (default `client/ios`). |

Expected Mac layout — `apps/ios/` is rsync'd into
`<MEMORY_MAC_PATH>/client/ios` (the macOS connector goes to
`<MEMORY_MAC_PATH>/client/macos`); the sync's scoped `--delete` touches only
that subtree:

```
<MEMORY_MAC_PATH>/client/ios/     # this app
<MEMORY_MAC_PATH>/client/macos/   # connector (apps/connector.mac)
```

Then:

```sh
cd apps/web-ui
apps/connector.mac/Scripts/mac-doctor.sh --check       # verify ssh, checkout, Xcode, simulator, signing
tools/ios-build-mac.sh            # rsync + simulator build
tools/ios-build-mac.sh --device   # signed device build (needs DEVELOPMENT_TEAM)
```

Requirements: Xcode with a developer dir selected (`sudo xcode-select -s
/Applications/Xcode.app`) and an iOS Simulator runtime installed. This repo's
Mac is on **Xcode 27.0**.

**Signing:** simulator builds need no team. Device/TestFlight builds read
`DEVELOPMENT_TEAM` (env or CI secret), defaulting to this repo's team
`74LC88G9SC`; release paths render a resolved `ExportOptions.plist` from it, so
forks set the secret instead of editing tracked files.

**Fail-fast:** if `MEMORY_MAC_HOST` / `MEMORY_MAC_PATH` are unset, the scripts
exit non-zero with an actionable message — there is no built-in default target.

### The chat dev loop

Chat behaviour depends on *when* a socket dies, which a real deployment cannot
be told to do. `tools/chatsim.py` is a stand-in for the gateway's chat surface
(`POST /api/chat`, the conversation events stream, and the endpoints the app
boots with) whose failure behaviour is a value you can set:

```sh
cd apps/web-ui

# Build, install, launch, and stream the app's chat log. Starts chatsim on the
# Mac if it is not already running the file you just synced.
tools/ios-debug-mac.sh sim                         # healthy
tools/ios-debug-mac.sh sim --scenario drop-after-3 # three tokens, then a close
tools/ios-debug-mac.sh sim --scenario sleep-45     # 45 s of silence, then a reset
tools/ios-debug-mac.sh sim --list-scenarios        # what else there is
tools/ios-debug-mac.sh sim --base https://… --token emt_…  # a real instance instead

# The same scenarios as assertions, over a real socket, in the test host.
tools/ios-debug-mac.sh test VoiceAgentTests/ChatSimIntegrationTests --chatsim

# And as assertions on the rendered UI: XCUITest drives the real composer
# against the same chatsim (uninstalls the app first, like `sim`).
tools/ios-debug-mac.sh test --uitests
```

`sim` seeds the connection through the app's legacy single-connection path, so
it needs no build flag: `simctl launch` passes `-alfred.apiBaseURL` and
`-alfred.apiKey`, and `MemoryProjectStore` synthesizes the connection on first
launch. It uninstalls first for that reason — the migration persists, so
reinstalling over a stored project list would ignore the new base. The
`VoiceAgentUITests` target uses the same launch arguments (and skips unless
`CHATSIM_BASE` is set), driving the UI through stable `accessibilityIdentifier`s
rather than localized labels.

Scenarios live in `python3 apps/ios/tools/chatsim.py --list`; each one is JSON,
and `POST /__scenario` swaps it without restarting the server or rebuilding the
app (~2 s), which is what makes tuning a drop cheap. `tools/ios-debug-mac.sh
timeline` prints what the server actually sent, frame by frame, next to the
app's own `chat` log category.

The server refuses a scenario it cannot apply (an unknown mode, a body that is
not an object) rather than falling back to `healthy`, and `sim` restarts a
chatsim process that is not running the script on disk: both failures would
otherwise look like app bugs.

### TestFlight releases

Pushing a `vX.Y.Z` tag runs `.github/workflows/ios-release.yml` (archive →
export IPA → upload to TestFlight). The build is skipped when `apps/ios/**` is
unchanged since the last **successful upload**, tracked by an
`ios-release-uploaded/vX.Y.Z` tag that the build job pushes on success. Before
any marker exists it falls back to the previous `vX.Y.Z` app tag. This replaced
the old nearest-tag diff, which was confused by the parallel
`apps/server/pkg/sdk/vX.Y.Z` tags and could permanently "consume" a change behind
a skipped tag (#1612).

Re-run a release, bypassing the skip check, by dispatching on the **tag ref** so
the marketing version resolves from the tag name (a branch dispatch requires the
`version` input and fails fast without it):

```sh
gh workflow run ios-release.yml --ref vX.Y.Z -f force=true
```

Back-fill versions whose build job was skipped. For #1612 that is `0.84.0` and
`0.85.0` (`0.86.0` was already force-dispatched):

```sh
gh workflow run ios-release.yml --ref v0.84.0 -f force=true
gh workflow run ios-release.yml --ref v0.85.0 -f force=true
```

The build number is the dispatch time (`date +%s`), so each run uploads a
distinct build. App Store Connect may still reject a marketing version that is
older than one already uploaded — check there rather than assuming success.

## Notes & trade-offs

- **Transport**: defaults to `ws://localhost:7880` for the simulator or a
  same-host gateway; set the real host in the app's Settings (or via QR setup)
  for a physical device or a remote/Tailscale deployment. The `Info.plist`
  carries `NSAppTransportSecurity → NSAllowsLocalNetworking` (the narrow
  exception; no `NSAllowsArbitraryLoads`) and `NSLocalNetworkUsageDescription`.
  UDP 50000–60000 must be reachable (WebRTC); prefer Wi-Fi.
- **Microphone permission**: exactly one authoritative string —
  `NSMicrophoneUsageDescription` in `VoiceAgent/Info.plist` (the upstream
  `INFOPLIST_KEY_NSMicrophoneUsageDescription` build setting was removed from
  `project.pbxproj` to avoid a conflict). Denials surface via the SDK as a
  "mic permission" failure with retry.
- **Transcription scanning** consumes the SDK `Session`'s transcription message
  history (`lk.transcription` is registered by `Session` itself, which forbids a
  second handler on the same topic).
- **dSYM warning** on archive (LiveKitWebRTC ships without dSYMs) is expected
  and does not block submission.
- **No RPC methods, no room metadata**: Memory's protocol is text-streams only;
  nothing here calls RPC or reads room attributes.
