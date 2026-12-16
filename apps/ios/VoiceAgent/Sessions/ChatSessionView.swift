import Combine
import Foundation
import LiveKit
import LiveKitComponents
import SwiftUI

/// One chat: the recorded conversation and the live turn stitched into a single
/// transcript, with a Text | Voice switch.
///
/// Text is the gateway's HTTP chat stream (`POST /api/chat`, SSE) — no room, no
/// token, no worker — so it works on a deployment with no LiveKit stack and on a
/// project with voice disabled. Voice mints a token and joins the room for the
/// same conversation; switching back leaves the room and keeps the transcript.
///
/// History comes from `GET /api/session` (``ChatSessionHistoryLoader`` into
/// ``ChatSessionTranscriptStore``), live text turns from ``HTTPChatTransport``,
/// live voice turns from the room (`session.messages` plus
/// ``ChatActivityStore``). All share the same bubbles.
///
/// Both modes can be interrupted. Voice interrupts the room
/// (`lk.chat.interrupt`); text cancels the run through ``HTTPChatTransport``'s
/// `POST /api/chat/runs/{runId}/cancel`, because the gateway runs the agent
/// detached and closing the stream alone would leave it going.
struct ChatSessionView: View {
    let route: ChatRoute

    @Environment(ActiveSessionStore.self) var activeSession
    @EnvironmentObject var controller: MemorySessionController
    @EnvironmentObject private var session: Session
    @EnvironmentObject private var localMedia: LocalMediaModel
    @EnvironmentObject var projectStore: MemoryProjectStore
    @Environment(ChatActivityStore.self) var activity
    /// The ordered chat timeline: history and the live turn in one list.
    @Environment(ChatTimelineStore.self) var timeline
    @Environment(\.voiceEnabled) private var voiceEnabled
    @Environment(\.scenePhase) private var scenePhase
    @Environment(\.dismiss) private var dismiss

    @State var transcript = ChatSessionTranscriptStore()
    /// Text turns: the HTTP transport the web chat uses (no LiveKit at all).
    @State var transport = HTTPChatTransport()
    /// The conversation events subscription: what makes an already-running run
    /// visible, stoppable and current when this chat is opened or foregrounded.
    @State var liveRun = ConversationEventsModel()
    /// The synthetic anchor id of the activity turn opened for an attached run.
    @State var attachedTurnID: String?
    /// Debounce state for the recorded-history reload driven by refresh frames.
    @State var historyReloadInFlight = false
    @State var historyReloadPending = false
    /// Messages staged while a turn is running, released when it ends.
    @State var queue = ChatQueueStore()
    /// The agent's plan for this conversation, shown above the composer (#440).
    @State var plan = ChatPlanStore()
    /// The turn-end hook's target. The transport holds the hook, and the hook
    /// only holds this pump weakly, so the view's state is what keeps it alive
    /// after `start()` returns — a local there would be released immediately.
    @State var queuePump: ChatQueuePump?
    /// Recorded-history fetches for this chat. It owns "already loaded" so a
    /// cancelled request cannot mark a conversation as loaded and leave its
    /// failure banner with no retry.
    @State var history = ChatSessionHistoryLoader()
    // `internal` (not `private`) because `restoreFailedDraft(_:)` in the
    // +Decisions extension writes both when a failed turn restores its draft.
    @State var messageText = ""
    @FocusState var keyboardFocus: Bool

    var body: some View {
        VStack(spacing: 0) {
            header
            room
            bottomBar
        }
        .background(.bg1)
        // The ScreenHeaderView chevron is the only back affordance; hide the system
        // bar so a pushed chat cannot show two.
        #if os(iOS)
            .toolbar(.hidden, for: .navigationBar)
            .navigationBarBackButtonHidden(true)
        #endif
            .task(id: ObjectIdentifier(controller)) { await start() }
            .onChange(of: voiceEnabled) { _, enabled in
                // Voice was turned off for the project while a call was open:
                // fall back to text instead of leaving a dead call surface.
                if !enabled, activeSession.mode == .voice {
                    setMode(.text)
                }
            }
            .modifier(ChatRunLifecycleModifier(mode: activeSession.mode, onStart: startConversationEventsIfNeeded, onStop: stopConversationEvents))
            .onChange(of: transport.interruptedTurn) { _, turn in
                guard turn != nil else { return }
                Task { await recoverInterruptedTurn() }
            }
            .onChange(of: transport.unansweredTurn) { _, turn in
                guard turn != nil else { return }
                Task { await recoverUnansweredTurn() }
            }
            .onChange(of: transport.failedTurn) { _, turn in
                restoreFailedDraft(turn)
            }
            .onReceive(session.objectWillChange) { _ in
                // Only the voice room feeds the transcript from LiveKit; a text
                // session has no room and must keep its HTTP live turns.
                guard activeSession.mode == .voice else { return }
                // `objectWillChange` fires before the value is stored; defer a
                // tick so the fresh message list is read.
                Task { @MainActor in
                    await Task.yield()
                    transcript.syncLive(messages: session.messages)
                }
            }
    }

