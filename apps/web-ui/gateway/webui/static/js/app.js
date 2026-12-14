/* Memory web UI — app-level client.
   Handles: agent create/edit/delete dialogs (JSON fetch to /api/agents),
   toast notifications, and the sessions list helpers.
   Event delegation on document so bindings survive HTMX sidebar swaps. */
(function () {
  "use strict";

  /* ---------- scoped API calls ---------- */
  /* Org/project context lives in the URL, not a cookie. Same-origin /api/*
     calls are unscoped paths, so propagate the shell's resolved scope from the
     <body> data attributes. fetch gets headers; EventSource (which cannot set
     headers) gets query params, which the gateway accepts and validates. */
  function resolveApiURL(input) {
    try {
      var raw = typeof input === "string" ? input : (input && input.url) || "";
      if (!raw) return null;
      var u = new URL(raw, window.location.href);
      if (u.origin !== window.location.origin) return null;
      if (u.pathname.indexOf("/api/") !== 0) return null;
      return u;
    } catch (e) {
      return null;
    }
  }

  var scopeProject = document.body
    ? document.body.getAttribute("data-project-id") || ""
    : "";
  var scopeOrg = document.body ? document.body.getAttribute("data-org-id") || "" : "";

  /* Scoped-path helper for URLs built in JS (fetch/htmx targets). Mirrors the
     gateway's link scoping: app paths get the scope base; API/auth/asset/global
     paths and external/fragment URLs are returned unchanged. */
  window.MemoryScope = {
    org: scopeOrg,
    project: scopeProject,
    base: scopeProject
      ? "/o/" + scopeOrg + "/p/" + scopeProject
      : scopeOrg
        ? "/o/" + scopeOrg
        : "",
    path: function (p) {
      if (!p || p.charAt(0) !== "/" || p.charAt(1) === "/") return p;
      if (
        p.indexOf("/o/") === 0 ||
        p.indexOf("/api/") === 0 ||
        p.indexOf("/auth/") === 0 ||
        p.indexOf("/share/") === 0 ||
        p.indexOf("/static/") === 0 ||
        p.indexOf("/assets/") === 0 ||
        p.indexOf("/webhooks/") === 0 ||
        p.indexOf("/internal/") === 0 ||
        p.indexOf("/dev/") === 0 ||
        p.indexOf("/profile") === 0 ||
        p.indexOf("/orgs") === 0 ||
        p.indexOf("/invites") === 0 ||
        p.indexOf("/partial/invite-user-search") === 0
      ) {
        return p;
      }
      return (this.base || "") + p;
    },
  };

  if (scopeProject || scopeOrg) {
    var nativeFetch = window.fetch.bind(window);
    window.fetch = function (input, init) {
      if (resolveApiURL(input)) {
        init = init || {};
        try {
          var headers = new Headers(
            init.headers || (input && input.headers) || undefined
          );
          if (scopeProject) headers.set("X-Project-ID", scopeProject);
          if (scopeOrg) headers.set("X-Org-ID", scopeOrg);
          init.headers = headers;
        } catch (e) {
          /* Headers unavailable: leave the request unscoped. */
        }
      }
      return nativeFetch(input, init);
    };

    var NativeEventSource = window.EventSource;
    if (NativeEventSource) {
      window.EventSource = function (url, config) {
        var u = resolveApiURL(url);
        if (u) {
          if (scopeProject && u.searchParams.get("project_id") === null) {
            u.searchParams.set("project_id", scopeProject);
          }
          if (scopeOrg && u.searchParams.get("org_id") === null) {
            u.searchParams.set("org_id", scopeOrg);
          }
          url = u.toString();
        }
        return new NativeEventSource(url, config);
      };
      window.EventSource.prototype = NativeEventSource.prototype;
    }
  }

  /* ---------- sentry ---------- */
  /* Report an error to Sentry when the browser SDK is active (gated on
     window.Sentry, present only when the loader was injected because a
     Sentry DSN is configured). No-op otherwise. */
  function captureError(err) {
    if (window.Sentry && err) window.Sentry.captureException(err);
  }

  /* True for expected transient memory failures (brief restart / 502-504),
     which must not reach Sentry. Delegates the classification to the shared
     MemoryChatHost helper (chat-host.js is loaded globally in ui.templ on the
     same pages as this file); degrades safely if that script is unavailable. */
  function isTransientError(err) {
    var host = window.MemoryChatHost;
    return !!(host && typeof host.isTransientError === "function" && host.isTransientError(err));
  }

  /* ---------- PWA standalone detection ---------- */
  /* iOS reports installed standalone web apps as (display-mode: fullscreen)
     (WebKit bug 264218) and never matches (display-mode: standalone), so trust
     navigator.standalone first, then the two media queries. Tag <html> so CSS
     and templates can adapt chrome in PWA mode. */
  var standalone =
    window.navigator.standalone === true ||
    window.matchMedia("(display-mode: standalone)").matches ||
    window.matchMedia("(display-mode: fullscreen)").matches;
  if (standalone) document.documentElement.setAttribute("data-standalone", "");

  /* ---------- visual viewport (software keyboard) ---------- */
  /* dvh tracks browser toolbars but not the software keyboard. Publish the
     visual viewport height as --app-vh and flag an open keyboard so CSS can
     shrink the shell and keep bottom-anchored composers visible. */
  (function () {
    var root = document.documentElement;
    function syncViewportHeight() {
      var vv = window.visualViewport;
      /* visualViewport reports CSS pixels *at the current zoom*, so a pinch
         zoom shrinks it exactly like a software keyboard does and would be
         read as one: the shell collapsed and both drawers went blank while
         the page reflowed at every zoom step. Scale back to layout pixels
         before comparing, so zoom leaves --app-vh alone and only a real
         keyboard (a layout-space loss) flags the shell. */
      var h = vv ? vv.height * (vv.scale || 1) : window.innerHeight;
      root.style.setProperty("--app-vh", Math.round(h) + "px");
      var keyboard = !!vv && window.innerHeight - h > 120;
      root.classList.toggle("keyboard-open", keyboard);
    }
    syncViewportHeight();
    if (window.visualViewport) {
      window.visualViewport.addEventListener("resize", syncViewportHeight);
      window.visualViewport.addEventListener("scroll", syncViewportHeight);
    }
    window.addEventListener("resize", syncViewportHeight);
    window.addEventListener("orientationchange", syncViewportHeight);
  })();

  /* ---------- toast ---------- */
  /* Push a toast into the Alpine toast queue (rendered by
     ui.ToastQueueWithProps in the app shell). Alpine owns the queue, dismissal
     timer, countdown progress bar, and hover-to-pause.
     Errors are persistent (duration 0 = no auto-dismiss): the queue renders a
     close button for them. Every other kind auto-dismisses. Mirrors
     toastDurationMs in ui.go. */
  function toastDuration(kind) {
    return kind === "error" ? 0 : 4200;
  }
  function toast(kind, message) {
    var container = document.getElementById("toast-container");
    if (!container || !window.Alpine) return;
    var queue = window.Alpine.$data(container);
    if (queue && queue.add) queue.add({ type: kind, message: message, duration: toastDuration(kind) });
  }

  /* stash a toast across a page reload (CRUD flow) */
  function stashToast(kind, message) {
    try { sessionStorage.setItem("memory-toast", JSON.stringify({ kind: kind, message: message })); } catch (e) {}
  }
  function flushStashedToast() {
    try {
      var raw = sessionStorage.getItem("memory-toast");
      if (!raw) return;
      sessionStorage.removeItem("memory-toast");
      var t = JSON.parse(raw);
      if (t && t.message) toast(t.kind || "info", t.message);
    } catch (e) {}
  }
  document.addEventListener("DOMContentLoaded", flushStashedToast);

  /* Inline-save feedback: the server signals a toast via the HX-Trigger
     response header ("memory-toast"), carrying {kind, message} as the event
     detail. Delegated on document.body so it survives HTMX swaps. */
  document.body.addEventListener("memory-toast", function (evt) {
    var d = evt.detail || {};
    if (d.message) toast(d.kind || "info", d.message);
  });

  /* Provider/model test results: the server signals an alert modal via the
     HX-Trigger response header ("memory-alert"), carrying {kind, title, message}
     as the event detail. A modal keeps long provider replies readable and
     dismissible (a toast auto-dismisses). Delegated on document.body so it
     survives HTMX swaps. */
  document.body.addEventListener("memory-alert", function (evt) {
    var d = evt.detail || {};
    alertModal(d.kind || "info", d.title, d.message);
  });

  /* ---------- agent form dialog ---------- */

  function el(id) { return document.getElementById(id); }

  function formDialog() { return el("agent-form-modal"); }
  function deleteDialog() { return el("delete-confirm-modal"); }

  function closeFormDialog() { var d = formDialog(); if (d) d.close(); }
  function closeDeleteDialog() { var d = deleteDialog(); if (d) d.close(); }

  function setFormBusy(busy) {
    var btn = el("agent-form-submit");
    if (!btn) return;
    btn.classList.toggle("loading", busy);
    btn.disabled = busy;
  }

  /* Sync a go-daisy IconPicker to a value. The bundled runtime only syncs on
     user clicks, so hydration from an agent payload must mirror its commit():
     write the hidden input, refresh the trigger label/glyph, and mark the tile
     selected. No-op when the picker is absent (other pages reuse this file). */
  function setIconPickerValue(id, value) {
    var input = el(id);
    if (!input) return;
    var root = input.closest("[data-gd-icon-picker]");
    if (!root) return;
    var v = value || "";
    input.value = v;
    var panel = root.querySelector("[data-gd-icon-panel]");
    var option = null;
    var opts = panel ? panel.querySelectorAll("[data-gd-icon-option]") : [];
    for (var i = 0; i < opts.length; i++) {
      if ((opts[i].getAttribute("data-gd-icon-value") || "") === v) { option = opts[i]; break; }
    }
    var defaultVal = root.getAttribute("data-gd-icon-picker-default-value") || "";
    var isDefault = v === defaultVal;
    var labelEl = root.querySelector("[data-gd-icon-label]");
    if (labelEl) {
      labelEl.textContent = option
        ? option.getAttribute("data-gd-icon-label")
        : root.getAttribute("data-gd-icon-picker-default-label") || "";
      /* Pin `text-base-content/50` — NOT the muted-scale `text-muted`. This
         mirror must toggle the SAME class go-daisy's own server render
         (icon-picker.templ) and runtime commit (go-daisy-icon-picker.js) apply,
         or the remove here targets a class that is never present and the label
         stays dimmed after a non-default selection. */
      labelEl.classList.toggle("text-base-content/50", isDefault);
    }
    var glyphEl = root.querySelector("[data-gd-icon-glyph]");
    if (glyphEl) {
      var glyph = option
        ? option.getAttribute("data-gd-icon-class")
        : root.getAttribute("data-gd-icon-picker-default-class") || "";
      while (glyphEl.firstChild) glyphEl.removeChild(glyphEl.firstChild);
      var span = document.createElement("span");
      span.className = "iconify size-5 " + glyph;
      span.setAttribute("aria-hidden", "true");
      glyphEl.appendChild(span);
    }
    for (var j = 0; j < opts.length; j++) {
      var active = (opts[j].getAttribute("data-gd-icon-value") || "") === v;
      opts[j].setAttribute("aria-selected", active ? "true" : "false");
      opts[j].setAttribute("tabindex", active ? "0" : "-1");
    }
    if (panel) {
      var reset = panel.querySelector("[data-gd-icon-reset]");
      if (reset) reset.style.display = isDefault ? "none" : "";
    }
  }

  /* Sync a go-daisy ColorPicker's native swatch to its text value (the text
     input is the real form control; hydration sets both). */
  function setColorPickerValue(id, value) {
    var input = el(id);
    if (!input) return;
    var v = value || "";
    input.value = v;
    var root = input.closest("[data-gd-color-picker]");
    var swatch = root ? root.querySelector("[data-gd-color-swatch]") : null;
    if (!swatch) return;
    var h = v.trim();
    if (/^#[0-9a-fA-F]{3}$/.test(h)) h = "#" + h[1] + h[1] + h[2] + h[2] + h[3] + h[3];
    else if (/^#[0-9a-fA-F]{8}$/.test(h)) h = h.slice(0, 7);
    if (/^#[0-9a-fA-F]{6}$/.test(h)) swatch.value = h;
  }

  /* The agent's stored short description, hydrated when editing and echoed back
     on save. The dialog has no description field; carrying the value keeps an
     edit from clearing a description set on the agent's General settings form
     (the write is a full PUT). */
  var agentDialogDescription = "";

  /* Tools and skills are configured on the agent's settings subpages, not in
     this dialog (#1305), but the save is a full PUT: carry the stored lists so
     editing name/prompt here never clears settings made elsewhere. A create
     starts from the server defaults (empty whitelists). */
  var agentDialogTools = [];
  var agentDialogSkills = [];

  /* open with an agent id, or "" for create */
  function openAgentForm(id) {
    var d = formDialog();
    if (!d) return;
    var form = el("agent-form");
    form.reset();
    agentDialogDescription = "";
    agentDialogTools = [];
    agentDialogSkills = [];
    resetDelegationTargets();
    setIconPickerValue("agent-icon", "");
    setColorPickerValue("agent-color", "");
    el("agent-id").value = id || "";
    el("agent-form-title").textContent = id ? "Edit agent" : "New agent";
    el("agent-form-subtitle").textContent = id
      ? "Adjust the persona or brain — Memory applies it live."
      : "Define a persona and a brain.";
    el("agent-form-submit").textContent = id ? "Save changes" : "Create agent";
    setFormBusy(false);

    if (id) {
      // hydrate from the full definition
      fetch("/api/agents/" + encodeURIComponent(id), { headers: { "Accept": "application/json" } })
        .then(function (r) {
          if (!r.ok) throw new Error("HTTP " + r.status);
          return r.json();
        })
        .then(function (a) {
          if (!a || !a.name) throw new Error("bad agent payload");
          el("agent-name").value = a.name || "";
          agentDialogDescription = a.description || "";
          el("agent-prompt").value = a.systemPrompt || "";
          setIconPickerValue("agent-icon", a.uiConfig && a.uiConfig.icon);
          setColorPickerValue("agent-color", a.uiConfig && a.uiConfig.color);
          setModelValue((a.model && a.model.name) || "");
          el("agent-temperature").value = a.model && a.model.temperature != null ? a.model.temperature : "";
          el("agent-max-tokens").value = a.model && a.model.maxTokens ? a.model.maxTokens : "";
          agentDialogTools = Array.isArray(a.tools) ? a.tools.slice() : [];
          agentDialogSkills = Array.isArray(a.skills) ? a.skills.slice() : [];
          hydrateDelegation(a);
        })
        .catch(function (err) {
          if (isTransientError(err)) {
            console.warn("app: agent load failed (transient, not reported):", err);
          } else {
            captureError(err);
          }
          toast("error", "Could not load agent: " + (err && err.message ? err.message : "unknown error"));
          closeFormDialog();
        });
    }
    syncDelegationUI();
    d.showModal();
  }

  /* preselect a model in the catalog dropdown; if the agent's model is no
     longer in the catalog, keep it as a synthetic "current" option so the
     value round-trips unchanged on save. */
  function setModelValue(name) {
    var sel = el("agent-model");
    if (!sel || !name) return;
    var existing = false;
    for (var i = 0; i < sel.options.length; i++) {
      if (sel.options[i].value === name) { existing = true; break; }
    }
    if (existing) {
      sel.value = name;
      return;
    }
    var opt = document.createElement("option");
    opt.value = name;
    opt.textContent = name + " (current)";
    sel.appendChild(opt);
    sel.value = name;
  }

  /* ---------- delegation ---------- */

  /* clear the target picker for a fresh open: uncheck, re-enable, and
     un-hide every target (an earlier edit may have hidden the self row). */
  function resetDelegationTargets() {
    var cbs = document.querySelectorAll('input[name="delegation-target"]');
    for (var i = 0; i < cbs.length; i++) {
      cbs[i].checked = false;
      cbs[i].disabled = false;
      var lbl = cbs[i].closest("label");
      if (lbl) lbl.classList.remove("hidden");
    }
    var emptyNote = el("agent-delegation-empty");
    if (emptyNote) emptyNote.classList.toggle("hidden", cbs.length > 0);
  }

  /* hydrate the delegation toggle + target checkboxes from the agent def.
     The agent being edited never appears in its own target list. */
  function hydrateDelegation(a) {
    var toggle = el("agent-delegation-enabled");
    if (!toggle) return;
    var del = a.delegation;
    var targets = (del && Array.isArray(del.targets)) ? del.targets : [];
    toggle.checked = !!(del && del.enabled);
    var cbs = document.querySelectorAll('input[name="delegation-target"]');
    var visible = 0;
    for (var i = 0; i < cbs.length; i++) {
      var cb = cbs[i];
      if (cb.value === a.name) {
        var lbl = cb.closest("label");
        if (lbl) lbl.classList.add("hidden");
        cb.checked = false;
        continue;
      }
      cb.checked = targets.indexOf(cb.value) !== -1;
      visible++;
    }
    var emptyNote = el("agent-delegation-empty");
    if (emptyNote) emptyNote.classList.toggle("hidden", visible > 0);
    syncDelegationUI();
  }

  /* when the toggle is off, dim + disable the target picker so its values
     are clearly ignored; submit only reads it while the toggle is on. */
  function syncDelegationUI() {
    var toggle = el("agent-delegation-enabled");
    var targets = el("agent-delegation-targets");
    if (!toggle || !targets) return;
    var on = toggle.checked;
    targets.classList.toggle("opacity-50", !on);
    var cbs = targets.querySelectorAll('input[name="delegation-target"]');
    for (var i = 0; i < cbs.length; i++) cbs[i].disabled = !on;
  }

  function submitAgentForm(ev) {
    ev.preventDefault();
    var id = el("agent-id").value;
    var name = el("agent-name").value.trim();
    if (!name) { el("agent-name").focus(); return; }
    var modelName = el("agent-model").value.trim();
    var temp = parseFloat(el("agent-temperature").value);
    var maxTok = parseInt(el("agent-max-tokens").value, 10);

    var body = {
      name: name,
      description: agentDialogDescription,
      systemPrompt: el("agent-prompt").value,
      tools: agentDialogTools.slice(),
    };
    // Appearance: always send the uiConfig blob (an empty {} clears any prior
    // appearance), carrying only the values that are set.
    var iconValue = el("agent-icon") ? el("agent-icon").value.trim() : "";
    var colorValue = el("agent-color") ? el("agent-color").value.trim() : "";
    body.uiConfig = {};
    if (iconValue) body.uiConfig.icon = iconValue;
    if (colorValue) body.uiConfig.color = colorValue;
    // Carry the stored skills back so this dialog's save never clears a
    // selection made on the agent's Skills settings subpage (full PUT).
    body.skills = agentDialogSkills.slice();
    if (modelName) {
      body.model = {
        name: modelName,
        temperature: isFinite(temp) ? temp : 0.7,
        maxTokens: isFinite(maxTok) && maxTok > 0 ? maxTok : 4096,
      };
    }
    var delToggle = el("agent-delegation-enabled");
    if (delToggle && delToggle.checked) {
      var targets = [];
      var cbs = document.querySelectorAll('input[name="delegation-target"]:checked');
      for (var i = 0; i < cbs.length; i++) targets.push(cbs[i].value);
      if (!targets.length) {
        toast("error", "Pick at least one agent to delegate to, or turn off delegation.");
        return;
      }
      body.delegation = { enabled: true, targets: targets };
    }

    setFormBusy(true);
    var url = "/api/agents" + (id ? "/" + encodeURIComponent(id) : "");
    var method = id ? "PUT" : "POST";
    fetch(url, {
      method: method,
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    })
      .then(function (r) {
        if (r.status === 204) return null;
        return r.json().catch(function () { return null; }).then(function (j) {
          if (!r.ok) {
            var e = new Error((j && (j.error || j.message)) || "HTTP " + r.status);
            e.status = r.status;
            throw e;
          }
          return j;
        });
      })
      .then(function () {
        stashToast("success", id ? "Agent updated" : "Agent created");
        window.location.reload();
      })
      .catch(function (err) {
        setFormBusy(false);
        if (isTransientError(err)) {
          console.warn("app: agent save failed (transient, not reported):", err);
        } else {
          captureError(err);
        }
        toast("error", "Save failed: " + ((err && err.message) || String(err)));
      });
  }

  /* ---------- delete confirm dialog ---------- */
  var deleteTargetID = "";

  function openDeleteConfirm(id, name) {
    var d = deleteDialog();
    if (!d) return;
    deleteTargetID = id;
    el("delete-agent-name").textContent = name;
    d.showModal();
  }

  function confirmDelete() {
    if (!deleteTargetID) return;
    var btn = el("delete-agent-go");
    btn.classList.add("loading");
    btn.disabled = true;
    fetch("/api/agents/" + encodeURIComponent(deleteTargetID), { method: "DELETE" })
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
        stashToast("success", "Agent deleted");
        window.location.reload();
      })
      .catch(function (err) {
        btn.classList.remove("loading");
        btn.disabled = false;
        if (isTransientError(err)) {
          console.warn("app: agent delete failed (transient, not reported):", err);
        } else {
          captureError(err);
        }
        toast("error", "Delete failed: " + ((err && err.message) || String(err)));
      });
  }

  /* ---------- wire up (delegated, idempotent) ---------- */
  document.addEventListener("click", function (ev) {
    var btn = ev.target.closest("[data-action]");
    if (!btn) return;
    switch (btn.getAttribute("data-action")) {
      case "open-agent-form":
        openAgentForm(btn.getAttribute("data-id") || "");
        break;
      case "close-agent-form":
        closeFormDialog();
        break;
      case "open-delete-confirm":
        openDeleteConfirm(btn.getAttribute("data-id") || "", btn.getAttribute("data-name") || "this agent");
        break;
      case "close-delete-confirm":
        closeDeleteDialog();
        break;
    }
  });

  document.addEventListener("click", function (ev) {
    // Whole-row/card links: table rows and agent cards carry data-href, so a
    // tap anywhere on them navigates (agents cards open chat). Clicks on
    // interactive controls (the name link, Run now button, the enable switch,
    // etc.) keep their own behaviour.
    var row = ev.target.closest("[data-href]");
    if (!row) return;
    if (ev.target.closest("a, button, input, label, select, textarea, form")) return;
    window.location.href = row.getAttribute("data-href");
  });

  document.addEventListener("submit", function (ev) {
    // `.matches("#agent-form")` uses the id *attribute*, not the shadowed
    // `.id` property — the form's <input name="id"> shadows `form.id` in the
    // browser, so `ev.target.id === "agent-form"` would never match.
    if (ev.target && ev.target.matches && ev.target.matches("#agent-form")) submitAgentForm(ev);
  });

  document.addEventListener("change", function (ev) {
    if (ev.target && ev.target.id === "agent-delegation-enabled") syncDelegationUI();
  });

  document.addEventListener("click", function (ev) {
    if (ev.target && ev.target.id === "delete-agent-go") confirmDelete();
  });

  /* ---------- auto-grow textareas + long-text character counter ---------- */
  /* Any textarea with data-autogrow starts as a small multi-line box and grows
     to fit its content, capped by its CSS max-height (overflow scrolls past the
     cap). Mirrors the chat composer's auto-grow for free-form string fields
     (e.g. object properties that can hold long text). Delegated on document so
     it survives HTMX swaps, and re-run after swaps below. */
  function autogrow(el) {
    if (!el) return;
    // Preserve a height the user dragged the resize handle to (long-text fields
    // are resize-y): capture it before we reset the inline height.
    var floor = el.dataset.userResized === "1" ? Math.round(el.getBoundingClientRect().height) : 0;
    el.style.height = "auto";
    var max = 0;
    try { max = parseInt(getComputedStyle(el).maxHeight, 10) || 0; } catch (e) {}
    var h = el.scrollHeight;
    if (max > 0 && h > max) h = max;
    if (floor > h) h = floor;
    el.style.height = h + "px";
  }

  function autogrowAll(root) {
    (root || document).querySelectorAll("textarea[data-autogrow]").forEach(autogrow);
  }

  /* The live character count lives in the field's [data-char-counter] wrapper,
     written into its [data-char-count-value] element. Comma-grouped to match the
     server-rendered initial value. */
  function charCountText(n) {
    var s = String(n).replace(/\B(?=(\d{3})+(?!\d))/g, ",");
    return s + (n === 1 ? " character" : " characters");
  }

  function updateCharCount(el) {
    if (!el) return;
    var wrap = el.closest && el.closest("[data-char-counter]");
    if (!wrap) return;
    var out = wrap.querySelector("[data-char-count-value]");
    if (out) out.textContent = charCountText(Array.from(el.value).length);
  }

  function charCountAll(root) {
    (root || document).querySelectorAll("textarea[data-autogrow]").forEach(updateCharCount);
  }

  document.addEventListener("input", function (ev) {
    var t = ev.target;
    if (t && t.matches && t.matches("textarea[data-autogrow]")) {
      autogrow(t);
      updateCharCount(t);
    }
  });

  /* Remember manual resize-y drags so a later keystroke's autogrow does not
     snap the box back down to the content height. */
  document.addEventListener("pointerdown", function (ev) {
    var t = ev.target;
    if (t && t.matches && t.matches("textarea[data-autogrow]")) {
      t.dataset.resizeStart = Math.round(t.getBoundingClientRect().height);
    }
  }, true);
  document.addEventListener("pointerup", function (ev) {
    var t = ev.target;
    if (!t || !t.matches || !t.matches("textarea[data-autogrow]")) return;
    var start = parseInt(t.dataset.resizeStart, 10);
    if (!isNaN(start) && Math.abs(Math.round(t.getBoundingClientRect().height) - start) > 4) {
      t.dataset.userResized = "1";
    }
  }, true);

  document.addEventListener("DOMContentLoaded", function () {
    autogrowAll();
    charCountAll();
  });

  /* Boosted client-side navigation swaps #main-content without firing
     DOMContentLoaded, so re-initialise auto-grow and counters after every swap. */
  document.addEventListener("htmx:after:swap", function () {
    autogrowAll();
    charCountAll();
  });

  /* ---------- fold/unfold the empty property rows ---------- */
  /* [data-empties-toggle="<id>"] unfolds every [data-empty] row inside #<id>
     (the Key facts table, the rail's property list, the object preview's
     property panels). The server ships those rows folded — with the `hidden`
     utility class where a class can carry it, or an inline display:none in the
     shared table row — so the default state needs no script and cannot flash;
     the control only ever adds rows. The label, the glyph and aria-pressed all
     come from the button's data-* attributes, so the markup stays the single
     source of the copy. Delegated on document so it survives HTMX swaps. */
  document.addEventListener("click", function (ev) {
    var btn = ev.target && ev.target.closest ? ev.target.closest("[data-empties-toggle]") : null;
    if (!btn) return;
    var scope = document.getElementById(btn.getAttribute("data-empties-toggle") || "");
    if (!scope) return;
    var show = btn.getAttribute("aria-pressed") !== "true";
    var label = btn.getAttribute(show ? "data-label-hide" : "data-label-show") || "";
    btn.setAttribute("aria-pressed", show ? "true" : "false");
    if (label) {
      btn.setAttribute("aria-label", label);
      btn.setAttribute("title", label);
    }
    var icon = btn.querySelector(".iconify");
    if (icon) {
      icon.classList.toggle("lucide--eye", !show);
      icon.classList.toggle("lucide--eye-off", show);
    }
    var text = btn.querySelector("[data-empties-label]");
    if (text && label) text.textContent = label;
    scope.querySelectorAll("[data-empty]").forEach(function (row) {
      row.classList.toggle("hidden", !show);
      row.style.display = show ? "" : "none";
    });
  });

  /* ---------- schema editor + derive dialogs (delegated) ---------- */
  /* Native <dialog> open/close driven by data attributes, so the markup needs
     no inline handlers and the behaviour survives HTMX swaps (the listeners
     live on document). A dialog can be opened from inside a menu (a go-daisy
     popover or a CSS dropdown), so close any open popover and drop focus
     first: otherwise the menu lingers behind the modal, and native focus
     restoration on close would return focus into it and reopen it. */
  document.addEventListener("click", function (ev) {
    var opener = ev.target.closest("[data-dialog-open]");
    if (opener) {
      ev.preventDefault();
      if (window.goDaisy && window.goDaisy.popover && typeof window.goDaisy.popover.closeAll === "function") {
        window.goDaisy.popover.closeAll();
      }
      var active = document.activeElement;
      if (active && typeof active.blur === "function") active.blur();
      var dlg = document.getElementById(opener.getAttribute("data-dialog-open"));
      if (!dlg) return;
      if (typeof dlg.showModal === "function") dlg.showModal();
      else dlg.setAttribute("open", "");
      return;
    }
    var closer = ev.target.closest("[data-dialog-close]");
    if (closer) {
      ev.preventDefault();
      var owner = closer.closest("dialog");
      if (owner) owner.close();
    }
  });

  /* Object-type editor: append a property row cloned from the named <template>
     and remove the row a remove button belongs to. */
  document.addEventListener("click", function (ev) {
    var add = ev.target.closest("[data-add-property]");
    if (add) {
      ev.preventDefault();
      var tpl = document.getElementById(add.getAttribute("data-add-property"));
      var body = document.getElementById(add.getAttribute("data-property-rows"));
      if (!tpl || !body || !tpl.content) return;
      var row = tpl.content.firstElementChild.cloneNode(true);
      body.appendChild(row);
      var empty = document.getElementById("property-empty");
      if (empty) empty.remove();
      var first = row.querySelector('input[name="property_name"]');
      if (first) first.focus();
      return;
    }
    var rm = ev.target.closest("[data-remove-property]");
    if (rm) {
      ev.preventDefault();
      var target = rm.closest(".property-row");
      if (target) target.remove();
    }
  });

  /* Blueprint-derived edit gate: a form carrying data-requires-confirm opens
     the named <dialog> instead of submitting. Confirming re-submits exactly
     once; dismissing leaves the edited values untouched (nothing is posted). */
  document.addEventListener("submit", function (ev) {
    var form = ev.target;
    if (!form || !form.getAttribute || !form.getAttribute("data-requires-confirm")) return;
    if (form.dataset.confirmed === "1") { form.dataset.confirmed = ""; return; }
    var dlg = document.getElementById(form.getAttribute("data-requires-confirm"));
    if (!dlg) return;
    ev.preventDefault();
    ev.stopImmediatePropagation();
    if (typeof dlg.showModal === "function") dlg.showModal();
  }, true);

  document.addEventListener("close", function (ev) {
    var dlg = ev.target;
    if (!dlg || dlg.tagName !== "DIALOG") return;
    var form = document.querySelector('form[data-requires-confirm="' + dlg.id + '"]');
    if (form && dlg.returnValue === "confirm") {
      form.dataset.confirmed = "1";
      if (typeof form.requestSubmit === "function") form.requestSubmit();
      else form.submit();
    }
    dlg.returnValue = "";
  }, true);

  /*
   * openDialog opens a native <dialog> by id. No-op when the element is missing
   * or is not a dialog (or is already open). Single entry point for every
   * dialog-opening call site: templ handlers with a literal id call
   * MemoryApp.openDialog, and templ inline row-dialog handlers call the
   * window.openDialogByID global (both delegate here).
   */
  function openDialog(id) {
    var d = id && document.getElementById(id);
    if (!d || typeof d.showModal !== "function" || d.open) return;
    d.showModal();
  }

  /*
   * openDialogByID opens a dialog whose id is computed at render time, matching
   * the row-dialog convention: openDialogByID("backup-delete-" + id). Exposed
   * as window.openDialogByID (below) for the templ inline row-dialog handlers
   * that cannot call openDialog with a literal id.
   */
  function openDialogByID(id) {
    openDialog(id);
  }

  /*
   * openAutoOpenDialogs opens every dialog marked with
   * data-dialog-autoopen. Called on load and after htmx swaps (components
   * .DialogAutoOpen replaces the per-page showModal() IIFEs that used to
   * re-open a dialog after a mutation swapped it in).
   */
  function openAutoOpenDialogs(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var dialogs = scope.querySelectorAll("dialog[data-dialog-autoopen]");
    for (var i = 0; i < dialogs.length; i++) openDialog(dialogs[i].id);
  }

  document.addEventListener("DOMContentLoaded", function () { openAutoOpenDialogs(document); });
  /* htmx dispatches htmx:after:swap on the swap SOURCE element (the element
     that carried hx-get/hx-post), which usually does NOT contain the swapped-in
     markup — a button targeting a sibling container is the common shape. Scoping
     the scan to ev.target therefore missed every lazily-fetched dialog (the
     extraction merge preview inserted into its sibling #merge-preview-target-*
     div stayed closed). Scan the whole document instead: openDialog is a no-op
     for dialogs that are already open. */
  document.addEventListener("htmx:after:swap", function () { openAutoOpenDialogs(document); });

  /*
   * alertModal fills and opens the shell's #memory-alert-modal
   * (components.AlertModal) with a provider/model test outcome. The banner tone
   * class and icon are driven by kind; title and message are written with
   * textContent because provider replies are untrusted and must never be parsed
   * as markup. No-op when the modal is absent (the shell always renders it, but
   * app.js is shared with pages/tests that may not).
   */
  function alertModal(kind, title, message) {
    var dialog = el("memory-alert-modal");
    if (!dialog || typeof dialog.showModal !== "function") return;
    var tones = {
      success: { cls: "alert-success", glyph: "lucide--check-circle" },
      error: { cls: "alert-error", glyph: "lucide--circle-alert" },
      warning: { cls: "alert-warning", glyph: "lucide--alert-triangle" },
    };
    var tone = tones[kind] || { cls: "alert-info", glyph: "lucide--info" };
    var banner = el("memory-alert-banner");
    var icon = el("memory-alert-icon");
    var titleEl = el("memory-alert-title");
    var messageEl = el("memory-alert-message");
    if (banner) banner.className = "alert " + tone.cls + " items-start gap-3";
    if (icon) icon.className = "iconify " + tone.glyph + " size-5 shrink-0";
    if (titleEl) titleEl.textContent = title || "Test result";
    if (messageEl) messageEl.textContent = message || "";
    if (!dialog.open) dialog.showModal();
  }

  /* Kanban board drag = the existing board action that matches the move. Every
     card is draggable; a valid (fromStatus, targetLane) pair maps to one of the
     backend's work-path transitions. Invalid pairs are rejected in the UI with
     no request. Delegated on document so it survives htmx swaps. */
  var boardDrag = null;

  // boardStatusDefaults mirrors the built-in work-path statuses. A project that
  // configures custom ones (e.g. todo/doing) renders them into
  // #work-board[data-board-status-map], which boardStatusMap() reads.
  var boardStatusDefaults = {
    ready: "ready",
    inProgress: "in_progress",
    review: "review",
    revision: "revision",
    blocked: "blocked",
    cancelled: "cancelled",
    done: "done",
  };

  // boardStatusMap reads the board's configured work-path status mapping from
  // the #work-board swap region, falling back to the built-in statuses when the
  // attribute is absent or malformed. Read per gesture so it tracks re-renders.
  function boardStatusMap() {
    var board = document.getElementById("work-board");
    var raw = board && board.getAttribute("data-board-status-map");
    if (!raw) return boardStatusDefaults;
    try {
      var parsed = JSON.parse(raw);
      var map = {};
      for (var key in boardStatusDefaults) {
        map[key] = parsed[key] || boardStatusDefaults[key];
      }
      return map;
    } catch (e) {
      return boardStatusDefaults;
    }
  }

  /* boardMoveAction maps a drag (from status -> target lane) to the board action
     that implements it, or "" when the pair is not a move at all. Statuses
     resolve through the board's configured work-path mapping (sm), so a
     custom-mapped board exposes the same transitions as the default one:
       blocked   -> ready     execute/retry  POST .../retry
       review    -> done      approve        POST .../approve
       *         -> cancelled cancel         POST .../cancel   (not from done)
       *         -> blocked   plain status write: blocked is a failure lane, not
                                a human cancel (issue #1816)
       review    -> revision  request changes: needs feedback, so open the item
                              action dialog rather than firing a blind POST.
     Every other lane pair is a plain status change ("status"): the lanes are
     rendered from the compiled schema, and the exact-status endpoint validates
     them against the item's type. This is what makes a custom-status board
     draggable — before, any pair outside the canonical mapping was rejected
     client-side with no request and no feedback.

     The move decision alone is not enough for that fallback: the lanes are the
     union of every board-enabled type's statuses, so a lane can exist for
     another type and still refuse an exact-status write for this card.
     boardAllowedStatuses reads the card's own type's declared set and
     boardLaneAccepts withholds the rest, so the marked targets are the lanes the
     write can actually accept. */
  function boardMoveAction(from, to, sm) {
    if (!from || !to || from === to) return "";
    if (from === sm.blocked && to === sm.ready) return "retry";
    if (from === sm.review && to === sm.done) return "approve";
    if (from === sm.review && to === sm.revision) return "dialog";
    if (to === sm.cancelled && from !== sm.done) return "cancel";
    return "status";
  }

  /* The work board (global Work → Board) draws one type per page: a row of status
     lanes for the selected type, with cards filtered by execution state. A card is
     still draggable, and a drop performs the same move the canonical action
     mapping decides (retry / approve / cancel / request changes) and falls back to
     an exact-status move through the Work endpoint, then re-renders the matrix
     (keeping the selected type and execution filter in the URL). */
  function workBoardRoot(el) {
    return el && el.closest ? el.closest("[data-work-board]") : null;
  }

  /* workBoardMatrix is the card's own type matrix (the page draws exactly one).
     Lanes are rendered from the compiled schema; a drop must stay inside the
     matrix or it would write a status the board on screen never showed. */
  function workBoardMatrix(el) {
    return el && el.closest ? el.closest("[data-work-matrix]") : null;
  }

  /* workBoardColumns resolves the lanes to mark for a drag. root is the
     [data-work-board] element itself (workBoardRoot), so a descendant
     combinator would match nothing: scope the query below whatever was passed
     in, and use the board ancestor only for a whole-document call. */
  function workBoardColumns(root) {
    if (root) return root.querySelectorAll("[data-board-column]");
    return document.querySelectorAll("[data-work-board] [data-board-column]");
  }

  /* boardViewQuery is the board's view state (the type filter) as the rendered
     frame published it in data-board-query. A request that re-renders the board
     has to carry it: the filter control sits outside the swap region, so a
     response built from an empty query would widen the board to every type while
     the control still shows the selected subset. */
  function boardViewQuery() {
    var board = document.getElementById("work-board");
    return board ? board.getAttribute("data-board-query") || "" : "";
  }

  function withBoardView(path) {
    var q = boardViewQuery();
    if (!q) return path;
    return path + (path.indexOf("?") === -1 ? "?" : "&") + q;
  }

  /* markWorkDropTargets tags every lane that accepts the held card with
     data-drop-eligible / data-drop-action, narrowed to the statuses the card's
     own type allows (data-board-allowed) exactly as the drop handler decides —
     one predicate, so a lane cannot be painted as a target and then refuse the
     drop. The action tag is what distinguishes a canonical transition (retry,
     approve, cancel) from a plain status write on screen and to the wiring tests.
     Cleared on drop/dragend. */
  function markWorkDropTargets(root, from, allowed, matrix) {
    var sm = boardStatusMap();
    var cols = workBoardColumns(root);
    for (var i = 0; i < cols.length; i++) {
      if (matrix && !matrix.contains(cols[i])) continue; // another type's matrix
      var to = cols[i].getAttribute("data-board-column");
      var action = boardLaneAccepts(from, to, sm, allowed);
      if (!action) {
        cols[i].removeAttribute("data-drop-eligible");
        cols[i].removeAttribute("data-drop-action");
        continue;
      }
      cols[i].setAttribute("data-drop-eligible", "");
      cols[i].setAttribute("data-drop-action", action);
    }
  }

  function clearWorkDropTargets() {
    var cols = workBoardColumns();
    for (var i = 0; i < cols.length; i++) {
      cols[i].classList.remove("memory-board__lane--drop");
      cols[i].removeAttribute("data-drop-eligible");
      cols[i].removeAttribute("data-drop-action");
    }
  }

  /* Each status lane is its own vertical scroll region in a full-height board.
     A live morph replaces the lane markup, which drops scrollTop; the reader's
     place in a long column must survive the refresh. Capture the visible lanes'
     offsets before a board swap and re-apply them after it. Hidden lanes (the
     narrow-screen fallback when the desktop matrix is showing) are skipped so
     their zero offset cannot overwrite the visible lane's position. */
  var boardScrollOffsets = {};

  function boardScrollCells() {
    return Array.prototype.filter.call(
      document.querySelectorAll("[data-work-board] [data-board-scroll-key]"),
      function (el) { return el.offsetParent !== null; },
    );
  }

  function captureBoardScrollOffsets() {
    boardScrollOffsets = {};
    boardScrollCells().forEach(function (el) {
      boardScrollOffsets[el.getAttribute("data-board-scroll-key")] = el.scrollTop;
    });
  }

  function restoreBoardScrollOffsets() {
    boardScrollCells().forEach(function (el) {
      var key = el.getAttribute("data-board-scroll-key");
      if (!Object.prototype.hasOwnProperty.call(boardScrollOffsets, key)) return;
      var top = boardScrollOffsets[key];
      if (el.scrollTop !== top) el.scrollTop = top;
    });
  }

  /* Infinite scroll for the board's lanes (#2004). Each lane is its own vertical
     scroll region; when the reader reaches the end of one and the frame published
     a data-board-more-url, ask for the next fetch window. The response morphs
     #work-board in place, and refreshBoardPreferences re-applies the lane offsets,
     so the older cards land below the reader instead of jumping the column to the
     top. The URL is empty once the selected type's window is not full, which is
     how "all loaded" is expressed — there is no cap notice to dismiss.

     One request at a time: scroll events fire in bursts, and a second request
     while the first is in flight would fetch the same window again. */
  var boardMoreLoading = false;

  document.addEventListener("scroll", function (ev) {
    var lane = ev.target && ev.target.closest ? ev.target.closest("[data-board-scroll-key]") : null;
    if (!lane) return;
    var board = workBoardRoot(lane);
    if (!board || boardMoreLoading || !window.htmx) return;
    var moreURL = board.getAttribute("data-board-more-url");
    if (!moreURL) return;
    if (lane.scrollHeight - lane.scrollTop - lane.clientHeight > 200) return;
    boardMoreLoading = true;
    htmx.ajax("GET", MemoryScope.path(moreURL), { target: "#work-board", swap: "outerMorph" })
      .finally(function () { boardMoreLoading = false; });
  }, true);

  /* submitWorkMove performs a drop. action is the move decision boardMoveAction
     returned: a canonical pair posts its own endpoint, so approve/retry/cancel
     keep their semantics (review intent and run dispatch) instead of degenerating
     into a bare status write; "dialog" opens the preview, where request-changes
     collects its required feedback; anything else posts the exact target status
     and leaves validation to the server.

     Every move swaps the board frame in place. The exact-status write answers an
     htmx request with the rendered board (uiWorkSetStatus), so a drop no longer
     reloads the document: the reload confirmed the move by abandoning the live
     stream and re-drawing the whole page, which is what left the card in its old
     lane until the user refreshed by hand. A server refusal renders its reason
     inside the same frame, which is how the drawer's actions report failure too. */
  function submitWorkMove(id, to, action) {
    if (!id || !to) return;
    if (action === "dialog") {
      openBoardPreviewByID(id);
      return;
    }
    var canonical = !!action && action !== "status";
    var path = "/work/items/" + encodeURIComponent(id) + "/" + (canonical ? action : "status");
    if (!window.htmx) {
      // No htmx: the JSON endpoint plus a document reload is the only way to
      // confirm the move and show its result. The exact-status endpoint is the
      // only one with a JSON contract, so every move falls back to it.
      fetch(MemoryScope.path("/work/items/" + encodeURIComponent(id) + "/status"), {
        method: "POST",
        headers: { "Content-Type": "application/x-www-form-urlencoded" },
        body: new URLSearchParams({ status: to }).toString()
      }).then(function (res) {
        return res.json().catch(function () { return {}; }).then(function (body) {
          if (!res.ok) throw new Error(body.error || "Move failed");
          window.location.reload();
        });
      }).catch(function (err) {
        window.alert(err && err.message ? err.message : "Move failed");
      });
      return;
    }
    var opts = { target: "#work-board", swap: "outerMorph" };
    if (!canonical) opts.values = { status: to };
    htmx.ajax("POST", withBoardView(MemoryScope.path(path)), opts);
  }

  /* A move swaps its response into #work-board, so anything that is not the
     board frame deletes the board. The status alone cannot tell "not a frame"
     apart — two ordinary failures answer 200:
       - a proxy that substitutes its own HTML page for the request (the
         gateway itself no longer lands here: an htmx request whose session
         expired gets 200 + HX-Redirect from /auth/login, so htmx navigates
         instead of swapping — see authLogin);
       - any other 200 body that is not the board.
     A 4xx/5xx body has the same problem ("502 Bad Gateway" contains no board),
     and htmx swaps error responses like any other.

     So the test is the body, not the status: a swap into the board whose text
     carries no board markup is cancelled. Cancelling has to happen on
     `htmx:before:swap` — a 4xx/5xx runs `htmx:response:error` first but still
     swaps whatever a listener prevented there (measured against the shipped
     4.0.1 bundle). A refusal is not this path: the endpoint renders its reason
     inside a 200 frame. Only the board root is guarded, so the count and health
     frames (which target their own ids) are untouched. */
  document.addEventListener("htmx:before:swap", function (ev) {
    var ctx = ev.detail && ev.detail.ctx;
    var target = ctx && ctx.target;
    if (!target || target.nodeType !== 1 || target.id !== "work-board") return;
    var text = String(ctx.text || "");
    if (text.indexOf("data-work-board") !== -1) {
      captureBoardScrollOffsets();
      return;
    }
    ev.preventDefault();
    var action = String(ctx.request && ctx.request.action || "");
    // The recovery request is a swap into the board too. If that one also fails,
    // the board cannot be reached at all, so load the page rather than retrying —
    // one navigation, which is also what resolves a session that expired between
    // the two requests.
    if (action.indexOf("/work/board/partial") !== -1) {
      window.location.reload();
      return;
    }
    // A whole document came back where a frame belongs — a proxy's substituted
    // page is the usual one. There is no board to keep and no frame to ask for,
    // so load the page and let the browser land wherever it lands. (An expired
    // session no longer reaches this branch: /auth/login answers an htmx request
    // with HX-Redirect, so htmx navigates before a swap.)
    if (/^\s*<(!doctype|html)/i.test(text)) {
      window.location.reload();
      return;
    }
    recoverWorkBoard();
  });

  /* recoverWorkBoard asks for the board after a move's write failed; the frame
     that comes back reverts the optimistic paint and shows what the server
     actually holds. The request is identified by its action in the guard above,
     not by a flag: a promise can settle after the swap it caused, so state
     carried across the call is not a reliable way to tell one attempt from a
     retry. */
  function recoverWorkBoard() {
    if (!window.htmx) return;
    htmx.ajax("GET", withBoardView(MemoryScope.path("/work/board/partial")), {
      target: "#work-board",
      swap: "outerMorph"
    });
  }

  /* A request that never got a response (htmx 4 reports it as `htmx:error`;
     this bundle has no `htmx:send:error` or `htmx:timeout`) swaps nothing, so
     the board survives — but the optimistic paint would stay dimmed forever. The
     write's outcome is unknown at that point (it may have reached the server), so
     the card goes back where it came from and the next live frame reports the
     truth. A failed board refresh clears the mark the same way. */
  document.addEventListener("htmx:error", function (ev) {
    var ctx = ev.detail && ev.detail.ctx;
    var action = ctx && ctx.request ? String(ctx.request.action || "") : "";
    if (action.indexOf("/work/items/") === -1 && action.indexOf("/work/board/") === -1) return;
    revertBoardMove();
    clearBoardBusy();
  });

  /* boardAllowedStatuses reads the card's own type's accepted statuses from
     data-board-allowed (a JSON array, like the status map). It returns null for a
     card whose type declares no set — an unconstrained type accepts any status,
     so every lane stays a target — and for a malformed payload, which must not be
     read as "no lane is acceptable". */
  function boardAllowedStatuses(card) {
    var raw = card && card.getAttribute("data-board-allowed");
    if (!raw) return null;
    try {
      var parsed = JSON.parse(raw);
      return parsed && parsed.length ? parsed : null;
    } catch (e) {
      return null;
    }
  }

  /* boardLaneAccepts is the single predicate behind the marking, the hover
     highlight and the drop: the move decision for the pair, narrowed to the
     statuses the card's type accepts. All three call it, so a lane cannot be
     painted as a target and then refuse the drop. The narrowing applies to an
     exact-status move only: retry/approve/cancel/request-changes are dedicated
     endpoints that move the item to their own configured status, so they are not
     subject to the type's allowed-status set. */
  function boardLaneAccepts(from, to, sm, allowed) {
    var action = boardMoveAction(from, to, sm);
    if (!action) return "";
    if (action !== "status" || !allowed) return action;
    for (var i = 0; i < allowed.length; i++) {
      if (allowed[i] === to) return action;
    }
    return "";
  }

  // boardRefreshPending records that a live board frame was dropped because a
  // drag was in flight; dragend replays one refresh so the board cannot stay
  // stale after a cancelled drag.
  var boardRefreshPending = false;

  // Live board frames (htmx hx-sse) morph #work-board. Morphing the lanes
  // mid-drag would move the card being dragged out from under the pointer, so
  // those frames are deferred; the drop's own POST re-renders, and dragend
  // replays a refresh otherwise. Only the #work-board frame is deferred: the
  // count and health frames cannot move a card, and deferring them would leave
  // those readouts stale whenever no later event happens to arrive.
  //
  // The drag state lives only in boardDrag (the object the drop handlers use).
  // There is deliberately no DOM copy: a flag left set by an aborted drag would
  // silently suppress every later update — the exact "board is not live"
  // failure this change removes.
  document.addEventListener("htmx:sse:before:message", function (ev) {
    var data = ev.detail && ev.detail.message ? ev.detail.message.data || "" : "";
    if (data.indexOf('hx-target="#work-board"') === -1) return;
    captureBoardScrollOffsets();
    if (!boardDrag) return;
    if (ev.detail) ev.detail.cancelled = true;
    boardRefreshPending = true;
  });

  document.addEventListener("dragstart", function (ev) {
    var card = ev.target.closest("[data-board-card]");
    if (!card) return;
    var root = workBoardRoot(card);
    if (!root) return;
    var id = card.getAttribute("data-canonical-id");
    boardDrag = {
      id: id,
      card: card,
      fromStatus: card.getAttribute("data-board-status"),
      allowed: boardAllowedStatuses(card),
      root: root,
      matrix: workBoardMatrix(card)
    };
    if (ev.dataTransfer) {
      ev.dataTransfer.setData("text/plain", id || "");
      ev.dataTransfer.effectAllowed = "move";
    }
    card.classList.add("memory-board__card--dragging");
    markWorkDropTargets(root, boardDrag.fromStatus, boardDrag.allowed, boardDrag.matrix);
  });
  document.addEventListener("dragover", function (ev) {
    var col = ev.target.closest ? ev.target.closest("[data-board-column]") : null;
    if (!col || !boardDrag) return;
    if (!boardDrag.root || !boardDrag.root.contains(col)) return;
    if (boardDrag.matrix && !boardDrag.matrix.contains(col)) return; // another type's matrix
    var to = col.getAttribute("data-board-column");
    if (!boardLaneAccepts(boardDrag.fromStatus, to, boardStatusMap(), boardDrag.allowed)) return; // unsupported move: do not accept the drop
    ev.preventDefault();
    if (ev.dataTransfer) ev.dataTransfer.dropEffect = "move";
    var cols = workBoardColumns(boardDrag.root);
    for (var i = 0; i < cols.length; i++) cols[i].classList.remove("memory-board__lane--drop");
    col.classList.add("memory-board__lane--drop");
  });
  /* moveBoardCardToLane paints the drop before the frame that confirms it
     arrives: the card is placed in the lane the user released it over, and the
     frame that follows re-renders the whole board (including the execution row
     the new status belongs to). Without it the card stayed in its original lane
     for the whole round trip, which reads as "the drag did not take". The
     attribute is not in the server markup, so the morph that confirms the move
     clears it.

     The origin is remembered for the failure path: a write that never got an
     answer leaves the card somewhere no frame is coming to correct, so
     revertBoardMove puts it back. A frame reconciles the paint first in every
     other case, and clearBoardBusy drops the record then. */
  var boardPendingMove = null;
  function moveBoardCardToLane(card, lane) {
    if (!card || !lane || !lane.appendChild || card.parentNode === lane) return;
    boardPendingMove = { card: card, parent: card.parentNode, next: card.nextSibling };
    card.setAttribute("aria-busy", "true");
    lane.appendChild(card);
  }

  function revertBoardMove() {
    var pending = boardPendingMove;
    if (!pending) return;
    boardPendingMove = null;
    var card = pending.card;
    // A frame may have replaced the board since the paint; that card is gone and
    // the frame is already showing the truth.
    if (!card || !card.isConnected) return;
    card.removeAttribute("aria-busy");
    if (!pending.parent || !pending.parent.isConnected) return;
    var next = pending.next && pending.next.parentNode === pending.parent ? pending.next : null;
    pending.parent.insertBefore(card, next);
  }

  document.addEventListener("drop", function (ev) {
    var col = ev.target.closest ? ev.target.closest("[data-board-column]") : null;
    if (!col || !boardDrag) return;
    if (!boardDrag.root || !boardDrag.root.contains(col)) return;
    if (boardDrag.matrix && !boardDrag.matrix.contains(col)) return; // another type's matrix
    var to = col.getAttribute("data-board-column");
    var action = boardLaneAccepts(boardDrag.fromStatus, to, boardStatusMap(), boardDrag.allowed);
    if (!action) return; // invalid pair: reject the drop, no request
    ev.preventDefault();
    var drag = boardDrag;
    var id = drag.id || (ev.dataTransfer ? ev.dataTransfer.getData("text/plain") : "");
    boardDrag = null;
    boardRefreshPending = false;
    clearWorkDropTargets();
    // request-changes collects its feedback in the preview before it writes, so
    // that card must not be painted into the lane the drag never completed.
    if (action !== "dialog") moveBoardCardToLane(drag.card, col);
    submitWorkMove(id, to, action);
  });
  document.addEventListener("dragend", function (ev) {
    clearWorkDropTargets();
    var card = ev.target.closest ? ev.target.closest("[data-board-card]") : null;
    if (card) card.classList.remove("memory-board__card--dragging");
    boardDrag = null;
    if (boardRefreshPending) {
      boardRefreshPending = false;
      if (window.htmx) {
        htmx.ajax("GET", withBoardView(MemoryScope.path("/work/board/partial")), { target: "#work-board", swap: "outerMorph" });
      }
    }
  });

  /* ---------- work board type preference (#2134) ---------- */
  /* The board draws one object type at a time, and the type strip is a set of
     ordinary links. Remember the last type the reader picked per project so a
     later visit to the bare /work/board (no ?type=) opens where they left off
     instead of back at the first board type. localStorage is shared across
     scopes on the origin, so the key is per project, like column widths. */
  var BOARD_TYPE_STORAGE_KEY = "memory.workboard.type.v1";

  function boardTypeStorageKey() {
    var scope = window.MemoryScope && window.MemoryScope.base ? window.MemoryScope.base : "global";
    return BOARD_TYPE_STORAGE_KEY + ":" + scope;
  }

  function boardTypeStored() {
    try {
      var value = localStorage.getItem(boardTypeStorageKey());
      return value ? String(value).trim() : "";
    } catch (e) {
      return "";
    }
  }

  function persistBoardType(name) {
    if (!name) return;
    try { localStorage.setItem(boardTypeStorageKey(), name); } catch (e) {}
  }

  function boardTypeTabName(tab) {
    if (!tab) return "";
    var testid = tab.getAttribute("data-testid") || "";
    var prefix = "work-type-tab-";
    if (testid.indexOf(prefix) === 0) return testid.slice(prefix.length);
    var href = tab.getAttribute("href") || "";
    if (!href) return "";
    try {
      return new URL(href, window.location.href).searchParams.get("type") || "";
    } catch (e) {
      return "";
    }
  }

  /* initBoardTypePreference persists the type the server actually drew and,
     when a bare board was opened with no ?type=, restores the remembered type
     if this project still offers it. A stale remembered type (the type was
     removed from the schema) falls back to the drawn default instead of
     redirecting to a type the board cannot show, and the stored value is
     repaired to the shown default. Query params such as the execution filter
     are preserved. */
  function initBoardTypePreference() {
    var tabs = document.querySelectorAll('[data-testid="work-board-type-tabs"] [role="tab"]');
    if (!tabs.length) return;
    var available = {};
    for (var i = 0; i < tabs.length; i++) {
      var name = boardTypeTabName(tabs[i]);
      if (name) available[name] = true;
    }
    var activeTab = document.querySelector('[data-testid="work-board-type-tabs"] [role="tab"][aria-selected="true"]');
    var active = boardTypeTabName(activeTab);
    var url;
    try {
      url = new URL(window.location.href);
    } catch (e) {
      return;
    }
    var requested = (url.searchParams.get("type") || "").trim();
    if (requested) {
      if (active) persistBoardType(active);
      return;
    }
    var stored = boardTypeStored();
    if (stored && available[stored] && stored !== active) {
      url.searchParams.set("type", stored);
      window.location.replace(url.toString());
      return;
    }
    if (active && stored !== active) persistBoardType(active);
  }

  document.addEventListener("click", function (ev) {
    // htmx's boosted-link handler calls preventDefault before this bubble
    // listener runs, so the click still counts as picking the type.
    if (ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    var tab = ev.target && ev.target.closest
      ? ev.target.closest('[data-testid="work-board-type-tabs"] [role="tab"]')
      : null;
    if (!tab) return;
    persistBoardType(boardTypeTabName(tab));
  });

  /* ---------- work board column resize (#1484) ---------- */
  /* The desktop matrix sizes its status columns with grid-template-columns, so
     a column cannot be dragged while the template is the server's
     minmax(17.5rem, 1fr). Each column header carries a focusable separator
     (data-work-col-resize); this code rewrites EVERY row grid's template in a
     matrix to explicit pixel widths, clamps them to the 280px floor the
     feedback asked for, and persists them per project. Widths are keyed by
     status, so a matrix rendered for another type keeps the same columns.
     Delegated on document for the same reason as the drag handlers above: a
     live htmx morph of #work-board must not need rebinding, and the persisted
     widths are re-applied after every swap (a morph restores the server
     template). */
  var BOARD_COL_MIN = 280;
  var BOARD_COL_MAX = 720;
  var BOARD_COL_STEP = 24;
  // Kept in step with the server template in work.templ: an unresized column
  // keeps the responsive share rather than being pinned to today's pixels.
  var BOARD_COL_FILL = "minmax(17.5rem, 1fr)";
  var BOARD_COL_STORAGE_KEY = "memory.workboard.columnwidths.v1";

  // Per-project key: localStorage is shared by every scope on the origin, and
  // two projects can use different status sets.
  function boardColumnStorageKey() {
    var scope = window.MemoryScope && window.MemoryScope.base ? window.MemoryScope.base : "global";
    return BOARD_COL_STORAGE_KEY + ":" + scope;
  }

  function boardColumnWidthsStored() {
    try {
      var parsed = JSON.parse(localStorage.getItem(boardColumnStorageKey()) || "null");
      return parsed && typeof parsed === "object" ? parsed : {};
    } catch (e) {
      return {};
    }
  }

  function persistBoardColumnWidths(map) {
    try { localStorage.setItem(boardColumnStorageKey(), JSON.stringify(map)); } catch (e) {}
  }

  function clampBoardColumnWidth(w) {
    if (!isFinite(w)) return BOARD_COL_MIN;
    return Math.max(BOARD_COL_MIN, Math.min(Math.round(w), BOARD_COL_MAX));
  }

  function boardMatrixStatuses(matrix) {
    var raw = matrix && matrix.getAttribute ? matrix.getAttribute("data-work-columns") : "";
    return raw ? raw.split(",").filter(function (s) { return s !== ""; }) : [];
  }

  // boardMatrixWidths resolves the widths the user has actually stored for the
  // statuses this matrix renders. A status with no stored width is absent from
  // the map on purpose: the template keeps the server's responsive
  // `minmax(17.5rem, 1fr)` share for it. Making every column explicit on load
  // froze today's pixel width into the markup, so every live frame that came
  // back reset it to the server template and the client re-froze it from
  // whatever width the matrix happened to have — a visible jump on each
  // re-render.
  function boardMatrixWidths(matrix, stored) {
    var statuses = boardMatrixStatuses(matrix);
    var widths = {};
    for (var i = 0; i < statuses.length; i++) {
      var saved = parseInt(stored[statuses[i]], 10);
      if (saved > 0) widths[statuses[i]] = clampBoardColumnWidth(saved);
    }
    return widths;
  }

  // boardMatrixRenderedWidths measures what each column currently occupies, so
  // a drag starts from the width on screen (a responsive share, or a stored
  // pixel width) instead of a guess. It always returns every status, which is
  // what a resize needs: it rewrites the template explicitly.
  function boardMatrixRenderedWidths(matrix) {
    var statuses = boardMatrixStatuses(matrix);
    var widths = {};
    for (var i = 0; i < statuses.length; i++) {
      var grip = matrix.querySelector('[data-work-col-resize="' + statuses[i] + '"]');
      var cell = grip && grip.parentElement;
      var box = cell && cell.getBoundingClientRect ? cell.getBoundingClientRect() : null;
      widths[statuses[i]] = clampBoardColumnWidth(box && box.width ? box.width : BOARD_COL_MIN);
    }
    return widths;
  }

  // boardTemplate renders one grid-template-columns value: the `gap-px` layout
  // work.templ emits, with a stored width in pixels and the responsive share for
  // every column the user has not resized. There is no label gutter any more —
  // execution is a filter, not a matrix row.
  function boardTemplate(statuses, widths) {
    var parts = [];
    for (var i = 0; i < statuses.length; i++) {
      var w = widths[statuses[i]];
      parts.push(w ? w + "px" : BOARD_COL_FILL);
    }
    return parts.join(" ");
  }

  function applyBoardMatrixWidths(matrix, widths) {
    var statuses = boardMatrixStatuses(matrix);
    if (!statuses.length) return;
    var any = false;
    for (var i = 0; i < statuses.length; i++) {
      if (widths[statuses[i]]) any = true;
    }
    // Nothing resized: leave the server template alone.
    if (!any) return;
    var template = boardTemplate(statuses, widths);
    matrix.querySelectorAll("[data-work-board-grid]").forEach(function (grid) {
      grid.style.gridTemplateColumns = template;
    });
    matrix.querySelectorAll("[data-work-col-resize]").forEach(function (grip) {
      var w = widths[grip.getAttribute("data-work-col-resize")];
      if (!w) return;
      grip.setAttribute("aria-valuenow", String(w));
      grip.setAttribute("aria-valuemax", String(BOARD_COL_MAX));
    });
  }

  // applyBoardColumnWidths re-applies the persisted widths to every matrix in
  // root. Called on load and after each htmx swap of the board.
  function applyBoardColumnWidths(root) {
    var scope = root && root.querySelectorAll ? root : document;
    var stored = boardColumnWidthsStored();
    scope.querySelectorAll("[data-work-matrix]").forEach(function (matrix) {
      applyBoardMatrixWidths(matrix, boardMatrixWidths(matrix, stored));
    });
  }

  // boardColumnDrag holds the in-flight drag: the status, its start width, and
  // the live widths map every row grid is rebuilt from on pointermove (writing
  // localStorage per move would be pointless I/O; the drop persists once).
  var boardColumnDrag = null;

  function boardColumnGrip(target) {
    return target && target.closest ? target.closest("[data-work-col-resize]") : null;
  }

  document.addEventListener("pointerdown", function (ev) {
    if (ev.button !== 0) return;
    var grip = boardColumnGrip(ev.target);
    if (!grip) return;
    var matrix = grip.closest("[data-work-matrix]");
    var status = grip.getAttribute("data-work-col-resize");
    if (!matrix || !status) return;
    var widths = boardMatrixRenderedWidths(matrix);
    if (!widths[status]) return;
    ev.preventDefault();
    boardColumnDrag = {
      grip: grip,
      matrix: matrix,
      status: status,
      startX: ev.clientX,
      startWidth: widths[status],
      widths: widths
    };
    document.documentElement.classList.add("memory-board--resizing");
    // Pointer capture keeps the move/up events flowing when the cursor leaves
    // the 7px grip; a browser that refuses it still gets document-level moves.
    try { grip.setPointerCapture(ev.pointerId); } catch (e) {}
  });

  document.addEventListener("pointermove", function (ev) {
    var drag = boardColumnDrag;
    if (!drag) return;
    var next = clampBoardColumnWidth(drag.startWidth + (ev.clientX - drag.startX));
    if (next === drag.widths[drag.status]) return;
    drag.widths[drag.status] = next;
    ev.preventDefault();
    applyBoardMatrixWidths(drag.matrix, drag.widths);
  });

  function endBoardColumnDrag(ev) {
    var drag = boardColumnDrag;
    if (!drag) return;
    boardColumnDrag = null;
    document.documentElement.classList.remove("memory-board--resizing");
    try { drag.grip.releasePointerCapture(ev.pointerId); } catch (e) {}
    if (drag.widths[drag.status] !== drag.startWidth) {
      var stored = boardColumnWidthsStored();
      stored[drag.status] = drag.widths[drag.status];
      persistBoardColumnWidths(stored);
    }
    // A live frame may have morphed the board mid-drag and restored the server
    // template; repaint the persisted widths over whatever DOM is current.
    applyBoardColumnWidths(document);
  }

  document.addEventListener("pointerup", endBoardColumnDrag);
  document.addEventListener("pointercancel", endBoardColumnDrag);

  // The grip is a separator (role="separator", tabindex="0"), so the same
  // resize has a keyboard path: ArrowLeft/ArrowRight move it by 24px.
  document.addEventListener("keydown", function (ev) {
    var grip = boardColumnGrip(ev.target);
    if (!grip || !ev.target.matches || !ev.target.matches("[data-work-col-resize]")) return;
    var step = ev.key === "ArrowLeft" ? -BOARD_COL_STEP : ev.key === "ArrowRight" ? BOARD_COL_STEP : 0;
    if (!step) return;
    var matrix = grip.closest("[data-work-matrix]");
    var status = grip.getAttribute("data-work-col-resize");
    if (!matrix || !status) return;
    ev.preventDefault();
    var widths = boardMatrixRenderedWidths(matrix);
    widths[status] = clampBoardColumnWidth(widths[status] + step);
    var stored = boardColumnWidthsStored();
    stored[status] = widths[status];
    persistBoardColumnWidths(stored);
    // Re-derive from storage rather than applying the measured map: only the
    // resized column should be pinned to pixels, the rest go back to the
    // responsive share (the same end state a completed drag leaves).
    applyBoardColumnWidths(document);
  });

  function initBoardColumnResize() {
    applyBoardColumnWidths(document);
  }
  // app.js is loaded before the board exists in some shells (a deferred script
  // still runs after DOMContentLoaded); both paths are covered.
  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", function () {
      initBoardColumnResize();
      initBoardTypePreference();
    });
  } else {
    initBoardColumnResize();
    initBoardTypePreference();
  }
  // The board is re-rendered two ways, and both must re-apply the persisted
  // column widths and the per-lane scroll offsets once the new markup is in place:
  //   - the live stream, one <hx-partial> per message naming #work-board as its
  //     target (htmx:sse:after:message fires after that swap);
  //   - a drop's own POST, which swaps #work-board directly (htmx:after:swap).
  // Nothing else qualifies, so a swap elsewhere in the document no longer
  // relayouts a region it did not change.
  function refreshBoardPreferences() {
    applyBoardColumnWidths(document);
    restoreBoardScrollOffsets();
    clearBoardBusy();
  }

  // clearBoardBusy drops the "move pending" mark the optimistic paint puts on a
  // dropped card. The attribute is client-only, so a frame never carries it back:
  // clearing it here is what makes "the write is still in flight" observable at
  // all, and a swap that forgot to clear it would leave the card dimmed forever.
  // The frame also reconciles the paint, so the remembered origin is dropped too.
  function clearBoardBusy() {
    boardPendingMove = null;
    document.querySelectorAll("[data-work-board] [data-board-card][aria-busy]").forEach(function (el) {
      el.removeAttribute("aria-busy");
    });
  }

  document.addEventListener("htmx:sse:after:message", function (ev) {
    var data = ev.detail && ev.detail.message ? ev.detail.message.data || "" : "";
    if (data.indexOf('hx-target="#work-board"') === -1) return;
    refreshBoardPreferences();
  });

  document.addEventListener("htmx:after:swap", function (ev) {
    // Boosted navigation swaps #main-content, not #work-board, so a new board
    // arriving in place still needs the type preference restored/applied.
    initBoardTypePreference();
    var ctx = ev.detail && ev.detail.ctx;
    var target = ctx && (ctx.target || ctx.sourceElement);
    if (!target || !target.closest) return;
    if (!target.closest("[data-work-board]")) return;
    refreshBoardPreferences();
  });

  /* Board card click/keyboard opens the shared object preview drawer (the same
     component chat uses) with the board action slot. The preview is a read-only
     summary plus the status-gated work-item actions. Falls back to the object
     page when the preview client is unavailable. */
  function openBoardCardPreview(card) {
    openBoardPreviewByID(card.getAttribute("data-canonical-id"));
  }

  function openBoardPreviewByID(id) {
    if (!id) return;
    if (window.MemoryObjectPreview && typeof window.MemoryObjectPreview.open === "function") {
      window.MemoryObjectPreview.open({
        id: id,
        editHref: MemoryScope.path("/objects/" + id),
        actions: "board",
        boardQuery: boardViewQuery()
      });
      return;
    }
    window.location.assign(MemoryScope.path("/objects/" + encodeURIComponent(id)));
  }

  document.addEventListener("click", function (ev) {
    if (ev.defaultPrevented) return;
    if (ev.button !== 0 || ev.metaKey || ev.ctrlKey || ev.shiftKey || ev.altKey) return;
    if (ev.target.closest && ev.target.closest("a, button, input, textarea, select, label, form")) return;
    var card = ev.target.closest ? ev.target.closest("[data-board-open-preview]") : null;
    if (!card) return;
    ev.preventDefault();
    openBoardCardPreview(card);
  });
  document.addEventListener("keydown", function (ev) {
    if (ev.key !== "Enter" && ev.key !== " ") return;
    var card = ev.target && ev.target.closest ? ev.target.closest("[data-board-open-preview]") : null;
    if (!card || card !== ev.target) return; // only the card itself, not nested controls
    ev.preventDefault();
    openBoardCardPreview(card);
  });

  /* ---------- API-token scope group toggles (delegated) ---------- */
  /* The scope picker renders one bordered block per scope area: a header
     checkbox (data-scope-group-toggle) and one scope row per option
     (data-scope-group-row). Checking the header selects/clears every row in
     that block; checking/unchecking any row keeps the header reflecting
     all/none/partial (indeterminate). Delegated on document so it survives
     HTMX swaps; the server pre-checks the header for a fully-selected group,
     and syncScopeGroups re-derives indeterminate on load and after swaps. */
  function syncScopeGroupToggle(group) {
    if (!group) return;
    var toggle = group.querySelector("[data-scope-group-toggle]");
    if (!toggle) return;
    var boxes = group.querySelectorAll("[data-scope-group-row]");
    var checked = 0;
    for (var i = 0; i < boxes.length; i++) if (boxes[i].checked) checked++;
    toggle.checked = boxes.length > 0 && checked === boxes.length;
    toggle.indeterminate = checked > 0 && checked < boxes.length;
  }

  function syncScopeGroups(root) {
    var scope = root && root.querySelectorAll ? root : document;
    scope.querySelectorAll("[data-scope-group]").forEach(syncScopeGroupToggle);
  }

  document.addEventListener("change", function (ev) {
    var t = ev.target;
    if (!t || !t.matches) return;
    if (t.matches("[data-scope-group-toggle]")) {
      var group = t.closest("[data-scope-group]");
      if (!group) return;
      var boxes = group.querySelectorAll("[data-scope-group-row]");
      for (var i = 0; i < boxes.length; i++) boxes[i].checked = t.checked;
      t.indeterminate = false;
      return;
    }
    if (t.matches("[data-scope-group-row]")) syncScopeGroupToggle(t.closest("[data-scope-group]"));
  });

  document.addEventListener("DOMContentLoaded", function () { syncScopeGroups(document); });
  document.addEventListener("htmx:after:swap", function (ev) { syncScopeGroups(ev.target); });

  /* ---------- list filters (in-place result refreshes) ---------- */
  /* A filter control that renders over a copy of its own chrome cannot repaint
     that copy: the objects branch/type <select>s sit transparent over a sibling
     span (a native select hard-clips the chosen value, see objectsFilterSelect),
     so an in-place list refresh would leave the previous value on screen. Mirror
     the chosen option's text into the label. Labels and option text are the same
     strings by construction (objectBranchOptionLabel / objectTypeOptionLabel).
     The delegated listener keeps working for rows htmx has swapped in. */
  document.addEventListener("change", function (ev) {
    var sel = ev.target;
    if (!sel || sel.tagName !== "SELECT" || !sel.hasAttribute("data-mirror-select")) return;
    var label = sel.parentElement && sel.parentElement.querySelector("[data-mirror-label]");
    if (label) {
      var chosen = sel.options[sel.selectedIndex];
      label.textContent = chosen ? chosen.textContent : "";
    }
    /* The objects stats strip is branch-scoped. A branch change no longer
       reloads the page, so re-run its deferred fetch — and let it read the
       branch from the form (hx-include) instead of the URL the page loaded. */
    if (sel.hasAttribute("data-stats-refresh")) {
      var stats = document.getElementById("objects-stats");
      if (stats) stats.dispatchEvent(new CustomEvent("objects-stats-refresh"));
    }
  });

  /* A results refresh replaces the rows under a live Alpine selection model.
     Drop the selection with them: otherwise the bulk bar keeps counting (and
     mutating) rows that are no longer on screen.

     The event lands on the element that issued the request — the filter form,
     a sort link — but htmx substitutes the swap target when that element is no
     longer in the document, which is exactly what replacing #objects-results
     does to the sort links inside it. So the region carries the same marker
     and every case is an exact match on the event target. "Load more" targets
     #objects-list, which carries neither: it appends rows to the list the user
     is still selecting from, so that selection survives. */
  document.addEventListener("htmx:after:swap", function (ev) {
    var source = ev.target;
    if (!source || !source.matches) return;
    if (!source.matches("[data-objects-list-refresh]")) return;
    var root = document.querySelector("[data-object-select-root]");
    if (!root || !window.Alpine) return;
    var model = window.Alpine.$data(root);
    if (model) model.sel = [];
  });

  /* expose for templ script blocks */
  window.MemoryApp = {
    openAgentForm: openAgentForm,
    openDeleteConfirm: openDeleteConfirm,
    openDialog: openDialog,
    openDialogByID: openDialogByID,
    openAutoOpenDialogs: openAutoOpenDialogs,
    toast: toast,
    alert: alertModal,
  };

  /*
   * templ row-dialog handlers emit inline onclick handlers via
   * templ.JSFuncCall("openDialogByID", ...), which resolves the name against
   * window, not this IIFE's scope. app.js is loaded on every page, so this one
   * global is the single implementation; no per-page dialog-open script
   * component is needed and none was added.
   */
  window.openDialogByID = openDialogByID;
})();
