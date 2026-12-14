/* Memory web UI — chat page client.
   Streaming (fetch + ReadableStream over /api/chat SSE), session persistence
   (?s= URL param, the open session threaded back into turns), and the resumable
   session rail (past conversations and recorded runs). Every transcript is read
   from GET /api/sessions/{id}/history, whose payload declares whether the id is
   a resumable conversation or a read-only run.

   The shell re-renders #chat-root on HTMX sidebar swaps, so init() is
   re-runnable: it binds to the fresh DOM and aborts any in-flight stream. */
(function () {
  "use strict";

  /* Scoped-path helper for JS-built URLs. app.js defines window.MemoryScope on
     the shell; fall back to the raw path when this script is loaded standalone
     (the hermetic js-dom specs) or app.js is absent, so a missing global never
     throws a ReferenceError. */
  function scopedPath(p) {
    return window.MemoryScope && typeof window.MemoryScope.path === "function"
      ? window.MemoryScope.path(p)
      : p;
  }

  /* Report an error to Sentry when the browser SDK is active (gated on
     window.Sentry, present only when the loader was injected because a
     Sentry DSN is configured). No-op otherwise. */
  function captureError(err) {
    if (window.Sentry && err) window.Sentry.captureException(err);
  }

  /* Report an unexpected failure, but stay quiet for expected transient
     memory outages (brief restart / 502-504): those still surface as an error
     toast and a local console.warn, just not as Sentry events. The
     classification lives in the shared MemoryChatHost helper (chat-host.js is
     loaded globally in ui.templ alongside this file). */
  function reportError(err, context) {
    var transient = false;
    var host = window.MemoryChatHost;
    if (host && typeof host.isTransientError === "function") {
      transient = !!host.isTransientError(err);
    }
    if (transient) {
      console.warn("chat: " + context + " (transient, not reported):", err);
      return;
    }
    captureError(err || new Error(context || "unknown error"));
  }

  var root = null, log = null, messages = null, empty = null;
  var input = null, sendBtn = null, stopBtn = null, agentSelect = null, modelSelect = null, thinkingSelect = null;
  var originFilterSelect = null;
  var includeArchivedEl = null;
  var filterAgent = "";   // session rail agent filter ("" = all agents); set by the agent menu
  var filterOrigin = "";  // session rail origin filter ("" = all types)
  var filterIncludeArchived = false; // rail "Include archived" filter (server-side query)
  var deleteSessionId = "";          // session pending the delete confirmation
  var selectionMode = false;         // bulk-selection mode (#1385): row checkboxes + footer bar
  var selectedSessions = {};         // session id -> true, the checked set while selecting
  var bulkBusy = false;              // a bulk archive is in flight (footer button disabled)
  var archivePendingIds = {};        // session id -> true, optimistic archive in flight (#1419 review)
  var expandedSubchats = {};         // group root id -> true, sub-chat rows expanded
  var aborter = null;
  var eventSource = null;   // SSE live-update channel for the active conversation/run
  var eventSourceId = "";   // scope key the current eventSource is subscribed to ("conv:<id>" / "run:<id>")
  var streaming = false;    // turn-busy flag: composer stop, queue-on-send, rail "Running"
  var liveTurn = false;     // THIS page is DOM-owning a live /api/chat stream (raised in openAssistantBubble, cleared at turn teardown)
  var subagentTrack = null; // composer-track pill for live + rebuilt subagents
  var bubble = null;        // current streaming assistant bubble
  var bubbleHTML = "";      // accumulated assistant rendered HTML (snapshot)
  var bubbleText = "";      // accumulated raw token deltas (pre-snapshot)
  // One session scope (unify-web-session-scope). activeSessionId names the
  // record in the pane ("" = a fresh chat with nothing open); activeSessionKind
  // is the kind the history payload declared, never inferred from the URL —
  // "conversation" is resumable, "run" is a read-only record. The server owns
  // can_compose, so a future session kind needs no client change.
  var activeSessionId = "";
  var activeSessionKind = "";      // "conversation" | "run" | "" (nothing open)
  var activeSessionOrigin = "";    // the run's rail origin (scheduled/board/extraction/run)
  var activeSessionAgentID = "";   // the payload-named agent, for "Start a new chat"
  var activeSessionAgentName = ""; // …and the transcript's bubble attribution
  var canCompose = true;           // payload-declared; false withholds the composer
  var serverConvID = "";           // the conversation the server pre-rendered on first paint
  var openSeq = 0;                 // supersedes a slower open when the reader switches again
  var chatStartedAt = "";          // active session's start instant ("" = no session-start line)
  var transcriptRefreshPending = false; // one history re-render at a time
  var replayFrames = [];    // active run's open thinking + running-tool frames (live_replay)
  var transcriptReady = false; // persisted history rendered at least once for this scope

  // chatDebugEnabled's URL half, captured ONCE at script init. updateUrl()
  // normalizes the /chat URL (rewritten to /chat or /chat?c=<id>) when a
  // conversation/run is resumed, which would strip `?debug` before the
  // transcript rendered — so the advertised URL switch silently did nothing
  // (#1416). Snapshot it here, before any resume can rewrite the URL. The
  // window.MemoryChatDebug switch stays read live (a console/test harness sets
  // it after load), so it is deliberately NOT captured.
  var debugParam = (function () {
    try {
      var params = new URLSearchParams(window.location.search || "");
      if (params.has("debug")) {
        var v = params.get("debug");
        return v === "" || v === "1" || v === "true";
      }
    } catch (e) {
      /* URLSearchParams unavailable — treat as debug off. */
    }
    return false;
  })();

  // canonicalParam is an object-chat deep link's canonical id: it lets the first
  // auto-sent turn resolve memory's get-or-create conversation (?prompt= asks for
  // a turn, `canonical` says which standing conversation it belongs to). Captured
  // once at init like debugParam, because updateUrl() rewrites the /chat URL to
  // just `?c=<id>` as soon as the server adopts the conversation — after that the
  // id is redundant, so it is cleared with the conversation's arrival.
  var canonicalParam = (function () {
    try {
      return new URLSearchParams(window.location.search || "").get("canonical") || "";
    } catch (e) {
      return "";
    }
  })();

  // --- agentic run-control state ---
  var liveRunId = "";       // active run id (refresh payload runId / newest run lifecycle item)
  var liveRunStatus = "";   // active run status (submitted/working/input-required/failed/…)
  var liveBucket = "";      // derived run bucket from the refresh payload
  var railFingerprint = ""; // last refresh-derived rail state — avoids redundant rail fetches
  var lastTimelineRun = { status: "", ended: false }; // newest run in the rendered transcript
  var queueStore = {};      // session (or tenancy-scoped new-chat) key -> {items:[{id,text}], armed:bool}
  var mounts = {};          // created mount points: queue, todos, status

  // Session rail width: single source of truth is the shared resize grip
  // (chat-host.js), applied as an inline style.width on #chat-rail (beats the
  // md:w-72 default). Dragging the right-edge grip overrides it; the value
  // survives reloads.
  var rail = null, railResizeHandle = null;
  var railGrip = MemoryChatHost.createResizeGrip({
    handle: null, // assigned in init() once #chat-rail-resize is resolved
    el: rail,
    storageKey: "memory.chat.rail.width.v1",
    defaultWidth: 288, // 18rem — matches the rail's md:w-72 default
    minWidth: 200,     // narrowest the session list can go
    maxWidthFn: function () { return Math.min(window.innerWidth - 48, 560); },
    direction: 1,
    apply: function (w) {
      if (!rail) return;
      if (window.innerWidth >= 768) rail.style.width = w + "px";
      else rail.style.width = "";
    },
  });

  // Composer helpers (scrollToBottom / hideEmpty / setStreaming) come from the
  // shared MemoryChatHost module, bound to this page's live elements. The
  // getters return the current DOM node/state, so they survive the shell
  // re-rendering #chat-root on HTMX swaps.
  var composer = MemoryChatHost.createComposer({
    getLog: function () { return log; },
    getEmpty: function () { return empty; },
    getSendBtn: function () { return sendBtn; },
    getStopBtn: function () { return stopBtn; },
    getStreaming: function () { return streaming; },
    setStreaming: function (v) { streaming = v; },
  });
  var scrollToBottom = composer.scrollToBottom;
  var hideEmpty = composer.hideEmpty;
  var baseSetStreaming = composer.setStreaming;
  // A record renders no composer, and the composer's right slot is where the
  // stop control normally lives — so the record bar carries its own stop
  // control and every streaming transition keeps it in sync. Without it an
  // in-flight run could not be cancelled from the workspace.
  var setStreaming = function (on) {
    baseSetStreaming(on);
    syncRecordStop();
  };

  // Shared badge/thinking renderers (chat-components.js) take a context object
  // instead of reaching into this IIFE. The getter keeps the live #chat-messages
  // element; hideEmpty/scrollToBottom come from the composer above.
  var badgeCtx = {
    get messages() { return messages; },
    hideEmpty: hideEmpty,
    scrollToBottom: scrollToBottom,
  };

  // activityBoundary ends the current Thinking block on any non-thinking
  // activity, and closes a tool group for everything except a tool call (which
  // belongs in the group it is joining).
  function activityBoundary(type) {
    // A thinking frame opens/appends its own block; it only ends the tool group.
    if (type !== "thinking" && typeof thinking !== "undefined" && thinking && thinking.break) {
      thinking.break();
    }
    if (type !== "tool" && type !== "mcp_tool" && stream && stream.breakToolGroup) stream.breakToolGroup();
  }

  // SSE dispatcher from the shared MemoryChatHost module. The meta frame is
  // page-local (rail refresh + URL), and the thinking frame is chat-only
  // (onThinking). railHas / updateUrl / refreshSessionRail are hoisted function
  // declarations. handleThinkingEvent is bound later (`var thinking.handle`), so
  // onThinking forwards through a closure — capturing the var directly here
  // would pin its hoisted `undefined` and silently drop every live frame.
  var handleEvent = MemoryChatHost.makeHandleEvent({
    getStreaming: function () { return streaming; },
    setBubbleHTML: function (v) { bubbleHTML = v; },
    updateBubbleText: function () { updateBubbleText(); },
    scrollToBottom: scrollToBottom,
    handleToolEvent: function (evt) { handleToolEvent(evt); },
    // Pending questions/approvals always render inline in the transcript as an
    // agent bubble (renderQuestion/renderApproval, shared with the side panel).
    renderQuestion: function (evt) {
      renderQuestion(evt);
    },
    renderApproval: function (evt) {
      renderApproval(evt);
    },
    renderUI: function (evt) {
      stream.noteUISurface();
      MemoryChatComponents.renderA2UISurface(evt.surfaceId, evt.messages, badgeCtx);
    },
    // Grounded citations for the live turn (emitted before `done`): mount the
    // Sources block under the in-progress assistant bubble. The next transcript
    // refresh re-attaches the same block from the persisted history item.
    onCitations: function (list) {
      if (bubble) MemoryChatComponents.attachSources(bubble, list);
    },
    failStream: function (msg) { failStream(msg); },
    onToken: function (evt) { appendToken(evt.token); },
    onThinking: function (evt) { handleThinkingEvent(evt); },
    onSubagent: function (evt) { if (subagentTrack) subagentTrack.upsert(evt); },
    onActivity: function (type) { activityBoundary(type); },
    onMeta: function (evt) {
      // The agent-backed stream emits a second meta frame once the run exists,
      // carrying runId (#67). Prefer it for stop; the timeline/refresh path in
      // onNewestRun/handleRefreshPayload remains the fallback when a server
      // predates the frame or the run is direct-LLM.
      if (evt.runId) liveRunId = evt.runId;
      if (evt.conversationId) {
        // A brand-new conversation (id not yet in the rail) should appear
        // in the session list immediately — no full reload needed.
        var isNew = evt.conversationId !== activeSessionId && !railHas(evt.conversationId);
        var prevId = activeSessionId;
        activeSessionId = evt.conversationId;
        activeSessionKind = "conversation";
        activeSessionOrigin = "";
        // The turn's agent is the picker's selection; the payload names it on
        // the next open, so clear any run attribution carried over.
        activeSessionAgentID = agentSelect ? agentSelect.value : "";
        activeSessionAgentName = "";
        canCompose = true;
        hideSessionNotFound();
        applyComposing();
        // The deep link's canonical id has done its job: the conversation it
        // resolved is now this page's scope, and every later turn threads the
        // id instead.
        canonicalParam = "";
        // The first turn stamped the start line optimistically; only a
        // conversation adopted without one needs a fallback instant.
        if (!chatStartedAt) updateSessionStart(new Date().toISOString());
        applyComposerSelection();
        // A message parked on a brand-new (id-less) conversation moves with it
        // once the server assigns the id, so it is never stranded or delivered
        // to another conversation.
        var newKey = newChatQueueKey();
        if (!prevId && queueStore[newKey]) {
          queueStore[activeSessionId] = queueStore[newKey];
          delete queueStore[newKey];
          try { localStorage.removeItem("memory.chat.queue.v1." + newKey); } catch (e) {}
          persistQueue();
          renderQueue();
        }
        updateUrl();
        if (isNew) refreshSessionRail();
        // A brand-new conversation has an id now, so subscribe it to the
        // durable push channel (the one-shot turn stream ends when the run
        // pauses). openLiveStream dedupes an already-watched id, so a turn on
        // an existing conversation does not stack a second source.
        openSessionStream(evt.conversationId, "conversation");
      }
    },
  });

  // Shared streaming engine (chat-stream.js) context: the engine reads/writes
  // page state through these getters/setters so it survives re-binding, and
  // calls back into page-local functions (answerQuestion/postDecision/
  // handleEvent) that are intentionally different from the side panel's.
  var streamCtx = {
    get messages() { return messages; },
    get log()      { return log; },
    get empty()    { return empty; },
    get input()    { return input; },
    get streaming()  { return streaming; },  set streaming(v)  { streaming = v; },
    get aborter()    { return aborter; },    set aborter(v)    { aborter = v; },
    get bubble()     { return bubble; },     set bubble(v)     { bubble = v; },
    get bubbleHTML() { return bubbleHTML; }, set bubbleHTML(v) { bubbleHTML = v; },
    get bubbleText() { return bubbleText; }, set bubbleText(v) { bubbleText = v; },
    // A turn belongs to a conversation only: a run (or a fresh chat) has no
    // /api/chat conversation to thread.
    get conversationId() { return conversationScopeId(); },
    currentAgent: currentAgent,
    // Per-turn composer overrides (model / thinking). Share pages omit this
    // hook and keep the shared default payload.
    streamPayload: function (agent, text, surfaceAction) {
      var p = { agentDefinitionId: agent, message: text };
      var scope = conversationScopeId();
      if (scope) p.conversationId = scope;
      // Only a first turn on a get-or-create (object-chat) conversation needs
      // the canonical id: it is what makes memory resolve the conversation that
      // was seeded for this object instead of starting another one. Cleared once
      // the conversation is adopted (see onMeta).
      else if (canonicalParam) p.canonicalId = canonicalParam;
      if (surfaceAction) p.surfaceAction = surfaceAction;
      if (modelSelect) {
        var m = modelSelect.value || "";
        if (m) p.model = m;
        saveComposer("model", m);
      }
      if (thinkingSelect) {
        var t = thinkingSelect.value || "";
        if (t) p.reasoningEffort = t;
        saveComposer("thinking", t);
      }
      return p;
    },
    setStreaming: setStreaming,
    scrollToBottom: scrollToBottom,
    hideEmpty: hideEmpty,
    // Raised by the engine from openAssistantBubble on EVERY live turn start
    // (send / answer / inline decision / inline approval): this page now owns the
    // turn's DOM, so history renders and refresh re-renders must stand down.
    // The side panel omits this hook and is unaffected.
    onLiveTurnStart: function () { liveTurn = true; },
    onStreamStart: function () {
      clearThinking();
      if (subagentTrack) subagentTrack.reset();
      // Repaint immediately so the active row shows "Running" on every turn —
      // not just turn 1 of a brand-new conversation (whose only repaint came
      // from the meta→isNew rail refresh). Idempotent; the end/failure paths
      // below clear it.
      applyRailBadges();
    },
    onStreamFinish: finishTurn,
    onStreamFail: function () {
      finalizeThinking();
      // The failure path never reaches finishTurn, so DOM ownership must be
      // released here too.
      liveTurn = false;
      // A failed turn must clear the optimistic "Running" badge: the failure
      // path never runs finishTurn, so re-pull the rail to show the server's
      // authoritative bucket (done/failed) instead of a stuck spinner.
      if (conversationScopeId()) refreshSessionRail();
    },
    answerQuestion: answerQuestion,
    postDecision: postDecision,
    badgeCtx: badgeCtx,
    // The turn's run id, once the page knows it (the refresh payload names it
    // before the turn settles). Keys the reader's open/closed choice on a tool
    // run so the history render that replaces the live DOM keeps it.
    currentRunId: function () { return liveRunId; },
    handleEvent: handleEvent,
  };

  var stream = MemoryChatStream.createEngine(streamCtx);
  var addUserMessage = stream.addUserMessage;
  var addAssistantMessage = stream.addAssistantMessage;
  // Page-local wrapper: opening the live streaming bubble takes over the turn,
  // so any mid-run "working" placeholder planted by a history render is torn
  // down first. Every page-side open (send / answer / decision / debug) routes
  // through here; the engine's internal approval-gate open is covered by the
  // clearHeaderStatus teardown that follows every decision.
  var openAssistantBubble = function () {
    removeWorkingPlaceholder();
    return stream.openAssistantBubble();
  };
  var updateBubbleText = stream.updateBubbleText;
  var appendToken = stream.appendToken;
  var toolChip = stream.toolChip;
  var setToolStatus = stream.setToolStatus;
  var handleToolEvent = stream.handleToolEvent;
  var renderQuestion = stream.renderQuestion;
  var renderApproval = stream.renderApproval;
  var renderHistoryQuestion = stream.renderHistoryQuestion;
  var streamChat = stream.streamChat;
  var finishStream = stream.finishStream;
  var failStream = stream.failStream;
  var autoGrow = stream.autoGrow;
  var escapeHTML = MemoryChatStream.escapeHTML;
  var normalizeStatus = MemoryChatStream.normalizeStatus;
  var hasFailureSignal = MemoryChatStream.hasFailureSignal;
  var firstError = MemoryChatStream.firstError;
  var summarizeOutput = MemoryChatStream.summarizeOutput;
  var classifyTool = MemoryChatStream.classifyTool;
  var relTime = MemoryChatStream.relTime;
  var isPauseNotice = MemoryChatStream.isPauseNotice;
  var isResumePrompt = MemoryChatStream.isResumePrompt;
  var isThinkingMessage = MemoryChatStream.isThinkingMessage;
  var stripContextPreamble = MemoryChatStream.stripContextPreamble;
  var notify = MemoryChatStream.notify;

  // --- composer overrides: model + thinking (client-side persistence) ---
  // The Paseo-style prompt bar carries hidden inputs; its dropdowns are wired
  // here. Selection is stored per conversation in localStorage, with a
  // "default" slot that new conversations inherit. No server-side persistence.
  function composerKey(kind) {
    return "memory.chat." + kind + "." + (conversationScopeId() || "new");
  }
  function readComposer(kind) {
    try {
      return localStorage.getItem(composerKey(kind)) ||
        localStorage.getItem("memory.chat." + kind + ".default") || "";
    } catch (e) { return ""; }
  }
  function saveComposer(kind, value) {
    try {
      localStorage.setItem(composerKey(kind), value || "");
      localStorage.setItem("memory.chat." + kind + ".default", value || "");
    } catch (e) { /* storage unavailable */ }
  }
  function pickerRoot(kind) {
    return document.querySelector('[data-chat-picker="' + kind + '"]');
  }
  function pickerTrigger(root) {
    return root && (root.querySelector("[data-chat-picker-trigger]") || root.querySelector('[role="button"]'));
  }
  function pickerLabelEl(root) {
    return root && root.querySelector("[data-chat-picker-label]");
  }
  function pickerRows(root) {
    return root ? Array.prototype.slice.call(root.querySelectorAll("[data-chat-picker-menu] a[data-value]")) : [];
  }
  function markPickerSelection(root, value) {
    pickerRows(root).forEach(function (row) {
      var on = row.getAttribute("data-value") === value;
      row.classList.toggle("active", on);
      row.setAttribute("aria-selected", on ? "true" : "false");
      var check = row.querySelector(".chat-picker-check");
      if (on && !check) {
        check = document.createElement("span");
        check.className = "chat-picker-check iconify lucide--check size-4 text-primary";
        check.setAttribute("aria-hidden", "true");
        row.appendChild(check);
      } else if (!on && check) {
        check.parentNode.removeChild(check);
      }
    });
  }
  function setPickerDisplay(kind, value) {
    var root = pickerRoot(kind);
    if (!root) return;
    var label = "Auto";
    pickerRows(root).some(function (row) {
      if (row.getAttribute("data-value") === value) {
        var span = row.querySelector(".text-sm");
        label = span ? span.textContent.trim() : label;
        return true;
      }
      return false;
    });
    var labelEl = pickerLabelEl(root);
    if (labelEl) labelEl.textContent = label;
    var trigger = pickerTrigger(root);
    if (trigger) trigger.setAttribute("aria-label", "Select " + kind + " (" + label + ")");
    markPickerSelection(root, value);
  }
  function closePicker(kind) {
    var root = pickerRoot(kind);
    var trigger = pickerTrigger(root);
    if (!trigger) return;
    root.classList.remove("dropdown-open");
    trigger.setAttribute("aria-expanded", "false");
    trigger.blur();
    // Only surrender focus that the picker itself owns; an outside tap must
    // not blur whatever the user was typing into.
    if (root.contains(document.activeElement) && document.activeElement.blur) {
      document.activeElement.blur();
    }
  }
  // One document-level dismissal for the life of the module. Binding it inside
  // wirePicker added a new listener per chat.js init (htmx swaps re-run init),
  // and the old closures closed over a detached #chat-root — the second visit
  // then dismissed the live menu on pointerdown before the row click landed.
  document.addEventListener("pointerdown", function (event) {
    ["model", "thinking"].forEach(function (kind) {
      var root = pickerRoot(kind);
      if (root && root.classList.contains("dropdown-open") && !root.contains(event.target)) {
        closePicker(kind);
      }
    });
  });
  function wirePicker(kind, field) {
    var root = pickerRoot(kind);
    if (!root || !field) return;
    var trigger = pickerTrigger(root);
    if (trigger) {
      trigger.setAttribute("aria-expanded", "false");
      // iOS Safari does not focus a <button> on tap, and a focus-only dropdown
      // also closes before the row click lands. Drive an explicit open class so
      // touch and mouse get the same behaviour as :focus-within on desktop.
      trigger.addEventListener("click", function (event) {
        event.preventDefault();
        event.stopPropagation();
        if (root.classList.contains("dropdown-open")) {
          closePicker(kind);
          return;
        }
        root.classList.add("dropdown-open");
        trigger.setAttribute("aria-expanded", "true");
      });
      // Keyboard focus opens the menu through daisyUI's :focus-within; keep
      // aria-expanded in step with that path too.
      root.addEventListener("focusin", function () {
        trigger.setAttribute("aria-expanded", "true");
      });
      root.addEventListener("focusout", function (event) {
        if (root.contains(event.relatedTarget)) return;
        trigger.setAttribute("aria-expanded", root.classList.contains("dropdown-open") ? "true" : "false");
      });
    }
    function choose(row) {
      if (!row || !root.contains(row)) return;
      var value = row.getAttribute("data-value") || "";
      field.value = value;
      saveComposer(kind, value);
      setPickerDisplay(kind, value);
      closePicker(kind);
    }
    root.addEventListener("click", function (event) {
      var row = event.target.closest("a[data-value]");
      if (!row) return;
      event.preventDefault();
      choose(row);
    });
    root.addEventListener("keydown", function (event) {
      if (event.key === "Escape") {
        closePicker(kind);
        return;
      }
      if (event.key !== "Enter" && event.key !== " ") return;
      var row = event.target.closest("a[data-value]");
      if (!row) return;
      event.preventDefault();
      event.stopPropagation();
      choose(row);
    });
  }
  function providerIcon(provider) {
    if (provider === "anthropic") return "lucide--sparkles";
    if (provider === "openai") return "lucide--cpu";
    return "lucide--brain-circuit";
  }
  function tokenMeta(n) {
    if (!n || n < 1000) return "";
    if (n >= 1000000) return Math.round(n / 100000) / 10 + "M";
    return Math.round(n / 1000) + "k";
  }
  function buildModelMenu(list) {
    var root = pickerRoot("model");
    if (!root) return;
    var menu = root.querySelector("[data-chat-picker-menu]");
    if (!menu) return;
    menu.textContent = "";
    var autoLi = document.createElement("li");
    var autoRow = document.createElement("a");
    autoRow.setAttribute("data-value", "");
    autoRow.setAttribute("tabindex", "0");
    autoRow.setAttribute("role", "menuitem");
    var autoLabel = document.createElement("span");
    autoLabel.className = "block text-sm";
    autoLabel.textContent = "Auto (agent default)";
    autoRow.appendChild(autoLabel);
    autoLi.appendChild(autoRow);
    menu.appendChild(autoLi);
    var groups = {};
    var order = [];
    list.forEach(function (m) {
      if (!m || !m.provider || !m.modelName) return;
      var value = m.provider + "/" + m.modelName;
      var g = groups[m.provider];
      if (!g) { g = groups[m.provider] = []; order.push(m.provider); }
      for (var i = 0; i < g.length; i++) if (g[i].value === value) return;
      g.push({ value: value, label: m.displayName || m.modelName, meta: tokenMeta(m.maxInputTokens) });
    });
    order.sort().forEach(function (provider) {
      var title = document.createElement("li");
      title.className = "menu-title";
      title.textContent = provider;
      menu.appendChild(title);
      groups[provider].forEach(function (item) {
        var li = document.createElement("li");
        var a = document.createElement("a");
        a.setAttribute("data-value", item.value);
        a.setAttribute("tabindex", "0");
        a.setAttribute("role", "menuitem");
        var icon = document.createElement("span");
        icon.className = "iconify " + providerIcon(provider) + " size-4";
        icon.setAttribute("aria-hidden", "true");
        a.appendChild(icon);
        var body = document.createElement("span");
        body.className = "min-w-0 flex-1";
        var label = document.createElement("span");
        label.className = "block text-sm";
        label.textContent = item.label;
        body.appendChild(label);
        a.appendChild(body);
        if (item.meta) {
          var meta = document.createElement("span");
          meta.className = "ms-auto text-xs text-muted";
          meta.textContent = item.meta;
          a.appendChild(meta);
        }
        li.appendChild(a);
        menu.appendChild(li);
      });
    });
    root.__chatModelValues = groups;
  }
  function pickerHasValue(kind, value) {
    return pickerRows(pickerRoot(kind)).some(function (row) {
      return row.getAttribute("data-value") === value;
    });
  }
  function applyComposerSelection() {
    if (thinkingSelect) thinkingSelect.value = readComposer("thinking");
    if (thinkingSelect) setPickerDisplay("thinking", thinkingSelect.value);
    if (modelSelect) {
      var model = readComposer("model");
      // A stored model can disappear from the project catalog; fall back to
      // Auto rather than sending a value the picker cannot show.
      if (model && !pickerHasValue("model", model)) model = "";
      modelSelect.value = model;
      setPickerDisplay("model", model);
    }
  }
  function initComposerControls() {
    if (!modelSelect && !thinkingSelect) return;
    wirePicker("thinking", thinkingSelect);
    applyComposerSelection();
    if (modelSelect) {
      wirePicker("model", modelSelect);
      if (!modelSelect.dataset.modelsLoaded) {
        modelSelect.dataset.modelsLoaded = "1";
        fetch("/api/chat/models", { headers: { "Accept": "application/json" } })
          .then(function (res) { return res.ok ? res.json() : []; })
          .then(function (list) {
            if (!Array.isArray(list)) return;
            buildModelMenu(list);
            // Restore after the options exist (a bare input would drop the value).
            applyComposerSelection();
          })
          .catch(function () { /* leave Auto only */ });
      }
    }
  }

  function init() {
    root = document.getElementById("chat-root");
    if (!root || root.dataset.ready === "1") return;
    root.dataset.ready = "1";

    log = document.getElementById("chat-log");
    messages = document.getElementById("chat-messages");
    empty = document.getElementById("chat-empty");
    input = document.querySelector('#chat-form textarea[data-prompt-bar-input]') || document.getElementById("chat-input");
    sendBtn = document.getElementById("chat-send");
    stopBtn = document.getElementById("chat-stop");
    agentSelect = document.getElementById("chat-agent");
    modelSelect = document.querySelector('#chat-form input[name="model"]');
    thinkingSelect = document.querySelector('#chat-form input[name="thinking"]');
    originFilterSelect = document.getElementById("chat-origin-filter");
    includeArchivedEl = document.getElementById("chat-include-archived");

    // An A2UI card inside this transcript reports its click; the page turns it
    // into the conversation's next turn. Bound to the transcript, not document,
    // so the side panel's cards (same renderer, its own host) stay inert here.
    if (messages) {
      messages.addEventListener("a2ui:action", function (evt) {
        var detail = evt && evt.detail;
        if (!detail) return;
        dispatchSurfaceAction(detail.surfaceId, detail.action);
      });
    }

    subagentTrack = MemoryChatComponents.createSubagentTrack({
      mount: function () { return document.getElementById("chat-subagents"); },
      openRun: function (runId) { return scopedPath("/runs/" + encodeURIComponent(runId)); },
    });

    // Seed the sub-chat group model before any filter pass; the server-rendered
    // rail already has the initial collapsed/expanded classes.
    initSubchats();

    // Dedicated read-only run-transcript page: no composer, no session rail,
    // no agent picker. Render the run through the exact shared session path and
    // stop — all composer/rail/input wiring below is for the /chat page and
    // would no-op (or worse) on this shell. renderSessionTranscript is a hoisted
    // declaration, and currentAgentName() falls back to "Memory" when
    // #chat-agent is absent.
    if (root.dataset.run) {
      activeSessionId = root.dataset.run;
      activeSessionKind = "run";
      canCompose = false;
      // Subscribe to the run's live push channel too: this standalone page
      // freezes just like the in-workspace transcript otherwise. Same
      // teardown rules as the /chat surface (openLiveStream closes any other
      // scope before opening this one).
      openSessionStream(activeSessionId, "run");
      renderSessionTranscript(activeSessionId);
      return;
    }

    // session rail drag-to-resize: bind to the fresh #chat-rail-resize (the
    // shell re-renders #chat-root, so this re-runs on each swap). The rail is
    // independent of the composer, so wire it before the form guard below.
    rail = document.getElementById("chat-rail");
    railResizeHandle = document.getElementById("chat-rail-resize");
    railGrip.handle = railResizeHandle;
    if (railResizeHandle) {
      railResizeHandle.addEventListener("pointerdown", railGrip.onPointerDown);
    }
    railGrip.init();

    var form = document.getElementById("chat-form");
    if (!form || !input || !sendBtn) return;
    // The shared prompt bar gives its textarea no id or label; keep the stable
    // hooks the e2e helpers, legacy code and screen readers expect.
    if (!input.id) input.id = "chat-input";
    if (!input.getAttribute("data-testid")) input.setAttribute("data-testid", "chat-input");
    if (!input.getAttribute("aria-label")) input.setAttribute("aria-label", "Message");

    // The session the server pre-rendered, when the requested id resolved to a
    // conversation. Its start instant is already in the served page; an open by
    // id re-applies the payload's created_at.
    serverConvID = root.getAttribute("data-conv") || "";
    // The served page only pre-renders a conversation it resolved, so that id is
    // this scope from the first paint: a turn (a composer send, an A2UI card
    // action) threads it without waiting for the transcript fetch, and the open
    // below re-adopts the same id with the payload's declared facts. The URL is
    // normalized now as well, so a legacy ?c= link becomes canonical on load
    // rather than after the round trip.
    if (serverConvID) {
      activeSessionId = serverConvID;
      activeSessionKind = "conversation";
      updateUrl();
    }
    updateSessionStart(root.getAttribute("data-conv-started") || "");
    initComposerControls();
    // The session named by the URL: canonical ?s= first, then the legacy ?c= and
    // ?run= spellings, which the open rewrites to the canonical form.
    var initialSessionId = urlSessionParam() || serverConvID;

    form.addEventListener("submit", onSend);

    input.addEventListener("keydown", function (ev) {
      if (ev.key !== "Enter") return;
      // Cmd/Ctrl+Enter always queues, even when idle — the unambiguous way to
      // park a follow-up without changing what Enter means.
      if (ev.metaKey || ev.ctrlKey) {
        ev.preventDefault();
        ev.stopPropagation();
        enqueueFromInput();
        return;
      }
      if (ev.shiftKey) return; // newline
      ev.preventDefault();
      ev.stopPropagation();
      // Enter follows the turn state: send when idle, queue while running.
      if (streaming) enqueueFromInput();
      else if (input.value.trim()) form.requestSubmit();
    });

    input.addEventListener("input", autoGrow);
    autoGrow();

    if (stopBtn) {
      stopBtn.addEventListener("click", function () {
        stopTurn();
      });
    }

    if (agentSelect) {
      agentSelect.addEventListener("change", function () {
        resetConversation();
        updateModelWarning();
        updateChatHeader();
      });
    }

    // session rail agent filter: the pick comes from the rail's agent menu
    // (data-action="filter-agent"), handled in the delegated click chain below
    // because the menu rows are re-rendered by a rail refresh. See
    // setAgentFilter.

    // session rail origin filter (manual / scheduled / all): combined with
    // the agent filter in applyAgentFilter.
    if (originFilterSelect) {
      originFilterSelect.addEventListener("change", function () {
        filterOrigin = originFilterSelect.value;
        applyAgentFilter();
      });
    }

    // session rail "Include archived" filter: archived rows are excluded by the
    // server by default, so toggling this re-fetches the rail with the
    // includeArchived param rather than filtering the DOM.
    if (includeArchivedEl) {
      includeArchivedEl.addEventListener("change", function () {
        filterIncludeArchived = !!includeArchivedEl.checked;
        refreshSessionRail();
      });
    }

    // Run-control surfaces. The mount points are created at runtime when
    // chat.templ does not already provide them: #chat-queue inside the composer
    // bar, #chat-todos in the transcript column, #chat-run-status in the header.
    // Every helper degrades to a no-op when a mount is absent.
    ensureQueueMount();
    ensureTodosMount();
    ensureHeaderStatus();
    applyRailBadges();
    renderQueue();

    // session rail: resume a conversation (delegated, survives re-init)
    root.addEventListener("click", function (ev) {
      var t = ev.target.closest("[data-action]");
      if (!t) return;
      if (t.getAttribute("data-action") === "resume-session") {
        var id = t.getAttribute("data-id");
        var agent = t.getAttribute("data-agent") || "";
        if (selectionMode) {
          // Selection mode repurposes a row click: toggle its checkbox
          // instead of resuming the conversation.
          if (id) setSessionSelected(id, !selectedSessions[id]);
        } else if (id) {
          closeSessionRail();
          // One opener for every row: the resolver declares whether the id is
          // resumable (a conversation) or a record (a run).
          openSession(id, t);
        }
      } else if (t.getAttribute("data-action") === "open-run") {
        // scheduled-run rows open the run's transcript in this workspace. A run
        // is not a resumable /api/chat conversation, but it resolves and
        // renders through the same session path.
        var runId = t.getAttribute("data-id");
        if (runId) {
          closeSessionRail();
          openSession(runId, t);
        }
      } else if (t.getAttribute("data-action") === "open-share") {
        // owner-shared session rows open a read-only transcript on a separate
        // page (they are not resumable in this workspace).
        var shareId = t.getAttribute("data-share-id");
        if (shareId) {
          window.location.href = scopedPath("/share-sessions/" + encodeURIComponent(shareId));
        }
      } else if (t.getAttribute("data-action") === "start-new-chat") {
        // Explicit exit from a record: a run accepts no turn, so the action
        // opens a fresh chat with the run's own agent instead (design D4).
        startNewChat();
      } else if (t.getAttribute("data-action") === "stop-run") {
        // The record bar's stop control: same abort + server cancel as the
        // composer's stop button, reachable because a record has no composer.
        stopTurn();
      } else if (t.getAttribute("data-action") === "toggle-chat-rail") {
        toggleSessionRail();
      } else if (t.getAttribute("data-action") === "filter-agent") {
        // A pick in the rail's agent menu. Delegated rather than bound per row:
        // the menu's option list is server-rendered once, but a rail refresh
        // can swap markup, and this chain already survives re-init.
        setAgentFilter(t.getAttribute("data-agent-id") || "", t);
      } else if (t.getAttribute("data-action") === "session-menu") {
        // The row action menu opens via the go-daisy popover runtime. The
        // delegated closest("[data-action]") above resolves to the innermost
        // action, so a click on the menu button is seen as "session-menu" and
        // deliberately does nothing here; the enclosing row's resume-session
        // action never fires. No stopPropagation is involved.
      } else if (t.getAttribute("data-action") === "toggle-session-select") {
        toggleSelectionMode();
      } else if (t.getAttribute("data-action") === "select-session") {
        // The native checkbox has already flipped its checked state; mirror it.
        setSessionSelected(t.getAttribute("data-id"), !!t.checked);
      } else if (t.getAttribute("data-action") === "select-all-sessions") {
        selectAllSessions(!!t.checked);
      } else if (t.getAttribute("data-action") === "toggle-subchats") {
        toggleSubchats(t.getAttribute("data-subchat-group"));
      } else if (t.getAttribute("data-action") === "bulk-archive-sessions") {
        bulkArchiveSelected();
      } else if (t.getAttribute("data-action") === "archive-session") {
        archiveSession(t.getAttribute("data-id"));
      } else if (t.getAttribute("data-action") === "unarchive-session") {
        unarchiveSession(t.getAttribute("data-id"));
      } else if (t.getAttribute("data-action") === "delete-session") {
        openDeleteSessionConfirm(t.getAttribute("data-id"), t.getAttribute("data-title"));
      } else if (t.getAttribute("data-action") === "close-delete-session") {
        closeDeleteSessionDialog();
      }
    });

    // The confirm button lives in the delete dialog (inside #chat-root), so a
    // root-scoped listener survives the fresh bind on each swap without
    // stacking document-level handlers.
    root.addEventListener("click", function (ev) {
      if (ev.target && ev.target.id === "chat-delete-confirm-go") confirmDeleteSession();
    });

    // tool badges expand inline via their own toggle button; the legacy side
    // panel (openToolPanel) stays in the file but is no longer wired to chips.

    // welcome-state suggestion chips fill the input
    root.addEventListener("click", function (ev) {
      var chip = ev.target.closest("[data-suggestion]");
      if (!chip) return;
      input.value = chip.getAttribute("data-suggestion");
      input.focus();
      autoGrow();
    });

    // deep link / refresh on an open session → load its transcript from the
    // unified resolver, which declares the kind (a run id included).
    if (initialSessionId) openSession(initialSessionId, null);

    // merge deep link: ?agent=<id>&prompt=<msg> auto-sends the prompt once
    // (init() is guarded by root.dataset.ready, so this never double-fires)
    var prompt = root.getAttribute("data-prompt") || "";
    if (prompt && !initialSessionId && agentSelect && agentSelect.value) {
      input.value = prompt;
      autoGrow();
      form.requestSubmit();
    }

    // initial pre-send model-availability banner state for the selected agent
    updateModelWarning();

    // The shell re-renders #chat-root on swap; selectionMode is module-scoped
    // and survives, so mirror it onto the fresh DOM here. Without this the new
    // checkboxes/footer stay hidden and the toggle's aria-pressed resets while
    // row clicks still act in selection mode (#1419 review).
    pruneSelection();
    applySelectionMode();
  }

  function currentAgent() {
    return agentSelect ? agentSelect.value : "";
  }

  function currentAgentName() {
    return agentSelect && agentSelect.selectedOptions.length
      ? agentSelect.selectedOptions[0].textContent
      : "Memory";
  }

  // transcriptAgentName is the author the transcript's bubbles belong to: the
  // opened run's own agent when a run is in the pane, otherwise the selected
  // chat agent. A run is not a conversation — attributing an extraction run's
  // bubbles to whichever chat agent the picker happens to show was simply wrong.
  function transcriptAgentName() {
    if (activeSessionKind === "run" && activeSessionAgentName) return activeSessionAgentName;
    return currentAgentName();
  }

  // Pre-send model-availability warning: mirror the selected #chat-agent
  // option's data-warn (server-computed "model can't be served" message) into
  // the #chat-model-warning banner, showing it only when a warning applies.
  // No-op when either element is absent (e.g. run-transcript pages).
  function updateModelWarning() {
    var banner = document.getElementById("chat-model-warning");
    var text = document.getElementById("chat-model-warning-text");
    if (!banner || !text) return;
    var warn = agentSelect && agentSelect.selectedOptions.length
      ? (agentSelect.selectedOptions[0].getAttribute("data-warn") || "")
      : "";
    text.textContent = warn;
    if (warn) {
      banner.classList.remove("hidden");
    } else {
      banner.classList.add("hidden");
    }
  }

  // headerIconClass resolves an agent's stored icon to a compiled iconify class
  // (shared normalization with the chat bubbles). Empty means "render the icon
  // value as a raw text glyph" (emoji / symbol); the caller then falls back to
  // the bot class only when the icon is empty.
  function headerIconClass(icon) {
    var s = String(icon || "").trim();
    if (!s) return "lucide--bot";
    if (window.MemoryChatStream && MemoryChatStream.agentIconifyClass) {
      return MemoryChatStream.agentIconifyClass(s, "") || "";
    }
    return "";
  }

  // renderHeaderIcon rebuilds the chat pane header's icon tile to match an
  // agent's declared appearance. It mirrors agentIconTile (chat.templ): a
  // framed square with the agent glyph, tinted via inline colors when a color
  // is declared, else the neutral primary tone. Built with DOM nodes (never
  // innerHTML) because the icon value is user/agent-authored.
  function renderHeaderIcon(container, icon, color) {
    var cls = headerIconClass(icon);
    var frame = document.createElement("div");
    frame.className = "grid size-9 shrink-0 place-items-center rounded-lg border";
    if (color) {
      frame.style.color = color;
      frame.style.backgroundColor = "color-mix(in oklch," + color + " 10%,transparent)";
      frame.style.borderColor = "color-mix(in oklch," + color + " 15%,transparent)";
    } else {
      frame.className += " bg-primary/10 text-primary border-primary/15";
    }
    var glyph = document.createElement("span");
    glyph.setAttribute("aria-hidden", "true");
    if (cls) {
      glyph.className = "iconify " + cls + " size-4.5";
    } else {
      glyph.className = "shrink-0 leading-none text-lg";
      glyph.textContent = String(icon || "");
    }
    frame.appendChild(glyph);
    container.replaceChildren(frame);
  }

  // updateChatHeader mirrors the selected #chat-agent option's identity — icon,
  // name, and short description — into the chat pane header, which the server
  // renders for the active agent on first paint. The description is written
  // with textContent (never innerHTML): it is user/agent-authored. No-op when
  // the header mounts are absent (e.g. read-only run-transcript pages) or the
  // picker has no selection (keep the server-rendered fallback).
  function updateChatHeader() {
    var titleEl = document.getElementById("chat-header-title");
    var descEl = document.getElementById("chat-header-desc");
    var iconEl = document.getElementById("chat-header-icon");
    if (!titleEl && !descEl && !iconEl) return;
    var opt = agentSelect && agentSelect.selectedOptions.length ? agentSelect.selectedOptions[0] : null;
    if (!opt) return;
    if (titleEl) titleEl.textContent = opt.textContent || "";
    if (descEl) {
      var desc = opt.getAttribute("data-description") || "";
      descEl.textContent = desc;
      descEl.classList.toggle("hidden", desc === "");
    }
    if (iconEl) {
      renderHeaderIcon(iconEl, opt.getAttribute("data-icon") || "", opt.getAttribute("data-color") || "");
    }
  }

  // updateSessionStart heads the transcript with when the active conversation
  // was started. The server supplies the ISO instant (data-conv-started on
  // #chat-root, or detail.createdAt on resume); this formats it in the reader's
  // local timezone and seeds the day divider so the line's day is not announced
  // twice. Passing "" hides it and clears the day state (new chat before its
  // first turn, run scope, conversation reset).
  function updateSessionStart(iso) {
    chatStartedAt = iso || "";
    var el = document.getElementById("chat-session-start");
    if (!el) return;
    if (!chatStartedAt) {
      el.classList.add("hidden");
      if (messages) MemoryChatComponents.resetDayDivider(messages);
      return;
    }
    var timeEl = document.getElementById("chat-session-start-time");
    var label = MemoryChatComponents.formatSessionStart(chatStartedAt);
    if (!label) {
      // Malformed instant: no meaningful date to show, so keep the line hidden.
      chatStartedAt = "";
      el.classList.add("hidden");
      if (messages) MemoryChatComponents.resetDayDivider(messages);
      return;
    }
    if (timeEl) {
      timeEl.textContent = label;
      timeEl.setAttribute("datetime", chatStartedAt);
    }
    el.classList.remove("hidden");
    if (messages) MemoryChatComponents.seedDay(messages, chatStartedAt);
  }

  // applyRunHeader points the chat pane header at the opened run's own agent
  // and origin. The server paints the header for the selected chat agent, which
  // is the wrong owner for a run transcript: an extraction run belongs to
  // "Extraction" (or to whatever agent owns the run), and leaving the picker's
  // agent there attributed the whole transcript to an agent that never produced
  // it. The description carries the run's origin instead of an agent
  // description (a record has none). An empty name (older payloads) leaves the
  // server-rendered header alone, but the origin still replaces the description.
  function applyRunHeader(agentName, origin) {
    activeSessionAgentName = agentName || "";
    var titleEl = document.getElementById("chat-header-title");
    var descEl = document.getElementById("chat-header-desc");
    var iconEl = document.getElementById("chat-header-icon");
    if (activeSessionAgentName && titleEl) titleEl.textContent = activeSessionAgentName;
    if (descEl) {
      var desc = originRecordLabel(origin);
      descEl.textContent = desc;
      descEl.classList.toggle("hidden", desc === "");
    }
    if (activeSessionAgentName && iconEl) renderHeaderIcon(iconEl, "", "");
  }

  // originLabel / originRecordLabel render the payload's origin in the rail's
  // own vocabulary (manual/scheduled/board/extraction, or the explicit run
  // fallback) so the header cannot label a run differently from its row.
  function originLabel(origin) {
    switch (origin) {
      case "manual": return "Manual";
      case "scheduled": return "Scheduled";
      case "board": return "Board";
      case "extraction": return "Extraction";
      case "run": return "Run";
      case "shared": return "Shared";
      default: return origin ? origin.charAt(0).toUpperCase() + origin.slice(1) : "";
    }
  }
  function originRecordLabel(origin) {
    switch (origin) {
      case "scheduled": return "Scheduled run";
      case "board": return "Board run";
      case "extraction": return "Extraction run";
      case "run": return "Recorded run";
      case "manual": return "Manual session";
      default: return origin ? originLabel(origin) : "";
    }
  }

  /* ---------- conversation persistence ---------- */

  function updateUrl() {
    var url = scopedPath("/chat");
    var qs = [];
    if (activeSessionId) {
      // One canonical spelling for every session kind: a run is deep-linkable
      // exactly like a conversation, so reloading or sharing the URL keeps the
      // record open. The legacy ?c= and ?run= forms are accepted on load and
      // rewritten here.
      qs.push("s=" + encodeURIComponent(activeSessionId));
    }
    // Preserve the transient debug switch across URL normalization so the
    // advertised `?debug` link keeps working (and survives a refresh) after a
    // conversation/run resume (#1416). Only re-emitted when the flag came from
    // the URL — window.MemoryChatDebug stays console/test-only, never persisted.
    if (debugParam) qs.push("debug=1");
    if (qs.length) url += "?" + qs.join("&");
    try { history.replaceState(null, "", url); } catch (e) {}
  }

  function resetConversation() {
    closeLiveStream();
    if (aborter) aborter.abort();
    clearThinking();
    if (subagentTrack) subagentTrack.reset();
    replayFrames = [];
    transcriptReady = false;
    // A pending open must never land in the fresh chat it was cleared for.
    openSeq++;
    activeSessionId = "";
    activeSessionKind = "";
    activeSessionOrigin = "";
    activeSessionAgentID = "";
    activeSessionAgentName = "";
    canCompose = true;
    // A new chat is not the object-chat deep link's conversation: dropping the
    // canonical id keeps the next turn from resolving back into it.
    canonicalParam = "";
    updateSessionStart(""); // a fresh chat has no session-start line
    applyComposerSelection();
    hideSessionNotFound();
    applyComposing();
    updateUrl();
    clearActiveRailItem();
    if (messages) messages.innerHTML = "";
    MemoryChatComponents.resetA2UI(messages);
    bubble = null; bubbleHTML = ""; bubbleText = "";
    if (empty) empty.classList.remove("hidden");
    liveTurn = false;
    setStreaming(false);
    clearRunControlState();
    clearTodos();
    clearHeaderStatus();
    updateChatHeader(); // a fresh chat belongs to the selected agent, not the run we left
    renderQueue();
  }

  // On mobile the rail is a fixed overlay (see app.css) toggled via the
  // "hidden" class; a matching backdrop sits behind it. Track the element that
  // opened it so focus returns there on close. Desktop keeps the rail pinned
  // (md:flex) and these helpers are no-ops for display purposes.
  var railReturnFocus = null;

  function isMobileRail() {
    return window.matchMedia("(max-width: 767.98px)").matches;
  }

  function setSessionRail(open) {
    var rail = document.getElementById("chat-rail");
    var backdrop = document.getElementById("chat-rail-backdrop");
    if (!rail) return;
    var mobile = isMobileRail();
    if (open) {
      railReturnFocus = document.activeElement;
      rail.classList.remove("hidden");
      rail.removeAttribute("inert");
      rail.setAttribute("aria-hidden", "false");
      if (backdrop && mobile) backdrop.classList.remove("hidden");
    } else {
      rail.classList.add("hidden");
      if (backdrop) backdrop.classList.add("hidden");
      if (mobile) {
        rail.setAttribute("aria-hidden", "true");
        rail.setAttribute("inert", "");
      }
      if (railReturnFocus && typeof railReturnFocus.focus === "function") {
        railReturnFocus.focus();
      }
      railReturnFocus = null;
    }
  }

  function toggleSessionRail() {
    var rail = document.getElementById("chat-rail");
    if (!rail) return;
    setSessionRail(rail.classList.contains("hidden"));
  }

  function closeSessionRail() {
    if (!isMobileRail()) return;
    setSessionRail(false);
  }

  // Rail rows come in two flavors — resumable conversations
  // (data-action="resume-session") and scheduled-run transcripts opened in the
  // chat workspace (data-action="open-run"). The active highlight must clear
  // across both so opening one type deselects the other.
  var railRowSelector = "[data-action='resume-session'], [data-action='open-run']";

  function clearActiveRailItem() {
    var rail = document.getElementById("chat-rail");
    if (!rail) return;
    var items = rail.querySelectorAll(railRowSelector);
    for (var i = 0; i < items.length; i++) items[i].removeAttribute("data-active");
  }

  function markRailItem(id) {
    clearActiveRailItem();
    var rail = document.getElementById("chat-rail");
    if (!rail) return;
    var items = rail.querySelectorAll(railRowSelector);
    for (var i = 0; i < items.length; i++) {
      if (items[i].getAttribute("data-id") === id) items[i].setAttribute("data-active", "true");
    }
  }

  /* ---------- session rail live refresh ---------- */

  function railHas(id) {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return false;
    var rows = railList.querySelectorAll("[data-action='resume-session']");
    for (var i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute("data-id") === id) return true;
    }
    return false;
  }

  // setAgentFilter applies one pick from the rail's agent menu. It is the menu
  // equivalent of a <select> change: it records the active definition id, makes
  // the closed trigger show that agent (label + its own glyph), and re-marks
  // every menu row (aria-checked, active background, check mark) — the menu is
  // server-rendered once, so without this pass the check would stay on whatever
  // row was active at render time. rowEl is the picked button; it carries
  // data-agent-label and the avatar, so the trigger never parses row markup for
  // a name. An empty id is "All agents" and clears the filter.
  function setAgentFilter(id, rowEl) {
    filterAgent = id || "";

    var menuRoot = rowEl ? rowEl.closest("[data-gd-menu-root]") : null;
    var label = document.getElementById("chat-agent-filter-label");
    var glyph = document.getElementById("chat-agent-filter-glyph");
    var trigger = menuRoot ? menuRoot.querySelector("[data-gd-menu-trigger]") : null;
    var picked = rowEl ? (rowEl.getAttribute("data-agent-label") || "All agents") : "";

    if (rowEl) {
      if (label) label.textContent = picked;
      var mark = rowEl.querySelector("[data-agent-avatar]");
      // Static, server-rendered markup (never user input) — copying it keeps the
      // agent's icon/colour without duplicating the appearance rules in JS.
      if (glyph && mark) glyph.innerHTML = mark.outerHTML;
      if (trigger) trigger.setAttribute("aria-label", "Filter sessions by agent: " + picked);
    }

    var rows = document.querySelectorAll("[data-action='filter-agent']");
    for (var i = 0; i < rows.length; i++) {
      var active = (rows[i].getAttribute("data-agent-id") || "") === filterAgent;
      rows[i].setAttribute("aria-checked", active ? "true" : "false");
      if (active) rows[i].classList.add("menu-active");
      else rows[i].classList.remove("menu-active");
      var check = rows[i].querySelector("[data-agent-check]");
      if (check) check.classList.toggle("hidden", !active);
    }

    applyAgentFilter();
    // daisyUI keeps the menu open while focus stays inside it, so close it the
    // way the a11y runtime expects (marker + focus back on the trigger). A page
    // without the runtime (an e2e harness) simply leaves it be.
    if (menuRoot && window.gdMenu) window.gdMenu.close(menuRoot, true);
  }

  // Show/hide session rows according to the active agent + origin filters, the
  // sub-chat group state, and the optimistic archive marker; toggle the empty
  // states. Rows carry data-agent/data-origin and sub-chat rows carry
  // data-parent-id, so visibility is a pure DOM pass that works after both the
  // initial server render and refreshSessionRail() rebuilds. Every row kind
  // carries data-agent now — conversations, shared sessions AND the run rows
  // (scheduled/board/extraction) — so the agent filter isolates the row's agent
  // whatever produced it; a row whose agent could not be attributed carries ""
  // and therefore shows only under "All agents".
  function applyAgentFilter() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return;

    var rows = railList.querySelectorAll("[data-origin]");
    var showRows = new Array(rows.length);
    var groupHasMatch = {};

    // First pass: the filter + optimistic archive conditions, independent of
    // collapse state, so a collapsed group can still surface when one of its
    // children matches.
    for (var i = 0; i < rows.length; i++) {
      var agent = rows[i].getAttribute("data-agent") || "";
      var origin = rows[i].getAttribute("data-origin") || "";
      var show = (!filterAgent || agent === filterAgent) && (!filterOrigin || origin === filterOrigin);
      // A pending optimistic archive is a second, independent reason a row is
      // hidden. Fold it in here so a filter change recomputes visibility from
      // both conditions instead of clearing the optimistic hide (#1419 review).
      // Only while "Include archived" is off: with it on an archived row is
      // expected to stay listed, pending or not.
      if (!filterIncludeArchived && rows[i].getAttribute("data-archive-pending") === "true") show = false;
      showRows[i] = show;
      var parentID = rows[i].getAttribute("data-parent-id");
      if (show && parentID) groupHasMatch[parentID] = true;
    }

    var visible = 0;
    for (var j = 0; j < rows.length; j++) {
      var showRow = showRows[j];
      var groupID = rows[j].getAttribute("data-parent-id");
      if (groupID) {
        // A sub-chat is visible only while its group is open.
        showRow = showRow && !!expandedSubchats[groupID];
      } else if (rows[j].hasAttribute("data-subchat-count")) {
        // Keep a collapsed parent header reachable when one of its children is
        // the only match, otherwise the filter would hide the toggle that opens
        // the matching sub-chat.
        var ownGroup = rows[j].getAttribute("data-subchat-group");
        showRow = showRow || !!groupHasMatch[ownGroup];
      }
      rows[j].classList.toggle("hidden", !showRow);
      if (showRow) visible++;
    }

    // Reflect the group model on each toggle's chevron and accessible name.
    var toggles = railList.querySelectorAll("[data-action='toggle-subchats']");
    for (var k = 0; k < toggles.length; k++) {
      var toggleGroup = toggles[k].getAttribute("data-subchat-group");
      var isOpen = !!expandedSubchats[toggleGroup];
      toggles[k].setAttribute("aria-expanded", isOpen ? "true" : "false");
      var countEl = toggles[k].querySelector(".tabular-nums");
      var count = countEl ? parseInt(countEl.textContent, 10) || 0 : 0;
      toggles[k].setAttribute("aria-label", (isOpen ? "Hide " : "Show ") + count + (count === 1 ? " sub-chat" : " sub-chats"));
    }

    var emptyAll = document.getElementById("chat-rail-empty");
    var emptyFiltered = document.getElementById("chat-rail-empty-filtered");
    if (rows.length === 0) {
      if (emptyAll) emptyAll.classList.remove("hidden");
      if (emptyFiltered) emptyFiltered.classList.add("hidden");
    } else if (visible === 0) {
      if (emptyAll) emptyAll.classList.add("hidden");
      if (emptyFiltered) emptyFiltered.classList.remove("hidden");
    } else {
      if (emptyAll) emptyAll.classList.add("hidden");
      if (emptyFiltered) emptyFiltered.classList.add("hidden");
    }
  }

  // initSubchats seeds the open/closed model from the server-rendered rail.
  // The server opens only the active branch; a user's toggles persist across
  // rail refreshes because an existing entry is not overwritten. An active
  // sub-chat (deep link or resume) forces its group open.
  function initSubchats() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return;
    // The group state lives on the parent row (data-subchats-expanded); the
    // toggle button only identifies the group. Read the row, not the button.
    var groups = railList.querySelectorAll("[data-subchat-count]");
    for (var i = 0; i < groups.length; i++) {
      var id = groups[i].getAttribute("data-id");
      if (id && !(id in expandedSubchats)) {
        expandedSubchats[id] = groups[i].getAttribute("data-subchats-expanded") === "true";
      }
    }
    var active = railList.querySelector("[data-active='true'][data-parent-id]");
    if (active) expandedSubchats[active.getAttribute("data-parent-id")] = true;
  }

  function toggleSubchats(groupID) {
    if (!groupID) return;
    expandedSubchats[groupID] = !expandedSubchats[groupID];
    applyAgentFilter();
  }

  // Re-fetch the server-rendered rail list (past conversations + scheduled-run
  // rows, same markup as the initial page) and swap it into #chat-rail-list,
  // so the row markup lives only in chat.templ (ui.ListRow) instead of being
  // re-built here. The ?s= param lets the server mark the active row.
  // Conversation rows carry data-origin="manual"; scheduled-run rows carry
  // data-origin="scheduled" and open their transcript inside this workspace
  // (data-action="open-run"), and both open through openSession's resolver.
  async function refreshSessionRail() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return;
    try {
      var res = await fetch(scopedPath("/partial/chat-rail") + "?s=" + encodeURIComponent(activeSessionId || "") + "&includeArchived=" + (filterIncludeArchived ? "true" : "false"));
      if (!res.ok) throw new Error("HTTP " + res.status);
      railList.innerHTML = await res.text();
      reapplyArchivePending();
      initSubchats();
      applyAgentFilter();
      applyRailBadges();
      pruneSelection();
      applySelectionMode();
    } catch (err) {
      reportError(err, "session rail refresh failed");
      // keep the stale list; the next refresh retries
    }
  }

  /* ---------- optimistic session lifecycle (archive / unarchive, #1382) ---------- */

  // sessionRowById returns the rail row for a conversation id, or null. Used by
  // the optimistic transitions to hide/restore a row without a server
  // round-trip.
  function sessionRowById(id) {
    if (!id) return null;
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return null;
    var rows = railList.querySelectorAll("[data-action='resume-session']");
    for (var i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute("data-id") === id) return rows[i];
    }
    return null;
  }

  // postSessionRoute POSTs one lifecycle route and resolves on 2xx, rejecting
  // with an Error carrying the HTTP status otherwise.
  function postSessionRoute(id, route) {
    return fetch("/api/conversations/" + encodeURIComponent(id) + route, { method: "POST" })
      .then(function (r) {
        if (!r.ok) throw new Error("HTTP " + r.status);
      });
  }

  // applyArchiveOptimistic hides the row immediately (#1382): under the default
  // filter an archived conversation drops out of the rail, so hiding is the
  // visible outcome the user expects the instant they click. With "Include
  // archived" on the row stays listed, so there is nothing to hide — the refresh
  // after the request settles re-renders its archived marker.
  //
  // The pending marker is kept separate from the filter's `hidden` class
  // (#1419 review): a filter change goes through applyAgentFilter(), which
  // re-derives visibility from both the filter and the pending marker, and the
  // rollback clears only the marker then lets applyAgentFilter() decide whether
  // the row is visible again — so a row the filter hides stays hidden, and a
  // pending archive is not revealed by a concurrent filter change.
  //
  // The marker itself does not survive refreshSessionRail()'s innerHTML swap
  // (an SSE live-update, finishTurn, a delete of another row, or the
  // include-archived toggle can all refresh the rail before the POST settles),
  // so the in-flight ids live in the module-level archivePendingIds set and
  // reapplyArchivePending() re-stamps the marker after every rebuild.
  function applyArchiveOptimistic(id) {
    var row = sessionRowById(id);
    if (!row || filterIncludeArchived) return function () {};
    archivePendingIds[id] = true;
    row.setAttribute("data-archive-pending", "true");
    row.classList.add("hidden");
    return function () {
      delete archivePendingIds[id];
      var current = sessionRowById(id);
      if (current) current.removeAttribute("data-archive-pending");
      applyAgentFilter();
    };
  }

  // reapplyArchivePending re-marks the rows whose archive request is still in
  // flight after the rail list is rebuilt. Visibility is then decided by
  // applyAgentFilter(), which hides a pending row only while "Include archived"
  // is off.
  function reapplyArchivePending() {
    var ids = Object.keys(archivePendingIds);
    for (var i = 0; i < ids.length; i++) {
      var row = sessionRowById(ids[i]);
      if (row) row.setAttribute("data-archive-pending", "true");
    }
  }

  // applyUnarchiveOptimistic clears the archived visual state at once. The
  // unarchive action only exists while "Include archived" is on, so the row must
  // stay listed; only the marker/muted styling flips optimistically.
  function applyUnarchiveOptimistic(id) {
    var row = sessionRowById(id);
    if (!row || row.getAttribute("data-archived") !== "true") return function () {};
    var marker = row.querySelector('[data-testid="session-archived-marker"]');
    row.removeAttribute("data-archived");
    row.classList.remove("opacity-60");
    if (marker) marker.classList.add("hidden");
    return function () {
      row.setAttribute("data-archived", "true");
      row.classList.add("opacity-60");
      if (marker) marker.classList.remove("hidden");
    };
  }

  // runSessionAction applies one lifecycle route to a set of sessions. It is
  // optimistic: rows are hidden (archive) / un-marked (unarchive) before the
  // request, restored individually if they fail, and reconciled with the server
  // by a rail refresh once every request settles. A multi-id call backs the bulk
  // archive (#1385). Resolves to {total, failed} so the caller can exit selection
  // mode after completion regardless of partial failures. A missing id is a
  // no-op (defensive — the menu always carries one). `verb` is the past
  // participle for the success toast; `action` is the present-tense verb for the
  // failure paths ("Could not archive session", not "Could not archived …").
  function runSessionAction(ids, route, verb, action) {
    var list = (ids || []).filter(Boolean);
    if (!list.length) return Promise.resolve({ total: 0, failed: 0 });
    var rollbacks = list.map(function (id) {
      return route === "/archive" ? applyArchiveOptimistic(id) : applyUnarchiveOptimistic(id);
    });
    return Promise.allSettled(list.map(function (id) { return postSessionRoute(id, route); }))
      .then(function (results) {
        var failed = [];
        results.forEach(function (r, i) {
          if (r.status === "rejected") failed.push({ id: list[i], err: r.reason });
        });
        if (failed.length === 0) {
          notify("success", list.length > 1 ? (list.length + " sessions " + verb) : ("Session " + verb));
        } else {
          failed.forEach(function (f) {
            var idx = list.indexOf(f.id);
            if (rollbacks[idx]) rollbacks[idx]();
            reportError(f.err, "session " + action + " failed");
          });
          var first = failed[0].err;
          var what = failed.length === 1
            ? ("Could not " + action + " session: ")
            : ("Could not " + action + " " + failed.length + " sessions: ");
          notify("error", what + ((first && first.message) || first));
        }
        // Every request has settled, so nothing here is in flight any more: a
        // later refresh must not re-hide a successfully archived row (the
        // server list is authoritative now). Failed ids were rolled back above.
        list.forEach(function (id) { delete archivePendingIds[id]; });
        return refreshSessionRail().then(function () {
          return { total: list.length, failed: failed.length };
        });
      });
  }

  function archiveSession(id) { return runSessionAction([id], "/archive", "archived", "archive"); }
  function unarchiveSession(id) { return runSessionAction([id], "/unarchive", "unarchived", "unarchive"); }

  /* ---------- bulk session selection (#1385) ---------- */

  // rowCheckbox returns the row's selection checkbox, or null for rows that are
  // not selectable conversations (scheduled / shared rows).
  function rowCheckbox(row) {
    return row ? row.querySelector(".session-select") : null;
  }

  // selectableRowsInDom returns the conversation rows bulk archive may target:
  // manual-origin rows currently visible under the filters and not already
  // archived. Archived rows are excluded from select-all (archiving them is a
  // no-op); they can still be checked individually when "Include archived" is on.
  function selectableRowsInDom() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return [];
    var rows = railList.querySelectorAll("[data-action='resume-session']");
    var out = [];
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      if (!rowCheckbox(row)) continue;
      if (row.getAttribute("data-origin") !== "manual") continue;
      if (row.classList.contains("hidden")) continue;
      if (row.getAttribute("data-archived") === "true") continue;
      out.push(row);
    }
    return out;
  }

  function setRowChecked(row, checked) {
    var cb = rowCheckbox(row);
    if (cb) cb.checked = checked;
    row.setAttribute("data-selected", checked ? "true" : "false");
  }

  // syncSelectionUi mirrors the selected set onto the footer controls: the live
  // count, the disabled archive button, and the select-all checkbox with its
  // indeterminate state.
  function syncSelectionUi() {
    var ids = Object.keys(selectedSessions);
    var countEl = document.getElementById("chat-selection-count");
    if (countEl) countEl.textContent = ids.length + " selected";
    var archiveBtn = document.getElementById("chat-bulk-archive");
    if (archiveBtn) archiveBtn.disabled = bulkBusy || ids.length === 0;
    var selectAll = document.getElementById("chat-select-all");
    if (selectAll) {
      var rows = selectableRowsInDom();
      var selected = 0;
      for (var i = 0; i < rows.length; i++) {
        if (selectedSessions[rows[i].getAttribute("data-id")]) selected++;
      }
      selectAll.checked = rows.length > 0 && selected === rows.length;
      selectAll.indeterminate = selected > 0 && selected < rows.length;
    }
  }

  // applySelectionMode reflects the client-side selection state onto the
  // server-rendered rail: checkbox visibility, the footer bar, the toggle's
  // aria-pressed, and each row's checked/selected state. Called after every rail
  // refresh so a swapped-in list picks the state back up.
  function applySelectionMode() {
    var railList = document.getElementById("chat-rail-list");
    var boxes = railList ? railList.querySelectorAll(".session-select") : [];
    for (var i = 0; i < boxes.length; i++) boxes[i].classList.toggle("hidden", !selectionMode);
    var bar = document.getElementById("chat-bulk-bar");
    if (bar) {
      bar.classList.toggle("hidden", !selectionMode);
      bar.classList.toggle("flex", selectionMode);
    }
    var toggle = document.querySelector("[data-action='toggle-session-select']");
    if (toggle) toggle.setAttribute("aria-pressed", selectionMode ? "true" : "false");
    var rows = railList ? railList.querySelectorAll("[data-action='resume-session']") : [];
    for (var j = 0; j < rows.length; j++) {
      if (rowCheckbox(rows[j])) setRowChecked(rows[j], !!selectedSessions[rows[j].getAttribute("data-id")]);
    }
    syncSelectionUi();
  }

  // pruneSelection drops checked ids no longer present in the rail (e.g. archived
  // by another surface), so the count cannot drift after a refresh. Selection
  // deliberately survives filter changes.
  function pruneSelection() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList || !Object.keys(selectedSessions).length) return;
    var present = {};
    var rows = railList.querySelectorAll("[data-action='resume-session']");
    for (var i = 0; i < rows.length; i++) present[rows[i].getAttribute("data-id")] = true;
    Object.keys(selectedSessions).forEach(function (id) {
      if (!present[id]) delete selectedSessions[id];
    });
  }

  function setSessionSelected(id, checked) {
    if (!id) return;
    if (checked) selectedSessions[id] = true; else delete selectedSessions[id];
    var row = sessionRowById(id);
    if (row) setRowChecked(row, checked);
    syncSelectionUi();
  }

  function selectAllSessions(checked) {
    var rows = selectableRowsInDom();
    for (var i = 0; i < rows.length; i++) {
      var id = rows[i].getAttribute("data-id");
      if (checked) selectedSessions[id] = true; else delete selectedSessions[id];
      setRowChecked(rows[i], checked);
    }
    syncSelectionUi();
  }

  function enterSelectionMode() {
    selectionMode = true;
    applySelectionMode();
  }

  function exitSelectionMode() {
    selectionMode = false;
    selectedSessions = {};
    applySelectionMode();
  }

  function toggleSelectionMode() {
    if (selectionMode) exitSelectionMode(); else enterSelectionMode();
  }

  // bulkArchiveSelected archives every checked session through the same
  // per-session route the row menu uses. On completion (success or partial
  // failure) selection mode is exited and the rail refreshed; failed rows were
  // already restored by runSessionAction.
  function bulkArchiveSelected() {
    if (bulkBusy) return Promise.resolve({ total: 0, failed: 0 });
    var ids = Object.keys(selectedSessions);
    if (!ids.length) return Promise.resolve({ total: 0, failed: 0 });
    bulkBusy = true;
    syncSelectionUi();
    return runSessionAction(ids, "/archive", "archived", "archive").then(function (result) {
      bulkBusy = false;
      exitSelectionMode();
      return result;
    });
  }

  // openDeleteSessionConfirm fills the shared confirm dialog and opens it. No
  // request is sent here — DELETE only fires from confirmDeleteSession, so
  // dismissing the dialog (Cancel, Escape, backdrop) deletes nothing.
  function openDeleteSessionConfirm(id, title) {
    if (!id) return;
    var d = document.getElementById("chat-delete-confirm-modal");
    if (!d) return;
    deleteSessionId = id;
    var name = document.getElementById("chat-delete-confirm-name");
    if (name) name.textContent = title || "this session";
    // Delete cascades to every accessible descendant, including archived and
    // off-page rows the rail cannot count. The static description names that
    // blast radius; a page-derived number would understate it.
    d.showModal();
  }

  function closeDeleteSessionDialog() {
    var d = document.getElementById("chat-delete-confirm-modal");
    if (d) d.close();
    deleteSessionId = "";
  }

  function confirmDeleteSession() {
    if (!deleteSessionId) return;
    var id = deleteSessionId;
    var btn = document.getElementById("chat-delete-confirm-go");
    if (btn) { btn.classList.add("loading"); btn.disabled = true; }
    fetch("/api/conversations/" + encodeURIComponent(id), { method: "DELETE" })
      .then(function (r) {
        if (r.status !== 204) {
          return r.json().catch(function () { return null; }).then(function (j) {
            var e = new Error((j && (j.error || j.message)) || "HTTP " + r.status);
            e.status = r.status;
            throw e;
          });
        }
      })
      .then(function () {
        closeDeleteSessionDialog();
        notify("success", "Session deleted");
        // Deleting the open conversation must leave the workspace usable, not
        // render a deleted transcript: reset to the ready/new-session state.
        if (id === activeSessionId) resetConversation();
        return refreshSessionRail();
      })
      .catch(function (err) {
        if (btn) { btn.classList.remove("loading"); btn.disabled = false; }
        reportError(err, "session delete failed");
        notify("error", "Could not delete session: " + err.message);
      });
  }

  /* ---------- history transcript (issue: full transcript) ---------- */

  // Live-update SSE channel. One EventSource at a time, keyed by scope
  // ("conv:<id>" or "run:<id>"). openLiveStream reuses an already-open source
  // for the same scope and closes any other before opening, so switching
  // surfaces never leaks connections or stacks duplicate sources. The
  // one-shot /api/chat stream ends when a run pauses, so this durable push
  // channel is what keeps a resumed page/run current.
  function closeLiveStream() {
    if (eventSource) { eventSource.close(); eventSource = null; }
    eventSourceId = "";
  }

  function openLiveStream(scopeKey, url, onRefresh) {
    if (!scopeKey) return;
    if (eventSource && eventSourceId === scopeKey) return; // already watching this scope
    closeLiveStream();
    eventSourceId = scopeKey;
    eventSource = new EventSource(url);
    eventSource.onmessage = function (ev) {
      var m;
      try { m = JSON.parse(ev.data); } catch (e) { return; }
      if (!m) return;
      if (m.type === "refresh") {
        handleRefreshPayload(m);
        // A resumed run has no one-shot /api/chat stream, so its activity must
        // be reflected from the refresh-reported status. Clear in-flight replay
        // state once the run stops (run end / needs_input). A parked run
        // (needs_input) reports runStatus "working" but is NOT working from the
        // user's point of view — it waits on a decision — so treat it like a
        // stop here and release the composer (issue #1272).
        if (isRunWorking(m.runStatus) && !runIsParked()) {
          if (transcriptReady && !streaming) setStreaming(true);
        } else if (!liveTurn) {
          // Run stopped (end) or parked on a decision: drop the retained
          // in-flight tail and release the composer. Guarded on !liveTurn (DOM
          // ownership, not busy): the bare connect refresh carries no runStatus,
          // and clearing the composer here would clobber a live /api/chat turn
          // this page is rendering. A resumed page (liveTurn false) DOES take
          // this path, so its composer clears when the run ends/parks. Stale
          // thinking tracking is left for flushReplay / finalizeThinking.
          replayFrames = [];
          setStreaming(false);
        }
        if (!liveTurn) onRefresh();
      } else if (m.type === "live_replay") {
        // Replayed in-flight frames render through the same dispatcher as the
        // live path. Only open thinking segments + running tools are retained
        // server-side, so persisted rows never duplicate. Flush immediately when
        // history is already on screen; otherwise afterTranscriptRender does it
        // once the pending render lands (before any live tail).
        replayFrames = Array.isArray(m.frames) ? m.frames.slice() : [];
        if (transcriptReady) flushReplay();
      }
    };
    eventSource.onerror = function () { /* EventSource auto-reconnects; no-op */ };
  }

  // openSessionStream watches the open session's push channel so an opened
  // transcript stays live. A conversation's one-shot /api/chat stream ends when
  // the run pauses, and a run's executor persists steps to its own events
  // endpoint; both re-render through the one resolver. openLiveStream dedupes an
  // already-watched scope and closes any other, so switching never leaks a
  // connection.
  function openSessionStream(id, kind) {
    if (!id) return;
    var isRun = kind === "run";
    openLiveStream(
      (isRun ? "run:" : "conv:") + id,
      (isRun ? "/api/runs/" : "/api/conversations/") + encodeURIComponent(id) + "/events",
      function () { refreshActiveSession(); }
    );
  }

  // openSession opens any session id in the pane through the one resolver:
  // GET /api/sessions/<id>/history declares the kind, origin, composing right
  // and transcript. Nothing infers a surface from the URL, so a run id and a
  // conversation id take exactly the same path.
  async function openSession(id, item) {
    if (!id) return false;
    // Abort the in-flight turn BEFORE reading the new session. This abort is the
    // guard behind onMeta's unconditional conversation adoption: a meta frame
    // from a turn that belonged to the previous scope must never rebind this
    // pane (and the URL with it). Keep the abort here — a future change that lets
    // a turn and a session open overlap would make openSession inherit the old
    // scope. Pinned by chat-meta-turn-scope.spec.ts (#1283).
    if (aborter) aborter.abort();
    liveTurn = false;
    setStreaming(false);
    clearThinking();
    if (subagentTrack) subagentTrack.reset();
    replayFrames = [];
    transcriptReady = false;
    // Release any working state left by the scope being left: the fresh history
    // below re-derives it, so a stale "working" never re-arms the placeholder
    // or the busy composer for a session whose run is not active.
    releaseWorkingState();

    var seq = ++openSeq;
    var data = await fetchTimeline(scopeHistoryUrl(id));
    if (seq !== openSeq) return false; // a later open superseded this one
    if (data === undefined) return false; // read failed and was reported; keep the pane
    if (data === null) {
      // Neither a conversation nor a run: not an outage. Say so and keep the
      // rail and the agent picker usable rather than rendering a broken pane.
      showSessionNotFound();
      return false;
    }
    adoptSession(id, data);
    // Watch the session's own push channel so a resumed transcript (a run
    // still in flight included) keeps up as steps persist.
    openSessionStream(id, activeSessionKind);
    renderTimelineItems(data.items || [], data.pending_approvals || []);

    markRailItem(id);
    if (item) item.setAttribute("data-active", "true");
    scrollToBottom(true); // opening a session: jump to the latest message
    // A turn that ended while this conversation was off-screen still releases
    // its parked queue when it is reopened.
    maybeReleaseOnReopen();
    return true;
  }

  // adoptSession makes the resolved payload this pane's scope: identity, kind,
  // origin, composing right, start instant, header and URL. The rail row and
  // the header therefore read from the same payload and cannot disagree.
  function adoptSession(id, data) {
    activeSessionId = id;
    activeSessionKind = data.kind || "conversation";
    activeSessionOrigin = data.origin || "";
    activeSessionAgentID = data.agent_id || "";
    activeSessionAgentName = data.agent_name || "";
    canCompose = data.can_compose !== false;
    hideSessionNotFound();
    // The deep link's canonical id has done its job: the session it resolved is
    // now this page's scope, and every later turn threads the id instead.
    canonicalParam = "";
    updateSessionStart(data.created_at || "");
    applyComposerSelection();
    // Follow the session's own agent when the picker knows it (a rail switch to
    // a conversation, or a run whose agent is also listed).
    if (activeSessionAgentID && agentSelect) {
      var opts = Array.prototype.slice.call(agentSelect.options);
      for (var i = 0; i < opts.length; i++) {
        if (opts[i].value === activeSessionAgentID) { agentSelect.value = activeSessionAgentID; break; }
      }
      updateModelWarning();
    }
    if (activeSessionKind === "run") {
      // A record has no agent description: the header carries its origin.
      applyRunHeader(activeSessionAgentName, activeSessionOrigin);
    } else {
      updateChatHeader();
    }
    applyComposing();
    renderQueue();
    updateUrl();
  }

  // adoptSessionHeader refreshes only the header-declared facts of the open
  // session (agent, origin, composing right), leaving the transcript, the start
  // line and the URL alone — a live refresh must not rewrite history state.
  function adoptSessionHeader(data) {
    if (data.agent_id) activeSessionAgentID = data.agent_id;
    if (data.agent_name) activeSessionAgentName = data.agent_name;
    if (data.origin !== undefined) activeSessionOrigin = data.origin || "";
    canCompose = data.can_compose !== false;
    if (activeSessionKind === "run") applyRunHeader(activeSessionAgentName, activeSessionOrigin);
    applyComposing();
  }

  // refreshActiveSession re-reads the pane's current session and re-renders it.
  // The id is captured so a refresh resolving after a switch is dropped, and a
  // run's agent/origin can firm up while its transcript grows.
  async function refreshActiveSession() {
    var id = activeSessionId;
    if (!id) return;
    var data = await fetchTimeline(scopeHistoryUrl(id));
    if (id !== activeSessionId) return; // scope switched mid-fetch
    if (data === undefined) return;     // read failed and was reported
    if (data === null) { showSessionNotFound(); return; }
    adoptSessionHeader(data);
    renderTimelineItems(data.items || [], data.pending_approvals || []);
  }

  // renderSessionTranscript renders a session directly for the standalone
  // /runs/<id> page, which has no rail, picker or composer.
  async function renderSessionTranscript(id) {
    var data = await fetchTimeline(scopeHistoryUrl(id));
    if (!data || id !== activeSessionId) return;
    if (data.kind) activeSessionKind = data.kind;
    adoptSessionHeader(data);
    if (data.created_at) updateSessionStart(data.created_at);
    renderTimelineItems(data.items || [], data.pending_approvals || []);
  }

  // applyComposing withholds the composer for a record: a run accepts no new
  // turn, so the read-only bar names the record and offers the explicit exit.
  // Nothing is ever submitted into a session that cannot take it, and no text
  // silently abandons the record it was typed over.
  function applyComposing() {
    var form = document.getElementById("chat-form");
    var bar = document.getElementById("chat-readonly");
    var readOnly = !canCompose;
    if (form) form.classList.toggle("hidden", readOnly);
    if (bar) bar.classList.toggle("hidden", !readOnly);
    if (!readOnly) {
      syncRecordStop();
      return;
    }
    var originEl = document.getElementById("chat-readonly-origin");
    if (originEl) originEl.textContent = activeSessionOrigin ? " · " + originRecordLabel(activeSessionOrigin) : "";
    var agentEl = document.getElementById("chat-readonly-agent");
    if (agentEl) agentEl.textContent = activeSessionAgentName ? " · " + activeSessionAgentName : "";
    syncRecordStop();
  }

  // syncRecordStop reveals the record bar's stop control only while a record is
  // open and a turn is actually in flight — the one cancel path a run has once
  // the composer (and the stop button inside it) is withheld.
  function syncRecordStop() {
    var el = document.getElementById("chat-readonly-stop");
    if (!el) return;
    el.classList.toggle("hidden", !(streaming && !canCompose));
  }

  // showSessionNotFound reports an id that resolves to no session without
  // presenting it as an outage: the pane says so, the rail and the picker stay
  // usable, and the next turn opens a fresh chat.
  function showSessionNotFound() {
    hideEmpty();
    if (messages) {
      messages.innerHTML = "";
      MemoryChatComponents.resetA2UI(messages);
    }
    bubble = null; bubbleHTML = ""; bubbleText = "";
    closeLiveStream();
    clearActiveRailItem();
    updateSessionStart("");
    clearRunControlState();
    clearTodos();
    clearHeaderStatus();
    activeSessionId = "";
    activeSessionKind = "";
    activeSessionOrigin = "";
    activeSessionAgentID = "";
    activeSessionAgentName = "";
    canCompose = true;
    updateChatHeader();
    applyComposing();
    renderQueue();
    var el = document.getElementById("chat-not-found");
    if (el) el.classList.remove("hidden");
  }

  function hideSessionNotFound() {
    var el = document.getElementById("chat-not-found");
    if (el) el.classList.add("hidden");
  }

  // fetchTimeline GETs one session's transcript. It distinguishes an unknown
  // session — a 404, which is not an outage and reports nothing — from a failed
  // read, which is reported and returns undefined. Callers treat null as "no
  // such session".
  async function fetchTimeline(url) {
    try {
      var r = await fetch(url);
      if (r.status === 404) return null;
      if (!r.ok) throw new Error("HTTP " + r.status);
      return await r.json();
    } catch (err) {
      reportError(err, "transcript load failed");
      notify("error", "Could not load transcript: " + err.message);
      return undefined;
    }
  }

  // A run's lifecycle items (run_start / run_end) carry run_status and, on
  // failure, error_message. They render as typed turn boundaries (runMarker in
  // chat-components.js) rather than generic content: run_start carries the
  // model, and run_end distinguishes completed / failed / input-required, with
  // a failed run surfacing its error_message.
  function isFailedRun(status) {
    return status === "failed" || status === "error";
  }

  // isActiveRunStatus reports whether a run status means the run is still in
  // flight (queued, running, or cancelling) rather than stopped (completed,
  // failed, cancelled, skipped, or paused awaiting input).
  function isActiveRunStatus(status) {
    return status === "working" || status === "submitted" || status === "cancelling";
  }

  // attachTurnFooters appends one footer per completed run window, on the last
  // assistant bubble of that run (records are {el, ctx} in render order).
  function attachTurnFooters(records) {
    if (!records || !records.length) return;
    var order = [];
    var last = [];
    for (var i = 0; i < records.length; i++) {
      var idx = order.indexOf(records[i].ctx);
      if (idx === -1) { order.push(records[i].ctx); last.push(records[i]); }
      else { last[idx] = records[i]; }
    }
    for (var j = 0; j < order.length; j++) {
      var ctx = order[j];
      var el = last[j] && last[j].el;
      if (!ctx || !ctx.ended || !el) continue;
      // The footer carries run metadata only. The last assistant turn already
      // has its per-message copy button (enhanceMessage), so a second copy
      // turn action here rendered two identical icons on that bubble.
      el.appendChild(MemoryChatComponents.turnFooter({
        model: ctx.model || currentAgentName(),
        durationMs: ctx.durationMs,
        endTime: ctx.completedAt,
      }));
    }
  }

  // chatDebugEnabled reports whether the transcript's run lifecycle boundary
  // rows ("Run started" / "Run complete") should render. They are a debug
  // affordance, hidden by default (#1381) — the underlying run_start/run_end
  // items still drive the header, working placeholder, cancelation id and turn
  // footers (renderTimeline tracks that state regardless of this flag).
  //
  // Debug mode is deliberately transient — no persisted preference is created:
  //   - `?debug` / `?debug=1` / `?debug=true` on the /chat URL (captured once
  //     at init into `debugParam`, and preserved by updateUrl() across a
  //     resume so the link keeps working — #1416), or
  //   - `window.MemoryChatDebug = true` (console / test harness; read live).
  function chatDebugEnabled() {
    if (window.MemoryChatDebug === true) return true;
    return debugParam;
  }

  // renderTimelineItems renders a raw history payload (conversation or run) —
  // the item vocabulary, sorting, and rendering are shared with the side panel
  // via MemoryChatComponents.renderTimeline; this page supplies the chat-specific
  // flags + hooks (run markers, thinking, run-scope meta, turn footers, the
  // mid-run placeholder) and the DOM-ownership guard. Run boundary rows are
  // debug-gated (chatDebugEnabled), not always on (#1381) — except a failed
  // run_end, whose alert banner is durable in the transcript (#2451).
  function renderTimelineItems(items, pendingApprovals) {
    // Guard: never render history over a live stream THIS page owns. Wiping
    // #chat-messages mid-stream would destroy the in-flight assistant bubble,
    // and appending the same turn beside it would duplicate it. Gated on
    // liveTurn (DOM ownership), not streaming (busy): a page opened on an
    // active run it did NOT start is busy but does not own the DOM, and must
    // keep re-rendering as steps persist.
    if (liveTurn) return;
    MemoryChatComponents.renderTimeline(items, timelineCtx(pendingApprovals), {
      showRunMarkers: chatDebugEnabled(),
      showMeta: sessionIsRun(),
      silent: false,
      // A conversation transcript heads itself with the "Session started" line,
      // so seed that day to avoid a duplicate first divider. A run transcript
      // has no such line (its page header carries the start metadata).
      startedAt: sessionIsRun() ? "" : chatStartedAt,
    });
    if (subagentTrack) subagentTrack.rebuild(items || []);
  }

  // timelineCtx builds the page-local hooks/state for one chat render (see
  // MemoryChatComponents.renderTimeline for the contract).
  function timelineCtx(pendingApprovals) {
    // The viewport is captured before this render empties #chat-messages and
    // restored once the rebuild finishes (see captureScroll/restoreScroll). Held
    // per-render so it can never leak into a different scope's render.
    var scrollSnapshot = null;
    return {
      container: messages,
      badgeCtx: badgeCtx,
      getAgentName: transcriptAgentName,
      // Preserve the mid-run working placeholder across the rebuild so its CSS
      // animation stays continuous. A page opened mid-run re-renders on every
      // persisted step (frequent refresh frames), and recreating the node each
      // time restarts the typing animation at frame 0 — which reads as frozen.
      // Drop every other child instead; the placeholder stays connected to
      // #chat-messages and is NEVER moved or re-inserted here. afterTranscriptRender
      // restores it to the end by moving the rendered rows before it. Keeping
      // only the first also upholds the "exactly one placeholder" invariant.
      begin: function () {
        // Capture BEFORE the wipe: emptying the container clamps its scrollTop
        // to 0, and the per-bubble auto-scroll cannot recover a long transcript
        // (it only fires when already within 90px of the bottom). Restoring in
        // afterRender keeps the user where they were (#1369).
        scrollSnapshot = captureScroll();
        var workingEl = workingPlaceholder();
        var child = messages.firstChild;
        while (child) {
          var next = child.nextSibling;
          if (child !== workingEl) messages.removeChild(child);
          child = next;
        }
        hideEmpty();
      },
      stripContextPreamble: stripContextPreamble,
      isThinkingItem: function (item, content) { return isThinkingMessage(content); },
      addUserMessage: addUserMessage,
      addAssistantMessage: addAssistantMessage,
      toolChip: toolChip,
      renderHistoryQuestion: renderHistoryQuestion,
      renderThinkingBlock: renderThinkingBlock,
      renderApproval: renderApproval,
      pendingApprovals: pendingApprovals,
      attachTurnFooters: attachTurnFooters,
      onNewestRun: function (runId, status, ended) {
        // Remember the newest run so the stop action can cancel it.
        lastTimelineRun = { status: status, ended: ended };
        if (runId) liveRunId = runId;
      },
      afterRender: function (newestRunStatus) {
        afterTimelineRender(pendingApprovals, newestRunStatus);
        // Restore the viewport captured in begin() now that every row is back in
        // the DOM (including the replay tail and working placeholder planted by
        // afterTimelineRender) — otherwise a refresh-driven rebuild leaves the
        // user at the top of the transcript (#1369).
        restoreScroll(scrollSnapshot);
      },
    };
  }

  // The render tail: reconcile the header + working state with the newest run
  // the render found, then finish the transcript render.
  //
  // Header + placeholder reflect the newest run ONLY while it is still active. A
  // stopped or absent run must release any working state carried in from an
  // earlier scope or a stale refresh — otherwise an idle conversation stays
  // stuck "Working…" with a phantom bubble and a busy composer.
  //
  // History alone cannot distinguish a run parked on a decision from one still
  // working: its run_status can still read "working". Prefer the known refresh
  // bucket (falling back to the pending approvals this render carries) so an
  // empty-bucket render cannot clobber the refresh-derived "Waiting on you"
  // header with a bare working state.
  //
  // A run-scope timeline carries no run_start item (runTimelineItems emits
  // message/tool_call plus a synthetic failed run_end only), so an active run's
  // newestRunStatus is empty there — the refresh-derived bucket is the sole
  // authority. Treat an active run (a
  // "running"/"needs_input" bucket, or any run-scope page) as still working and
  // release the stale state only for a conversation scope with no active run;
  // otherwise a live run's header, placeholder, composer and liveRunId would
  // all be torn down by its own refresh.
  function afterTimelineRender(pendingApprovals, newestRunStatus) {
    var pendingCount = pendingApprovals ? pendingApprovals.length : 0;
    var bucket = liveBucket;
    if (bucket !== "needs_input" && pendingCount > 0) bucket = "needs_input";
    liveBucket = bucket;
    var runActive = isRunWorking(newestRunStatus) || bucket === "running" || bucket === "needs_input";
    if (runActive) {
      if (newestRunStatus) liveRunStatus = newestRunStatus;
      renderHeaderStatus(liveRunStatus, bucket, pendingCount, 0);
      // A run parked on a decision still shows the "Waiting on you" header, but
      // it is not working: release the placeholder bubble and the busy composer
      // so the run does not look stuck and the answer path is usable (#1272).
      if (runIsParked()) releaseParkedWorkingState();
    } else if (!sessionIsRun()) {
      releaseWorkingState();
    }

    // Persisted history is on screen: (re-)apply the in-flight replay tail and
    // reflect a still-working run in the composer.
    afterTranscriptRender();
  }

  /* ---------- bubbles ---------- */

  // Inline tool-detail sections (summary / error / input / output) and
  // humanizeToolName live in chat-components.js, shared with the side panel so
  // tool-call rendering stays identical across surfaces. The chip builders
  // (toolChip / setToolStatus / handleToolEvent) live in chat-stream.js.

  /* ---------- tool detail side panel ---------- */

  var toolPanel = { panel: null, backdrop: null };

  function openToolPanel(chip) {
    if (!chip || !document.body) return;
    var p = chip._payload || {};

    var backdrop = document.createElement("div");
    backdrop.className = "fixed inset-0 z-40 bg-black/40";
    backdrop.setAttribute("data-action", "close-tool-panel");

    var panel = document.createElement("div");
    panel.className =
      "memory-tool-panel fixed top-0 right-0 z-50 flex h-full w-full max-w-md flex-col bg-base-100 shadow-2xl transition-transform duration-300 ease-out translate-x-full";

    var badgeClass = p.status === "error" ? "badge-error" : p.status === "running" ? "badge-warning" : "badge-success";
    var badgeLabel = p.status || "ok";

    panel.innerHTML =
      '<div class="flex items-center justify-between gap-3 border-b border-base-content/10 px-5 py-4">' +
      '<div class="flex min-w-0 items-center gap-2">' +
      '<span class="iconify lucide--wrench size-4 text-muted" aria-hidden="true"></span>' +
      '<h3 class="truncate font-mono text-sm font-semibold">' + escapeHTML(p.tool || "tool") + "</h3>" +
      '<span class="badge badge-ghost badge-xs font-normal ' + badgeClass + '">' + escapeHTML(badgeLabel) + "</span>" +
      "</div>" +
      '<button type="button" class="btn btn-circle btn-ghost btn-sm" data-action="close-tool-panel" aria-label="Close">' +
      '<span class="iconify lucide--x size-4.5" aria-hidden="true"></span></button>' +
      "</div>" +
      '<div class="min-h-0 grow overflow-y-auto p-5">' +
      (p.summary ? MemoryChatComponents.summarySection(p.summary) : "") +
      (p.error ? MemoryChatComponents.errorSection(p.error) : "") +
      MemoryChatComponents.rawSection(p.input, p.output) +
      (!p.summary && !p.error && p.input === undefined && p.output === undefined
        ? '<p class="text-muted-faint text-sm">No details yet — the tool is still running.</p>'
        : "") +
      "</div>";

    closeToolPanel(true);
    document.body.appendChild(backdrop);
    document.body.appendChild(panel);
    toolPanel.panel = panel;
    toolPanel.backdrop = backdrop;
    // slide in on the next frame so the transition runs
    requestAnimationFrame(function () {
      panel.classList.remove("translate-x-full");
    });

    var esc = function (ev) {
      if (ev.key === "Escape") closeToolPanel();
    };
    document.addEventListener("keydown", esc);
    panel._esc = esc;
  }

  // detailSection / errorSection / summarySection / rawSection / safeJSON live
  // in chat-components.js — shared with the side panel (see MemoryChatComponents).

  function closeToolPanel(instant) {
    var panel = toolPanel.panel;
    if (!panel) return;
    if (panel._esc) document.removeEventListener("keydown", panel._esc);
    var backdrop = toolPanel.backdrop;
    toolPanel.panel = null;
    toolPanel.backdrop = null;
    if (instant) {
      panel.remove();
      if (backdrop) backdrop.remove();
      return;
    }
    panel.classList.add("translate-x-full");
    setTimeout(function () {
      panel.remove();
      if (backdrop) backdrop.remove();
    }, 300);
  }

  /* ---------- expandable badges (thinking + tool calls) ---------- */

  // The badge builder, its CSS injection, the thinking-block renderer and the
  // live thinking tracker all live in chat-components.js (shared with
  // sidepanel.js and share-agent.js). One instance per page; call sites below
  // keep their local names.
  var thinking = MemoryChatComponents.createThinkingHost({
    badgeCtx: badgeCtx,
    scrollToBottom: scrollToBottom,
  });
  // Live `thinking` SSE events (and the _debugThinking test hook) land here: a
  // new id starts a fresh badge in stream position, `text` appends as a plain
  // delta, `done:true` stops the shimmer.
  var handleThinkingEvent = thinking.handle;
  // History path: an operator message carrying a non-empty function_calls
  // array is the planning monologue, not the final answer — render it as a
  // collapsed thinking badge using raw text (never markdown-rendered).
  // (isThinkingMessage itself lives in chat-stream.js.)
  var renderThinkingBlock = thinking.render;
  var clearThinking = thinking.clear;
  // The stream ended before a segment sent done:true — stop its shimmer so
  // the badge doesn't look stuck, then stop tracking the segments.
  var finalizeThinking = thinking.finalize;

  // onStreamFinish: a completed (or aborted) turn is always re-pulled from
  // history so the transcript ends up showing the persisted run — even when
  // the live stream delivered no text deltas (reasoning-model final answers)
  // and/or the EventSource refresh frame was dropped while streaming (the hub
  // consumes the fingerprint, so it is never re-sent). finalizeThinking first
  // stops any live thinking shimmer; refreshActiveTranscript then replaces the
  // streamed DOM with the authoritative history render. The live status clears
  // (a paused run re-arms it via the next refresh payload) and the parked queue
  // releases in order — but NOT after a mid-turn abort.
  function finishTurn(reason) {
    finalizeThinking();
    // The engine's live turn is over: this page no longer owns the DOM, so the
    // re-render below is allowed (and clears the placeholder via
    // clearHeaderStatus).
    liveTurn = false;
    refreshActiveTranscript();
    clearHeaderStatus();
    liveRunStatus = "";
    // Re-pull the rail so the optimistic "Running" badge clears once the turn
    // ends — the run's run_end item is now in history, so the server's
    // re-derived bucket is authoritative. A brand-new conversation now also
    // subscribes on its meta event, so this is a defence-in-depth refresh that
    // guarantees the row repaints even if that hub frame was dropped while
    // streaming. Fire-and-forget, like the other post-turn refresh calls.
    if (conversationScopeId()) refreshSessionRail();
    // Release the parked queue only after the engine finishes its own teardown
    // (streaming flag, bubble update) — otherwise the fresh turn this starts
    // would be reset by finishStream's remaining lines.
    if (reason !== "aborted") setTimeout(pumpQueue, 0);
  }

  // Test hook: inject a synthetic thinking event straight into the live code
  // path so streaming can be verified in the browser. Harmless in production.
  function debugThinking(payload) {
    var p = payload || {};
    handleThinkingEvent({
      id: p.id,
      role: p.role,
      text: p.text,
      done: p.done,
    });
  }

  // Test hook: inject a synthetic tool event into the live code path so tool
  // chips can be verified in the browser alongside thinking (DOM order).
  // Harmless in production.
  function debugTool(payload) {
    var p = payload || {};
    handleToolEvent({
      tool: p.tool || "tool",
      status: p.status || "running",
      result: p.result,
      error: p.error,
      resultHtml: p.resultHtml,
      id: p.id,
    });
  }

  // Test hook: inject a synthetic live_replay frame through the shared
  // dispatcher so replayed in-flight state (thinking badge / running tool chip)
  // can be verified in the browser without a live reconnect.
  // Test hook: inject a subagent frame through the live track.
  function debugSubagent(payload) {
    if (subagentTrack) subagentTrack.upsert(payload || {});
  }

  function debugReplay(payload) {
    var p = payload || {};
    handleEvent(JSON.stringify({
      type: "live_replay",
      runId: p.runId || "debug",
      frames: Array.isArray(p.frames) ? p.frames : [],
    }));
  }

  // Test hook: open the in-progress assistant bubble directly (mirrors the
  // streaming open path) so DOM-order tests can position badges relative to it.
  // Harmless in production.
  function debugOpenBubble() {
    openAssistantBubble();
  }

  /* ---------- SSE handling ---------- */

  // Tool-result normalization and tool-chip live updates
  // (normalizeStatus / hasFailureSignal / firstError / summarizeOutput /
  // summarizeText / tryParseJSON / classifyTool / handleToolEvent) live in
  // chat-stream.js, shared with the side panel.

  /* ---------- question cards (opencode-style prompt) ---------- */

  // renderQuestion / renderApproval / renderHistoryQuestion live in
  // chat-stream.js (shared with the side panel); they call back into this
  // page's answerQuestion()/postDecision() below.

  // The pane shows one session whatever its kind. These scope helpers keep the
  // answer/decision/resume-poll flows working for both: a run has no run_end
  // items, so "resumed" is detected as transcript growth instead.
  function currentScopeId() { return activeSessionId; }
  function sessionIsRun() { return activeSessionKind === "run"; }
  // conversationScopeId is the id a /api/chat turn threads: the open session
  // when it is a conversation, else "" (a run record and a fresh chat have
  // none).
  function conversationScopeId() {
    return activeSessionKind === "conversation" ? activeSessionId : "";
  }

  // scopeHistoryUrl is the one transcript resolver for every session kind.
  function scopeHistoryUrl(id) {
    return "/api/sessions/" + encodeURIComponent(id) + "/history";
  }

  // urlSessionParam reads the session the workspace should open: the canonical
  // ?s= first, then the legacy ?c= (conversation) and ?run= (run) spellings.
  // openSession rewrites whichever arrived to the canonical form.
  function urlSessionParam() {
    try {
      var p = new URLSearchParams(window.location.search || "");
      return p.get("s") || p.get("c") || p.get("run") || "";
    } catch (e) {
      return "";
    }
  }

  // Re-render the transcript that is currently in the pane after a decision
  // lands or a turn's stream finishes. Guarded two ways: never re-render while
  // THIS page is DOM-owning a live stream (the wipe in renderTimelineItems
  // would destroy the in-flight bubble; gated on liveTurn, not the busy flag),
  // and never stack concurrent refreshes — finishStream already triggers one
  // via onStreamFinish → finishTurn, so the answer/decision paths' explicit
  // calls here collapse into that in-flight fetch instead of double-rendering.
  async function refreshActiveTranscript() {
    if (liveTurn || transcriptRefreshPending) return;
    transcriptRefreshPending = true;
    try {
      await refreshActiveSession();
      // A finished turn may have only just appeared in the transcript (the
      // no-text-delta case) — land the viewport on the newest message.
      scrollToBottom(true);
    } finally {
      transcriptRefreshPending = false;
    }
  }

  // POSTs an answer back to the gateway, then polls the transcript until the
  // resumed run progresses. Memory resumes the run in the background and returns
  // JSON (not an SSE stream), so the assistant's continuation is read back from
  // history rather than streamed live.
  async function answerQuestion(questionId, answerValue) {
    // A parked run (needs_input) reports runStatus "working", and the refresh
    // path may have set the busy flag before this release landed. Answering is
    // exactly how a parked run progresses, so do not bail on `streaming` while
    // the run is parked on a decision (#1272). Only a genuinely live turn
    // (streaming, not parked) blocks a second send.
    if (streaming && !runIsParked()) return false;
    if (!questionId) return false;
    hideEmpty();
    setStreaming(true);
    openAssistantBubble();

    var baseline = await resumeBaseline(currentScopeId());

    var result = await MemoryChatHost.postJSON("/api/chat/questions/" + encodeURIComponent(questionId) + "/respond", { response: answerValue });
    if (!result.ok) {
      // result.network === true is a fetch transport failure; postJSON has
      // already discarded the original error, so mark the rebuilt error
      // explicitly as transient instead of relying on message heuristics.
      if (result.network) {
        var netErr = new Error(result.error || "Failed to fetch");
        netErr.transient = true;
        reportError(netErr, "answer send failed");
      }
      failStream("Could not send answer: " + result.error);
      return false;
    }

    await waitForResume(currentScopeId(), baseline);
    finishStream("done");
    // Re-render the transcript: the answered question becomes a static
    // "Answered" card and the resumed run's continuation appears.
    refreshActiveTranscript();
    return true;
  }

  /* ---------- approval cards ---------- */

  // renderApproval lives in chat-stream.js (shared with the side panel); it
  // calls back into this page's postDecision() below.

  // POSTs an approval decision to the gateway: payload is the respond body
  // ({response, message?}) or null to cancel. The resumed run is polled until
  // it progresses, then the transcript re-renders. Returns true when the
  // decision was recorded (the inline card uses this to re-enable its controls
  // on failure). There is deliberately no `streaming` guard here: the inline
  // approval cards set the streaming flag before calling in (to show the
  // progress bubble), so guarding on it would silently drop every inline
  // decision.
  async function postDecision(questionId, payload) {
    if (!questionId) return false;
    var baseline = await resumeBaseline(currentScopeId());
    var action = payload ? "respond" : "cancel";
    var result = await MemoryChatHost.postJSON("/api/chat/questions/" + encodeURIComponent(questionId) + "/" + action, payload);
    if (!result.ok) {
      // see answerQuestion: result.network is a transient fetch transport failure.
      if (result.network) {
        var netErr = new Error(result.error || "Failed to fetch");
        netErr.transient = true;
        reportError(netErr, "decision send failed");
      }
      failStream("Could not send decision: " + result.error);
      return false;
    }
    await waitForResume(currentScopeId(), baseline);
    finishStream("done");
    // Re-render the transcript so the decided card leaves and the resumed run's
    // continuation appears.
    refreshActiveTranscript();
    return true;
  }

  // resumeBaseline snapshots the conversation's resume-progress watermark: the
  // newest run id in the transcript for a conversation, or the transcript item
  // count for a scheduled run scope (which has no run_end items). null when the
  // history can't be read.
  async function resumeBaseline(id) {
    try {
      var r = await fetch(scopeHistoryUrl(id));
      if (!r.ok) return null;
      var data = await r.json();
      var items = data.items || [];
      if (sessionIsRun()) return items.length;
      var newest = "";
      for (var i = 0; i < items.length; i++) {
        if (items[i] && items[i].run_id) newest = items[i].run_id;
      }
      return newest;
    } catch (e) {
      reportError(e, "resume baseline failed");
      return null;
    }
  }

  // resumeProgressed reports whether a conversation has moved past its baseline
  // watermark: a run other than the baseline's newest run has stopped (completed,
  // failed, cancelled, skipped, or paused on input-required). A still-"working"
  // run does not count — the server emits a run_end for the pre-created resume
  // run the moment an answer lands, and the prior paused run is flipped back to
  // "working" on resume, neither of which is actual progress.
  async function resumeProgressed(id, baseline) {
    if (baseline === null) return false;
    try {
      var r = await fetch(scopeHistoryUrl(id));
      if (!r.ok) return false;
      var data = await r.json();
      var items = data.items || [];
      if (sessionIsRun()) return items.length > baseline;
      var newestEnd = "";
      var newestEndRun = "";
      for (var i = 0; i < items.length; i++) {
        var it = items[i];
        if (!it || it.kind !== "run_end") continue;
        newestEnd = it.run_status || "";
        newestEndRun = it.run_id || "";
      }
      if (!newestEndRun || newestEndRun === baseline) return false;
      return !isActiveRunStatus(newestEnd);
    } catch (e) {
      reportError(e, "resume progress check failed");
      return false;
    }
  }

  // waitForResume polls until the resumed run progresses (conversation scope) or
  // the run transcript grows (run scope) — or a timeout elapses (~60s).
  // Resolves either way: the caller re-renders.
  function waitForResume(id, baseline) {
    return new Promise(function (resolve) {
      var attempts = 0;
      var maxAttempts = 40; // 40 * 1.5s
      var timer = setInterval(function () {
        attempts++;
        resumeProgressed(id, baseline)
          .then(function (progressed) {
            if (progressed || attempts >= maxAttempts) {
              clearInterval(timer);
              resolve();
            }
          })
          .catch(function () {
            if (attempts >= maxAttempts) { clearInterval(timer); resolve(); }
          });
      }, 1500);
    });
  }

  function onSend(ev) {
    ev.preventDefault();
    var text = input ? input.value.trim() : "";
    if (!text) return;
    // A submit while a turn is running parks the message instead of dropping it.
    if (streaming) {
      enqueue(text);
      input.value = "";
      autoGrow();
      input.focus();
      return;
    }
    dispatchMessage(text);
  }

  // startNewChat is the explicit exit from a record (design D4): a run accepts
  // no turn, so the read-only bar offers a fresh chat with the record's own
  // agent instead of letting text silently abandon it.
  function startNewChat() {
    var agentID = activeSessionAgentID;
    resetConversation();
    if (agentID && agentSelect) {
      var opts = Array.prototype.slice.call(agentSelect.options);
      for (var i = 0; i < opts.length; i++) {
        if (opts[i].value === agentID) { agentSelect.value = agentID; break; }
      }
      updateModelWarning();
      updateChatHeader();
    }
    if (input) input.focus();
  }

  // dispatchMessage runs one turn through the shared engine. Returns false when
  // it could not start (so a queue pump can put the message back).
  function dispatchMessage(text) {
    if (!text || streaming) return false;
    // A record accepts no turn: the composer is withheld for it, and this guard
    // also covers the queue pump. Starting a chat is an explicit action.
    if (!canCompose) {
      notify("info", "This session is a record. Start a new chat to send a message.");
      return false;
    }
    var agent = currentAgent();
    if (!agent) {
      notify("error", "Pick an agent first.");
      return false;
    }
    if (input) {
      input.value = "";
      autoGrow();
      input.focus();
    }
    // A fresh chat's first turn starts the session: stamp the line now (the
    // server's meta frame confirms the id moments later) so the first bubble
    // does not get a separate "Today" divider right under it.
    if (!activeSessionId && !chatStartedAt) updateSessionStart(new Date().toISOString());
    addUserMessage(text);
    setStreaming(true); // before the bubble: it shows the typing indicator
    openAssistantBubble();
    streamChat(agent, text);
    return true;
  }

  // dispatchSurfaceAction sends an A2UI surface action as this conversation's
  // next turn. The server frames the message the agent receives, so the page
  // reports the click rather than prose about it. No user bubble is added: the
  // card that was clicked is the visible action, and a reload shows the framed
  // record.
  function dispatchSurfaceAction(surfaceId, action) {
    if (!surfaceId || streaming) return false;
    var agent = currentAgent();
    if (!agent) {
      notify("error", "Pick an agent first.");
      return false;
    }
    // A surface belongs to the conversation that rendered it; the server
    // rejects a surface-action turn that would open a new conversation.
    if (!conversationScopeId()) {
      notify("error", "Open a conversation before answering a card.");
      return false;
    }
    setStreaming(true);
    openAssistantBubble();
    streamChat(agent, "", { surfaceId: surfaceId, action: action });
    return true;
  }

  /* ---------- run-control surfaces (todos, rail, queue, stop) ---------- */

  // --- mount points -------------------------------------------------------
  // Each ensure* creates its mount at runtime when chat.templ does not already
  // provide it, and returns null (never throws) when the surrounding page does
  // not have the anchor it needs.

  function composerWrapper() {
    var l = document.getElementById("chat-log");
    return l ? l.nextElementSibling : null;
  }

  function isAtBottom() {
    if (!log) return true;
    return log.scrollHeight - log.scrollTop - log.clientHeight < 90;
  }

  // captureScroll records the transcript viewport before a full re-render.
  // renderTimelineItems empties #chat-messages, which clamps the scroll
  // container's scrollTop to 0; the per-bubble auto-scroll only re-pins when it
  // is already within 90px of the bottom, so a long rebuilt transcript is left
  // at the very top. Capturing "was the user at the bottom, and where exactly"
  // lets restoreScroll put the viewport back after the rebuild (#1369).
  function captureScroll() {
    if (!log) return null;
    return { bottom: isAtBottom(), top: log.scrollTop };
  }

  // restoreScroll applies a captureScroll snapshot: stay pinned to the bottom
  // (new content keeps auto-scrolling) when the user was already there, else
  // hold the exact reading offset so a refresh never yanks a reader out of
  // position.
  function restoreScroll(snapshot) {
    if (!log || !snapshot) return;
    if (snapshot.bottom) {
      scrollToBottom(true);
      return;
    }
    log.scrollTop = snapshot.top;
  }

  // withAnchoredScroll keeps the transcript pinned to the composer across a
  // height change (todo card expanding, queue growing): if the viewport was at
  // the bottom it stays there, otherwise the reading position is left alone.
  function withAnchoredScroll(fn) {
    var wasBottom = isAtBottom();
    if (typeof fn === "function") fn();
    if (wasBottom) scrollToBottom(true);
  }

  // The queue is a swapped/server-rendered surface (#chat-queue is rendered by
  // chat.templ), so its row controls are delegated at the document level — the
  // same pattern as the tool-panel handlers. Binding on element creation missed
  // the server-rendered mount entirely, leaving "Send next" and remove inert
  // (#1301).
  function onQueueClick(ev) {
    var mount = document.getElementById("chat-queue");
    if (!mount || !ev.target || !mount.contains(ev.target)) return;
    var btn = ev.target.closest("[data-queue-action]");
    if (!btn) return;
    var id = btn.getAttribute("data-queue-id");
    if (btn.getAttribute("data-queue-action") === "send") sendNow(id);
    else removeQueued(id);
  }

  function ensureQueueMount() {
    if (mounts.queue && document.contains(mounts.queue)) return mounts.queue;
    var wrap = composerWrapper();
    if (!wrap) return null;
    var el = document.getElementById("chat-queue");
    if (!el) {
      el = document.createElement("div");
      el.id = "chat-queue";
      el.className = "memory-queue hidden";
      el.setAttribute("aria-live", "polite");
      var form = document.getElementById("chat-form");
      if (form && form.parentNode === wrap) wrap.insertBefore(el, form);
      else wrap.appendChild(el);
    }
    mounts.queue = el;
    return el;
  }

  function ensureTodosMount() {
    if (mounts.todos && document.contains(mounts.todos)) return mounts.todos;
    var msgs = document.getElementById("chat-messages");
    if (!msgs || !msgs.parentNode) return null;
    var el = document.getElementById("chat-todos");
    if (!el) {
      el = document.createElement("div");
      el.id = "chat-todos";
      el.className = "hidden";
      // Collapse state is owned by mount.dataset.expanded (set by the delegated
      // .todo-card-toggle bridge in chat.templ, reapplied by applyTodoCollapse
      // on refresh). No separate listener here — one mechanism owns it.
      msgs.parentNode.insertBefore(el, msgs);
    }
    mounts.todos = el;
    return el;
  }

  function ensureHeaderStatus() {
    if (mounts.status && document.contains(mounts.status)) return mounts.status;
    var el = document.getElementById("chat-run-status");
    if (!el) {
      var h1 = document.querySelector("#chat-root h1");
      var header = (h1 && h1.closest) ? h1.closest('[class*="justify-between"]') : null;
      if (!header) return null;
      el = document.createElement("div");
      el.id = "chat-run-status";
      el.className = "memory-run-status hidden";
      el.setAttribute("role", "status");
      el.setAttribute("aria-live", "polite");
      header.appendChild(el);
    }
    mounts.status = el;
    return el;
  }

  // --- run-control state --------------------------------------------------
  // clearRunControlState drops the live run identity on a scope switch (reset to
  // a fresh chat, or resuming a different conversation) so liveRunId /
  // liveRunStatus / liveBucket can never leak across conversations. (This was
  // the run-state half of the retired bottom dock's clearDock.)
  function clearRunControlState() {
    liveRunId = "";
    liveRunStatus = "";
    liveBucket = "";
  }

  // --- session todo card --------------------------------------------------

  function clearTodos() {
    var el = mounts.todos || document.getElementById("chat-todos");
    if (el) {
      el.innerHTML = "";
      el.classList.add("hidden");
      // Expansion is per-conversation, so a reset drops the remembered choice.
      if (el.dataset) delete el.dataset.expanded;
    }
  }

  function refreshTodos() {
    var el = ensureTodosMount();
    if (!el) return Promise.resolve();
    var convID = conversationScopeId();
    if (!convID) {
      withAnchoredScroll(function () { el.innerHTML = ""; el.classList.add("hidden"); });
      return Promise.resolve();
    }
    return fetch(scopedPath("/partial/chat-todos") + "?c=" + encodeURIComponent(convID))
      .then(function (res) {
        if (!res.ok) throw new Error("HTTP " + res.status);
        return res.text();
      })
      .then(function (html) {
        withAnchoredScroll(function () {
          if (html && html.trim()) {
            var expanded = el.dataset.expanded === "1";
            el.innerHTML = html;
            el.classList.remove("hidden");
            applyTodoCollapse(el, expanded);
          } else {
            el.innerHTML = "";
            el.classList.add("hidden");
          }
        });
      })
      .catch(function (err) {
        console.warn("chat: todo refresh failed (ignored):", err);
      });
  }

  // applyTodoCollapse reapplies the user's expand/collapse choice to the freshly
  // swapped-in todo card. TodoCard renders a plain <button class="todo-card-toggle">
  // whose aria-expanded drives the list's visibility (app.css), so this is the
  // whole mechanism: the delegated click bridge in chat.templ flips the button
  // and records the choice on the mount's data-expanded, and this function is the
  // only writer on refresh — a refresh therefore never re-collapses a card the
  // user expanded. The default (no remembered choice) stays collapsed.
  function applyTodoCollapse(mount, expanded) {
    var toggles = mount.querySelectorAll(".todo-card-toggle");
    for (var i = 0; i < toggles.length; i++) {
      toggles[i].setAttribute("aria-expanded", expanded ? "true" : "false");
    }
  }

  // --- live status + refresh payload --------------------------------------

  // isRunWorking reports whether a refresh `runStatus` means the run is still
  // actively executing (working/submitted/running/cancelling) — as opposed to
  // stopped (completed/failed/cancelled) or paused awaiting input.
  function isRunWorking(status) {
    return status === "working" || status === "submitted" ||
           status === "running" || status === "cancelling";
  }

  // runIsParked reports whether the active run is paused awaiting a human
  // decision (an ask_user question or a tool approval). The refresh reports the
  // "needs_input" bucket while runStatus can still read "working" (the run is
  // alive but parked), so the bucket is the authority; a run_end item may also
  // carry "input-required". A parked run keeps the "Waiting on you" header but
  // must not hold the working placeholder or the busy composer — it waits on
  // the user, so the composer has to be usable (#1272).
  function runIsParked() {
    return liveBucket === "needs_input" || liveRunStatus === "input-required";
  }

  // flushReplay renders the retained in-flight frames through the shared
  // dispatcher. Called after a transcript render (so the frames append after
  // persisted history, not get wiped by it) and on live_replay arrival when
  // history is already on screen. Skipped while THIS page DOM-owns a live
  // /api/chat turn (the live path already owns the in-flight state).
  function flushReplay() {
    if (liveTurn) return;
    if (!replayFrames.length) return;
    // A prior render wiped #chat-messages, orphaning any thinking badges the
    // last flush created — drop their tracking so a re-applied frame re-creates
    // its badge instead of appending to a detached node.
    clearThinking();
    var frames = replayFrames.slice();
    // Consume the buffer: a later history re-render must not re-append these
    // connect-time frames on top of freshly rendered persisted history. An
    // EventSource reconnect re-emits live_replay and repopulates the buffer.
    replayFrames = [];
    for (var i = 0; i < frames.length; i++) {
      handleEvent(JSON.stringify(frames[i]));
    }
  }

  // afterTranscriptRender runs at the end of every persisted-history render:
  // mark the transcript ready, (re-)apply the in-flight replay tail, plant the
  // mid-run working placeholder (AFTER the replay tail so replayed thinking /
  // tool chips render above it), and reflect a still-working run in the
  // composer (stop button / parked sends).
  function afterTranscriptRender() {
    transcriptReady = true;
    flushReplay();
    // Single quiet placeholder for a run already in flight on page open. Gated
    // on liveTurn (DOM ownership), never on streaming: a resumed page is busy
    // but must still show the agent bubble. renderTimelineItems preserved any
    // existing node in place; re-home it to the end WITHOUT moving it — a
    // same-parent move (appendChild) restarts a CSS animation in Chromium, so
    // instead move every sibling rendered after it to before it. The
    // placeholder node is never removed or re-inserted, so .memory-typing
    // keeps animating continuously. When the run is not active no placeholder
    // may survive the render (a run-scope timeline has no run_start/run_end, so
    // it never reaches releaseWorkingState) — drop it here. A parked run
    // (needs_input) is active-but-waiting, not working, so it must not plant or
    // keep the placeholder either (#1272).
    var working = isRunWorking(liveRunStatus) && !runIsParked() && !liveTurn;
    if (working) {
      var workingEl = ensureWorkingPlaceholder();
      if (workingEl && workingEl.parentNode === messages) {
        var n = workingEl.nextSibling;
        while (n) { var nn = n.nextSibling; messages.insertBefore(n, workingEl); n = nn; }
      }
    } else {
      removeWorkingPlaceholder();
    }
    if (working) {
      if (!streaming) setStreaming(true);
    } else if (runIsParked() && streaming) {
      // Parked on a decision: the placeholder is gone above, so drop the busy
      // composer too (the header keeps the "Waiting on you" state).
      setStreaming(false);
    }
  }

  function handleRefreshPayload(m) {
    if (m.runId) liveRunId = m.runId;
    if (m.runStatus) liveRunStatus = m.runStatus;
    if (m.bucket) liveBucket = m.bucket;
    renderHeaderStatus(liveRunStatus, liveBucket, m.pendingApprovals || 0, m.pendingQuestions || 0);
    refreshTodos();
    // The rail's per-row badge needs the server's fresh row attributes, so
    // re-pull it only when the state actually changed.
    var fp = [m.bucket || "", m.runId || "", m.runStatus || "", m.pendingApprovals || 0, m.pendingQuestions || 0].join("|");
    if (fp !== railFingerprint) {
      railFingerprint = fp;
      refreshSessionRail();
    } else {
      applyRailBadges();
    }
  }

  function renderHeaderStatus(status, bucket, pendingApprovals, pendingQuestions) {
    var el = ensureHeaderStatus();
    if (!el) return;
    var pending = (pendingApprovals || 0) + (pendingQuestions || 0);
    var state = "";
    var label = "";
    if (bucket === "needs_input" || status === "input-required") {
      state = "waiting";
      label = pending > 0 ? ("Waiting on you · " + pending) : "Waiting on you";
    } else if (status === "submitted" || status === "working" || status === "running" || status === "cancelling") {
      state = "working";
      label = "Working…";
    } else if (isFailedRun(status)) {
      state = "failed";
      label = "Run failed";
    } else {
      clearHeaderStatus();
      return;
    }
    el.className = "memory-run-status";
    el.setAttribute("data-state", state);
    el.innerHTML =
      '<span class="memory-run-status-dot" aria-hidden="true"></span>' +
      '<span class="memory-run-status-label">' + escapeHTML(label) + "</span>";
  }

  function clearHeaderStatus() {
    // The header stands down exactly when a run stops (or the scope resets):
    // the mid-run placeholder belongs to that same "working" state, so drop it
    // here too — the single teardown point shared by finishTurn,
    // resetConversation, and the non-active branch of renderHeaderStatus.
    removeWorkingPlaceholder();
    var el = mounts.status || document.getElementById("chat-run-status");
    if (!el) return;
    el.className = "memory-run-status hidden";
    el.removeAttribute("data-state");
    el.innerHTML = "";
  }

  // releaseWorkingState drops every trace of a run that is no longer active:
  // the cached run id/status/bucket, the header indicator, the mid-run
  // placeholder bubble, and the busy composer. A page that does not DOM-own a
  // live stream calls this when it (re)opens a scope and whenever a render
  // reports no active newest run, so an idle conversation can never stay stuck
  // "Working…" with a phantom bubble and a disabled composer.
  function releaseWorkingState() {
    liveRunId = "";
    liveRunStatus = "";
    liveBucket = "";
    clearHeaderStatus();
    if (streaming) setStreaming(false);
  }

  // releaseParkedWorkingState drops only the "working" affordances of a run
  // parked on a decision: the mid-run placeholder bubble and the busy composer.
  // Unlike releaseWorkingState it keeps the cached run id/status/bucket and the
  // header, because the run is still alive — the header must keep showing
  // "Waiting on you" (#1272).
  function releaseParkedWorkingState() {
    removeWorkingPlaceholder();
    if (streaming) setStreaming(false);
  }

  // --- mid-run working placeholder ----------------------------------------
  //
  // A page opened while a run is already in flight never enters the live
  // streaming path, so without this it would render persisted history and no
  // agent bubble at all. When the newest run in history is still active,
  // renderTimelineItems plants one placeholder — the same chat-start shell and
  // .memory-typing dots as the live bubble, but with no text and no copy action.
  // It is status, not an answer. Exactly one exists at a time (it carries
  // data-memory-working), and it is removed the moment the live stream takes
  // over (openAssistantBubble), the run stops (clearHeaderStatus), or a
  // re-render no longer reports an active newest run (the wipe in
  // renderTimelineItems).

  function workingPlaceholder() {
    return messages ? messages.querySelector("[data-memory-working]") : null;
  }

  function ensureWorkingPlaceholder(name) {
    if (!messages) return null;
    var existing = workingPlaceholder();
    if (existing) return existing;
    // Same shell as a real assistant turn (plain full-width markdown row) so
    // the placeholder aligns and tints identically.
    var wrap = addAssistantMessage("", name || currentAgentName(), true);
    if (!wrap) return null;
    wrap.setAttribute("data-memory-working", "");
    // Not a message: drop the whole-message copy affordance addAssistantMessage
    // attaches to every assistant bubble.
    var copy = wrap.querySelector(".memory-copy-msg");
    if (copy && copy.parentNode) copy.parentNode.removeChild(copy);
    var body = wrap.querySelector(".memory-md");
    if (body) {
      body.innerHTML = '<span class="memory-typing"><span></span><span></span><span></span></span>';
    }
    return wrap;
  }

  function removeWorkingPlaceholder() {
    if (!messages) return;
    var nodes = messages.querySelectorAll("[data-memory-working]");
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].parentNode) nodes[i].parentNode.removeChild(nodes[i]);
    }
  }

  // --- rail badges --------------------------------------------------------

  // applyRailBadges reads the server-rendered data-bucket /
  // data-pending-approvals / data-pending-questions attributes off each rail row
  // and paints (or updates) one badge per row. Idempotent: an existing badge is
  // reused, so re-running after a re-render never duplicates it, and a row whose
  // state returns to idle has any previously-painted badge cleared.
  function applyRailBadges() {
    var railList = document.getElementById("chat-rail-list");
    if (!railList) return;
    var rows = railList.querySelectorAll(railRowSelector);
    for (var i = 0; i < rows.length; i++) {
      var row = rows[i];
      var bucket = row.getAttribute("data-bucket") || "";
      var pa = parseInt(row.getAttribute("data-pending-approvals") || "0", 10) || 0;
      var pq = parseInt(row.getAttribute("data-pending-questions") || "0", 10) || 0;
      var pending = pa + pq;

      // Optimistic waiting indicator: a just-started turn on the active
      // conversation shows "Running" before the server has flipped the row's
      // bucket off done/empty. It must not clobber needs_input/failed or a row
      // with pending work, and it clears on its own once streaming ends.
      var id = row.getAttribute("data-id") || "";
      var optimisticRunning =
        streaming && id === conversationScopeId() && conversationScopeId() !== "" &&
        bucket !== "needs_input" && bucket !== "failed" && pending === 0;

      var label = optimisticRunning ? "Running" : bucketLabel(bucket);
      var show = pending > 0 || label !== "";

      var badge = row.querySelector("[data-rail-badge], .memory-rail-badge");
      if (!badge) {
        if (!show) continue; // nothing to show — leave the row plain
        badge = document.createElement("span");
        badge.className = "memory-rail-badge";
        badge.setAttribute("data-rail-badge", "");
        badge.setAttribute("aria-hidden", "true");
        // Sit before the trailing chevron so the badge reads as status, not as
        // the row's actionable affordance.
        if (row.lastElementChild) row.insertBefore(badge, row.lastElementChild);
        else row.appendChild(badge);
      }
      if (!show) {
        // Idle/`done` row (or unknown bucket with no pending): clear any badge
        // painted by an earlier pass and hide it.
        badge.className = "memory-rail-badge hidden";
        badge.innerHTML = "";
        badge.title = "";
        continue;
      }
      badge.className = "memory-rail-badge";
      badge.setAttribute("data-bucket", optimisticRunning ? "running" : (bucket || "done"));
      // Build the label span only when there is a label (an unknown bucket with
      // pending work has no label), and never emit a leading separator in the
      // title for that label-less case.
      var html = "";
      if (label !== "") html += '<span class="memory-rail-label">' + escapeHTML(label) + "</span>";
      if (pending > 0) html += '<span class="memory-rail-count">' + pending + "</span>";
      badge.innerHTML = html;
      badge.title = pending > 0 ? (label !== "" ? label + " · " : "") + pending + " pending" : label;
    }
  }

  // bucketLabel maps a run bucket to its human rail-badge label. This MUST stay
  // in lockstep with railBucketLabel in chat_dock.go: `done` (idle) and unknown
  // buckets have no label, so an idle row reads as a plain row with no badge.
  function bucketLabel(bucket) {
    switch (bucket) {
      case "needs_input": return "Needs input";
      case "failed": return "Failed";
      case "running": return "Running";
      default: return "";
    }
  }

  // --- composer queue (client-side, per conversation) ---------------------

  // A staged queue for an unsaved chat must be scoped to the tenancy it was
  // typed in: the old browser-global "__new__" key leaked draft text between
  // projects (#2223). Conversation ids are already project-scoped.
  function newChatQueueKey() {
    var body = document.body;
    var org = (body && body.getAttribute("data-org-id")) || "";
    var project = (body && body.getAttribute("data-project-id")) || "";
    return "new." + encodeURIComponent(org) + "." + encodeURIComponent(project);
  }

  function activeQueueKey() { return conversationScopeId() || newChatQueueKey(); }

  function activeQueue() {
    var k = activeQueueKey();
    if (!queueStore[k]) queueStore[k] = loadQueue(k);
    return queueStore[k];
  }

  function loadQueue(k) {
    var items = [];
    var armed = false;
    try {
      // The retired unscoped new-chat key carries no tenancy and cannot be
      // attributed safely — drop it instead of adopting another project's draft.
      localStorage.removeItem("memory.chat.queue.v1.__new__");
      var raw = localStorage.getItem("memory.chat.queue.v1." + k);
      if (raw) {
        var d = JSON.parse(raw);
        if (d && Array.isArray(d.items)) {
          items = d.items
            .filter(function (x) { return x && typeof x.text === "string" && x.text.trim(); })
            .map(function (x) { return { id: x.id || newQueueId(), text: x.text }; });
        }
        armed = !!(d && d.armed);
      }
    } catch (e) {}
    return { items: items, armed: armed };
  }

  function persistQueue() {
    var k = activeQueueKey();
    var q = queueStore[k];
    if (!q) return;
    try { localStorage.setItem("memory.chat.queue.v1." + k, JSON.stringify(q)); } catch (e) {}
  }

  function newQueueId() {
    return "q" + Date.now().toString(36) + Math.random().toString(36).slice(2, 8);
  }

  // Compact queued-message editor. Caps at 112px to match
  // `.memory-queue-input`'s max-height:7rem — deliberately shorter than the
  // primary composer's 160px cap (chat-stream.js autoGrow), which owns the main
  // input.
  function autoGrowEl(el) {
    if (!el) return;
    el.style.height = "auto";
    el.style.height = Math.min(el.scrollHeight, 112) + "px";
  }

  function enqueueFromInput() {
    if (!input) return;
    var text = input.value.trim();
    if (!text) return;
    enqueue(text);
    input.value = "";
    autoGrow();
    input.focus();
  }

  function enqueue(text) {
    var q = activeQueue();
    q.items.push({ id: newQueueId(), text: text });
    // Only a message parked during a running turn is armed for auto-release;
    // a Cmd/Ctrl+Enter when idle waits for an explicit action.
    if (streaming) q.armed = true;
    persistQueue();
    renderQueue();
    notify("info", "Queued — it will send when this turn finishes.");
  }

  function removeQueued(id) {
    var q = activeQueue();
    for (var i = 0; i < q.items.length; i++) {
      if (q.items[i].id === id) { q.items.splice(i, 1); break; }
    }
    persistQueue();
    renderQueue();
  }

  // sendNow promotes a queued row to the head of the queue ("Send next"). When
  // the composer is idle it sends immediately; while a turn is running the
  // shared engine cannot start a second turn without clobbering the live bubble
  // (steer is deferred by design), so the row is promoted to the head and
  // released the moment the current turn ends — ahead of every other queued row.
  function sendNow(id) {
    var q = activeQueue();
    var idx = -1;
    var item = null;
    for (var i = 0; i < q.items.length; i++) {
      if (q.items[i].id === id) { idx = i; item = q.items[i]; break; }
    }
    if (idx === -1 || !item) return;
    q.items.splice(idx, 1);
    if (!streaming && !sessionIsRun() && canCompose) {
      // The composer is idle, so this is an explicit send of exactly one row.
      // Disarm the queue first: finishTurn's pumpQueue would otherwise treat the
      // turn this starts as the one the remaining rows were parked behind and
      // cascade-send them all. They were queued behind a turn that has already
      // ended, so they stay parked for an explicit action (#1301).
      q.armed = false;
      persistQueue();
      renderQueue();
      if (!dispatchMessage(item.text)) {
        q.items.unshift(item);
        persistQueue();
        renderQueue();
      }
      return;
    }
    q.items.unshift(item);
    q.armed = true;
    persistQueue();
    renderQueue();
    notify("info", "Will send next, as soon as this turn finishes.");
  }

  // pumpQueue releases an armed queue in order, one turn at a time: each
  // finished turn calls back here (finishTurn) and the next message goes out.
  // It refuses to release an unarmed queue so a Cmd/Ctrl+Enter parked while idle
  // is not silently released when a later unrelated turn ends.
  function pumpQueue() {
    if (streaming || sessionIsRun() || !canCompose) return;
    var q = activeQueue();
    if (!q.items.length || !q.armed) return;
    var item = q.items.shift();
    // The last queued row clearing also disarms the queue, so a later idle
    // enqueue is not released by the next turn end.
    if (!q.items.length) q.armed = false;
    persistQueue();
    renderQueue();
    if (!dispatchMessage(item.text)) {
      q.items.unshift(item);
      persistQueue();
      renderQueue();
    }
  }

  // maybeReleaseOnReopen releases an armed queue when a conversation is reopened
  // after its turn already ended off-screen.
  function maybeReleaseOnReopen() {
    if (streaming || sessionIsRun() || !conversationScopeId()) return;
    var q = activeQueue();
    if (!q.items.length || !q.armed) return;
    if (lastTimelineRun && lastTimelineRun.ended) {
      persistQueue();
      pumpQueue();
    }
  }

  function renderQueue() {
    var mount = ensureQueueMount();
    if (!mount) return;
    var q = activeQueue();
    mount.innerHTML = "";
    if (!q.items.length) {
      mount.classList.add("hidden");
      return;
    }
    mount.classList.remove("hidden");
    var head = document.createElement("div");
    head.className = "memory-queue-head";
    head.innerHTML = '<span class="iconify lucide--list-todo size-3.5" aria-hidden="true"></span>';
    var title = document.createElement("span");
    title.textContent = "Queued · " + q.items.length;
    head.appendChild(title);
    mount.appendChild(head);
    var list = document.createElement("div");
    list.className = "memory-queue-list";
    list.setAttribute("role", "list");
    for (var i = 0; i < q.items.length; i++) list.appendChild(queueRow(q.items[i]));
    mount.appendChild(list);
  }

  function queueRow(item) {
    var row = document.createElement("div");
    row.className = "memory-queue-row";
    row.setAttribute("role", "listitem");
    row.setAttribute("data-queue-id", item.id);

    var ta = document.createElement("textarea");
    ta.className = "memory-queue-input";
    ta.rows = 1;
    ta.value = item.text;
    ta.setAttribute("aria-label", "Queued message — edit before sending");
    ta.addEventListener("input", function () {
      item.text = ta.value;
      persistQueue();
      autoGrowEl(ta);
    });
    ta.addEventListener("keydown", function (ev) {
      if (ev.key === "Enter" && !ev.shiftKey) {
        ev.preventDefault();
        sendNow(item.id);
      }
    });

    var send = document.createElement("button");
    send.type = "button";
    send.className = "memory-queue-send";
    send.setAttribute("data-queue-action", "send");
    send.setAttribute("data-queue-id", item.id);
    send.textContent = "Send next";

    var rm = document.createElement("button");
    rm.type = "button";
    rm.className = "memory-queue-remove";
    rm.setAttribute("data-queue-action", "remove");
    rm.setAttribute("data-queue-id", item.id);
    rm.setAttribute("aria-label", "Remove queued message");
    rm.title = "Remove";
    rm.innerHTML = '<span class="iconify lucide--x size-3.5" aria-hidden="true"></span>';

    row.appendChild(ta);
    row.appendChild(send);
    row.appendChild(rm);
    return row;
  }

  // --- stop = real interrupt ---------------------------------------------

  // requestRunCancel POSTs the frozen cancel route and preserves the {"ok":
  // false,"reason":"…"} body (postJSON's {ok,error} contract would drop the
  // reason).
  async function requestRunCancel(runId) {
    try {
      var res = await fetch("/api/chat/runs/" + encodeURIComponent(runId) + "/cancel", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: "{}",
      });
      var data = null;
      try { data = await res.json(); } catch (e) {}
      if (data && data.ok === true) return { ok: true, data: data };
      var reason = (data && (data.reason || data.error)) || ("Gateway error " + res.status);
      return { ok: false, error: reason, network: false };
    } catch (err) {
      return { ok: false, error: err.message, network: true };
    }
  }

  // stopTurn aborts the local stream and cancels the server-side run. It never
  // claims success when no run id could be resolved.
  function stopTurn() {
    var runId = liveRunId;
    if (aborter) aborter.abort();
    if (!runId) {
      notify("info", "Stopped — no active run id, so the server run could not be cancelled.");
      return;
    }
    requestRunCancel(runId).then(function (result) {
      if (!result.ok) {
        notify("error", "Could not cancel the server run: " + result.error);
        return;
      }
      notify("info", "Run cancelled.");
      liveRunStatus = "cancelling";
      renderHeaderStatus("cancelling", liveBucket, 0, 0);
    });
  }

  // The stream engine (streamChat / finishStream / failStream / notify /
  // escapeHTML) lives in chat-stream.js, bound above via MemoryChatStream.

  /* ---------- boot ---------- */
  MemoryChatComponents.ensureBadgeStyle();

  // document-level: close the tool panel via backdrop / X / Escape (survives
  // htmx swaps of #chat-root)
  document.addEventListener("click", function (ev) {
    var t = ev.target.closest("[data-action='close-tool-panel']");
    if (t) closeToolPanel();
  });
  // document-level: the queue rows live under the server-rendered #chat-queue
  // mount, so their controls are delegated too (survives every render/swap).
  document.addEventListener("click", onQueueClick);
  // window-level: re-clamp the session rail width when the viewport shrinks.
  // Registered once here (not in init()) so re-renders of #chat-root never
  // stack duplicate listeners.
  window.addEventListener("resize", railGrip.onWindowResize);

  // hx-boosted navigation swaps #main-content in place and does NOT fire
  // DOMContentLoaded; the swapped #chat-root is a fresh element with no
  // data-ready. Re-init after every swap (init() is idempotent per #chat-root).
  // This file is loaded once from the shell — it must not live in the swapped
  // fragment, where htmx re-executes it in a racy order relative to the swap.
  document.addEventListener("htmx:after:swap", init);

  // Escape leaves bulk-selection mode (#1385). Registered once at boot —
  // selectionMode is module state, so it survives every #chat-root swap.
  document.addEventListener("keydown", function (ev) {
    if (ev.key === "Escape" && selectionMode) exitSelectionMode();
  });

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", init);
  } else {
    init();
  }

  window.MemoryChat = {
    init: init,
    // openSession opens any session id (conversation or run) through the one
    // resolver; exported so the hermetic JS specs can drive a scope switch.
    openSession: openSession,
    _debugThinking: debugThinking,
    _debugTool: debugTool,
    _debugOpenBubble: debugOpenBubble,
    _debugReplay: debugReplay,
    _debugSubagent: debugSubagent,
    refreshSessionRail: refreshSessionRail,
    applyRailBadges: applyRailBadges,
    refreshTodos: refreshTodos,
    renderQueue: renderQueue,
  };
})();