    // MARK: - Header

    private var header: some View {
        ScreenHeaderView(
            title: headerTitle,
            subtitle: headerSubtitle,
            subtitleFont: headerRunStatus == nil && route.conversationID != nil ? MemoryFont.metaMono : MemoryFont.meta,
            subtitleIdentifier: ChatAccessibility.runStatus,
            // No mode picker when the project has voice disabled: there is no
            // call to switch to, and text must not look conditional.
            trailing: voiceEnabled ? AnyView(modePicker) : nil
        ) {
            dismiss()
        }
    }

    private var headerTitle: Text {
        if let title = route.title, !title.isEmpty {
            return Text(title)
        }
        return Text(route.agentName)
    }

    /// The header's subtitle slot: the run status while there is one, otherwise
    /// the conversation id (or "New chat").
    private var headerSubtitle: Text? {
        if let status = headerRunStatus {
            return status.label
        }
        if let conversationID = openConversationID {
            return Text(conversationID)
        }
        return Text("chats.new")
    }

    /// Text / Voice switch. Voice joins the conversation's room; text leaves it.
    /// The conversation itself never changes.
    private var modePicker: some View {
        Picker("chat.mode.title", selection: modeBinding) {
            Text("chat.mode.text").tag(ChatMode.text)
            Text("chat.mode.voice").tag(ChatMode.voice)
        }
        .pickerStyle(.segmented)
        .frame(width: 40 * .grid)
        .accessibilityLabel("chat.mode.title")
    }

    private var modeBinding: Binding<ChatMode> {
        Binding(
            get: { activeSession.mode },
            set: { setMode($0) }
        )
    }
}

extension ChatSessionView {
    private func setMode(_ mode: ChatMode) {
        guard activeSession.mode != mode else { return }
        activeSession.mode = mode
        Task {
            switch mode {
            case .voice:
                // Voice is the only mode that needs a room: mint a token and
                // join the conversation's room now.
                stopConversationEvents()
                await connectVoiceIfNeeded()
                await applyCaptureForMode()
            case .text:
                // Leaving voice releases the room; the conversation (and its
                // transcript) stays open for text. The room was the live source
                // while in voice, so bring this chat's own HTTP turns back and
                // pick up whatever the call persisted.
                await endVoiceSession()
                // Reload first: `syncLive` is what drops live entries the
                // recorded transcript already holds, so syncing before the load
                // would re-render every HTTP turn twice.
                await loadHistoryIfNeeded(force: true)
                transport.refreshLiveTranscript(transcript)
                startConversationEventsIfNeeded()
            }
        }
    }

    /// Connects the voice session for the open conversation if it is not
    /// already running.
    ///
    /// A text-first chat created its conversation over HTTP, but the controller's
    /// token request predates that id. Point the session at it and let the app
    /// root rebuild the controller (`install()` reacts to `launchKey`), so voice
    /// joins the conversation the user was chatting in; this view's `.task`
    /// re-runs and ``adoptRoute()`` starts the room.
    private func connectVoiceIfNeeded() async {
        guard controller.phase == .idle else { return }
        if let learned = transport.conversationID, learned != activeSession.launchConversationID {
            activeSession.open(agentName: route.agentName, conversationID: learned)
            // `open` resets to text; this chat is switching to voice.
            activeSession.mode = .voice
            return
        }
        await controller.start()
    }

    /// Ends the room (if any) without touching the conversation or its
    /// transcript.
    private func endVoiceSession() async {
        guard controller.phase != .idle else { return }
        await controller.endSession()
    }

    /// Capture follows the mode, including after a fresh connect: text sessions
    /// must never broadcast room audio, voice sessions must be audible.
    private func applyCaptureForMode() async {
        guard session.isConnected else { return }
        // Microphone follows the mode: voice must be audible, text must never
        // broadcast room audio.
        let wantsMicrophone = activeSession.mode == .voice
        if localMedia.isMicrophoneEnabled != wantsMicrophone {
            await localMedia.toggleMicrophone()
        }
    }

    // MARK: - Room

    private var room: some View {
        ZStack {
            if activeSession.mode == .voice {
                voiceRoom
            } else {
                ChatTranscriptView(
                    timeline: timeline,
                    agentName: route.agentName,
                    showsSuggestions: route.conversationID == nil,
                    onSuggestion: { prompt in
                        messageText = prompt
                        keyboardFocus = true
                    },
                    onHistoryRetry: retryHistory,
                    onHistoryApproval: decideHistoryApproval,
                    onLiveApproval: decideApproval,
                    onQuestion: answerQuestion,
                    onHistoryQuestion: answerHistoryQuestion,
                    onSurfaceAction: submitSurfaceAction
                )
            }
            if activeSession.mode == .voice, case let .failed(failure) = controller.phase {
                FailureBannerView(failure: failure) {
                    Task { await controller.retry() }
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .background(.bg1)
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
    }

    // MARK: - Bottom bar

    private var bottomBar: some View {
        VStack(spacing: 0) {
            // The plan and live subagent runs stay visible across both modes.
            PlanCardView(store: plan, conversationID: openConversationID)
            SubagentTrackView()
            // Hang-up belongs to a call: a text session has no room to leave.
            if activeSession.mode == .voice, session.isConnected {
                ChatSessionControls(mode: activeSession.mode, onHangUp: hangUp)
            }
            if activeSession.mode == .text {
                if transport.showsCancelledNotice {
                    Text("chat.run.cancelled")
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fg2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 4 * .grid)
                        .padding(.bottom, 1 * .grid)
                }
                if let failed = transport.failedTurn {
                    FailureBannerView(failed: failed, onRetry: retryFailedTurn)
                        .padding(.horizontal, 4 * .grid)
                        .padding(.bottom, 1 * .grid)
                } else if let error = transport.errorMessage {
                    Text(error)
                        .font(MemoryFont.meta)
                        .foregroundStyle(.fgSerious)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 4 * .grid)
                        .padding(.bottom, 1 * .grid)
                        .accessibilityIdentifier(ChatAccessibility.interruptedBanner)
                }
                if !queue.items.isEmpty {
                    QueuedMessageView(
                        items: queue.items,
                        isRunning: transport.isStreaming || transport.isRunning,
                        onEdit: editQueuedText,
                        onSendNext: sendNextQueued,
                        onRemove: removeQueued
                    )
                }
                ComposerView(
                    keyboardFocus: $keyboardFocus,
                    text: $messageText,
                    onSend: { text in
                        _ = sendText(text)
                    },
                    onEnqueue: enqueueText,
                    // A text turn can be cancelled: the `meta` frame or a
                    // refresh gives the run id and the transport cancels it.
                    // While a run is in flight (own or attached), Return and
                    // Send stage the next message instead of dropping it.
                    mode: isTextRunActive ? .working : .idle,
                    onStop: stopTextTurn
                )
            }
        }
        .animation(.default, value: activeSession.mode)
        .animation(.default, value: session.isConnected)
    }

    // MARK: - Lifecycle

    /// Runs when the view appears (or its controller is replaced): adopt the
    /// route, fetch recorded history once, and connect only if the session is in
    /// voice mode. Text needs no connection.
    private func start() async {
        // Every live frame the HTTP turn produces also lands in the ordered
        // timeline, so a streamed turn and its reload have one shape.
        transport.timeline = timeline
        transport.onConversationLearned = { conversationID in
            activeSession.learnConversationID(conversationID)
            queue.learnConversationID(conversationID)
            // A new chat learns its id from the `meta` frame mid-turn: this is
            // where its events subscription can finally start.
            startConversationEventsIfNeeded()
        }
        // A turn ending on its own releases the queue parked behind it. A stop
        // does not: the user ended that turn on purpose.
        attachQueuePump()
        switch adoptRoute() {
        case .unchanged:
            scopeQueue()
            await loadHistoryIfNeeded()
            maybeReleaseQueueOnReopen()
        case .restartInPlace:
            await endVoiceSession()
            resetTranscript()
            scopeQueue()
            await loadHistoryIfNeeded()
            maybeReleaseQueueOnReopen()
        case .rebuiltController:
            // Adopting the route changed `launchKey`, so the app root is
            // replacing the controller and this `.task` is about to be
            // cancelled and re-run against it. Loading here would only start a
            // request that cancellation kills; the re-run (which takes
            // `.unchanged`) is what fetches.
            return
        }
        if activeSession.mode == .voice {
            await connectVoiceIfNeeded()
        }
        await applyCaptureForMode()
        // A chat opened/foregrounded while its run is still going attaches here;
        // the immediate refresh frame carries the run facts.
        startConversationEventsIfNeeded()
    }

    /// Loads the recorded transcript. A brand-new chat has no id until its
    /// first turn, so the conversation the session is pointed at (or the one
    /// the HTTP transport learned) is used when the route carries none. `force`
    /// reloads even when this id is already loaded — the call in between may
    /// have appended records.
    private func loadHistoryIfNeeded(force: Bool = false) async {
        guard
            let conversationID = route.conversationID
            ?? transport.conversationID
            ?? activeSession.launchConversationID
            ?? activeSession.liveConversationID
        else { return }
        await history.load(conversationID: conversationID, force: force, into: transcript, timeline: timeline)
    }

    private func retryHistory() {
        Task { await loadHistoryIfNeeded(force: true) }
    }

    private func hangUp() async {
        await controller.endSession()
        dismiss()
    }
}
