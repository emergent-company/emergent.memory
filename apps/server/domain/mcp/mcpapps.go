package mcp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"strings"
)

// MCP Apps (SEP-1865) is the MCP extension that lets a server return interactive
// HTML instead of text (`io.modelcontextprotocol/ui`). This file is the server
// side of it: capability negotiation, the `ui://` resources we serve, and the
// tool metadata that links a tool to one.
//
// A host renders an app only when it (a) advertised the extension, (b) found
// `_meta.ui.resourceUri` on the tool it called, and (c) could read that resource
// with the `text/html;profile=mcp-app` mime type. Everything here degrades to
// plain text for hosts that do not negotiate it, so nothing is lost elsewhere.
const (
	// appsUIExtension is the extension identifier defined by SEP-1865.
	appsUIExtension = "io.modelcontextprotocol/ui"
	// appsUIMIMEType is the only content type the extension defines today.
	appsUIMIMEType = "text/html;profile=mcp-app"
	// appsUIEntityCardURI is the UI resource linked from the `entity` tool.
	appsUIEntityCardURI = "ui://memory/entity-card"
	// appsUIHostSuffix is the sandbox origin suffix Claude serves app content
	// from. A resource read must carry `_meta.ui.domain` =
	// first-32-hex(sha256(connector URL)) + this suffix, or Claude refuses to
	// render the app ("ui-domain validation fails"). Other hosts define their
	// own format; a value they cannot parse is ignored.
	appsUIHostSuffix = ".claudemcpcontent.com"
	// appsUIToolName is the consolidated graph-read tool the card renders.
	appsUIToolName = "entity"

	// appsUIWebUIPlaceholder is replaced per read with a JSON-quoted absolute
	// web UI origin. It carries its own quotes so the substitution is a
	// JSON-encoded literal.
	appsUIWebUIPlaceholder = `"__MEMORY_WEB_UI__"`
	// appsUIAppSDKURL pins the client SDK. The sandbox is a null origin, so the
	// bundle must be absolute and its origin declared in the resource CSP.
	appsUIAppSDKURL = "https://unpkg.com/@modelcontextprotocol/ext-apps@2.0.4/dist/src/app-with-deps.js"
	// appsUIAppSDKOrigin is the origin the CSP has to allow for the import.
	appsUIAppSDKOrigin = "https://unpkg.com"
)

// clientSupportsAppsUI reports whether the host advertised the MCP Apps
// extension with the HTML content type this server serves. The capabilities
// value arrives as decoded JSON (map[string]any), so the walk is defensive:
// any unexpected shape means "not supported".
func clientSupportsAppsUI(capabilities any) bool {
	caps, ok := capabilities.(map[string]any)
	if !ok {
		return false
	}
	extensions, ok := caps["extensions"].(map[string]any)
	if !ok {
		return false
	}
	extension, ok := extensions[appsUIExtension].(map[string]any)
	if !ok {
		return false
	}

	switch mimeTypes := extension["mimeTypes"].(type) {
	case []any:
		for _, mimeType := range mimeTypes {
			if s, ok := mimeType.(string); ok && strings.EqualFold(strings.TrimSpace(s), appsUIMIMEType) {
				return true
			}
		}
	case []string:
		for _, mimeType := range mimeTypes {
			if strings.EqualFold(strings.TrimSpace(mimeType), appsUIMIMEType) {
				return true
			}
		}
	}
	return false
}

// appsUIServerURL is the connector URL the host connected to. Claude derives the
// sandbox origin from it, so it has to be the externally reachable MCP endpoint,
// not the internal one. Empty means "unknown": the field is then omitted rather
// than guessed.
func (s *Service) appsUIServerURL() string {
	if s.publicBaseURL == "" {
		return ""
	}
	return mcpEndpointURL(s.publicBaseURL)
}

// appsUIDomain returns the Claude sandbox origin for a connector URL, or "" when
// the deployment does not know its public URL (the field is then omitted rather
// than guessed — a wrong value is worse than a missing one).
func appsUIDomain(serverURL string) string {
	if serverURL == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(serverURL))
	return hex.EncodeToString(sum[:])[:32] + appsUIHostSuffix
}

// appsUIDomainForClient is appsUIDomain restricted to the host that defines this
// format. `ui.domain` is host-specific and the spec says to omit it unless the
// host documents a value, so sending a Claude-shaped origin to every host would
// be a claim we cannot make. A host we do not recognise gets no domain and falls
// back to its own default sandbox origin, which still renders the app.
func appsUIDomainForClient(clientName, serverURL string) string {
	if !strings.Contains(strings.ToLower(clientName), "claude") {
		return ""
	}
	return appsUIDomain(serverURL)
}

// appsUIContentMeta builds the `_meta` a resources/read result carries. CSP,
// border preference and (for Claude) domain live here: the host reads the
// sandbox policy from the content item, not from the resource definition.
func appsUIContentMeta() map[string]any {
	return map[string]any{
		"ui": map[string]any{
			"csp": map[string]any{
				"resourceDomains": []string{appsUIAppSDKOrigin},
			},
			"prefersBorder": true,
		},
	}
}

// appsUIResourceDefinitions lists the apps this server can render. The same CSP
// is repeated on the definition so a host can review the policy before it fetches
// anything.
func (s *Service) appsUIResourceDefinitions() []ResourceDefinition {
	return []ResourceDefinition{
		{
			URI:  appsUIEntityCardURI,
			Name: "Memory entity card",
			Description: "Interactive card for the entities returned by the `entity` tool " +
				"(action=query): name, type and key per entity, its relationships on demand, " +
				"and a link into the Memory web UI.",
			MimeType: appsUIMIMEType,
			Meta:     appsUIContentMeta(),
		},
	}
}

// readUIResource serves a `ui://` resource. The bool is false for any URI this
// file does not own, so the caller can fall through to the JSON resources.
// clientName is the negotiated client's `clientInfo.name`; it only decides
// whether the host-specific `ui.domain` is included.
func (s *Service) readUIResource(uri, clientName string) (*ResourceReadResult, bool) {
	if uri != appsUIEntityCardURI {
		return nil, false
	}

	html := strings.ReplaceAll(appsUIEntityCardHTML, appsUIWebUIPlaceholder, strconv.Quote(s.webUIURL))
	meta := appsUIContentMeta()
	if domain := appsUIDomainForClient(clientName, s.appsUIServerURL()); domain != "" {
		meta["ui"].(map[string]any)["domain"] = domain
	}

	return &ResourceReadResult{
		Contents: []ResourceContents{{
			URI:      uri,
			MimeType: appsUIMIMEType,
			Text:     html,
			Meta:     meta,
		}},
	}, true
}

// appsUIToolMeta is the `_meta` a UI-enabled tool carries. Visibility is the
// default (model may call it, app may call it), spelled out because the app does
// call `entity` back for relationships.
func appsUIToolMeta(resourceURI string) map[string]any {
	return map[string]any{
		"ui": map[string]any{
			"resourceUri": resourceURI,
			"visibility":  []string{"model", "app"},
		},
	}
}

// clientSupportsAppsUIFromRequest parses an initialize request's capabilities.
// The SSE transport keeps its own session state, so it needs the same read.
func clientSupportsAppsUIFromRequest(req *Request) bool {
	if req == nil || len(req.Params) == 0 {
		return false
	}
	var params InitializeParams
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return false
	}
	return clientSupportsAppsUI(params.Capabilities)
}

// annotateToolsForAppsUI returns a copy of the catalog with UI metadata attached
// to the tools an app renders. The catalog is rebuilt per call, but it is copied
// anyway: tools/list may race a second session on the same project, and a shared
// map would be a data race. An existing `_meta` is carried over, not replaced —
// the UI member is one more key, not the whole object.
func annotateToolsForAppsUI(tools []ToolDefinition) []ToolDefinition {
	out := make([]ToolDefinition, len(tools))
	for i, tool := range tools {
		out[i] = tool
		if tool.Name != appsUIToolName {
			continue
		}
		meta := make(map[string]any, len(tool.Meta)+1)
		for key, value := range tool.Meta {
			meta[key] = value
		}
		meta["ui"] = appsUIToolMeta(appsUIEntityCardURI)["ui"]
		out[i].Meta = meta
	}
	return out
}

// appsUIEntityCardHTML is the single-file app served as
// ui://memory/entity-card. It is intentionally self-contained: the host loads it
// into a sandboxed iframe with no origin of its own, so the only network
// dependency is the pinned SDK import declared in the resource CSP.
//
// No template literals or backticks: this is a Go raw string.
const appsUIEntityCardHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Memory</title>
<style>
/* Every value comes from the host through the MCP Apps style variables
   (hostContext.styles.variables), with a system-colour fallback. No brand
   literal is typed here: the widget inherits the host's palette so it matches
   Claude, ChatGPT and any other host automatically. */
:root{color-scheme:light dark;
  --fg:var(--color-text-primary,CanvasText);
  --muted:var(--color-text-secondary,color-mix(in oklab,CanvasText 62%,Canvas));
  --line:var(--color-border-secondary,color-mix(in oklab,CanvasText 16%,Canvas));
  --card:var(--color-background-primary,Canvas);
  --pill:var(--color-background-secondary,color-mix(in oklab,CanvasText 7%,Canvas));
  --ring:var(--color-ring-primary,CanvasText);
  --danger:var(--color-text-danger,CanvasText);
  --radius:var(--border-radius-md,10px);
  --font:var(--font-sans,system-ui);
  --mono:var(--font-mono,ui-monospace)}
*{box-sizing:border-box}
body{margin:0;padding:12px;background:transparent;color:var(--fg);font-family:var(--font);font-size:14px;line-height:1.45}
header{display:flex;align-items:baseline;gap:8px;margin:0 0 10px}
h1{font-size:12px;letter-spacing:.08em;text-transform:uppercase;color:var(--muted);margin:0;font-weight:600}
.count{font-size:12px;color:var(--muted)}
ul.cards{list-style:none;margin:0;padding:0;display:grid;gap:8px}
ul.cards>li{border:1px solid var(--line);background:var(--card);border-radius:var(--radius);padding:10px 12px}
.name{font-weight:600;margin:0 0 4px}
.meta{display:flex;flex-wrap:wrap;gap:6px;align-items:center}
.pill{background:var(--pill);border-radius:999px;padding:1px 8px;font-size:11px;color:var(--muted)}
.key{font-family:var(--mono);font-size:11px;color:var(--muted)}
.props{display:flex;flex-wrap:wrap;gap:6px;margin-top:8px}
.props:empty{display:none}
.prop{font-size:12px;border:1px solid var(--line);border-radius:6px;padding:2px 6px}
.prop b{font-weight:500;color:var(--muted)}
.actions{display:flex;gap:8px;margin-top:10px}
button{font:inherit;font-size:12px;border-radius:7px;border:1px solid var(--line);background:var(--pill);color:var(--fg);padding:4px 10px;cursor:pointer}
button:hover{border-color:var(--ring)}
button:disabled{opacity:.55;cursor:default}
ul.edges{list-style:none;margin:8px 0 0;padding:0;display:grid;gap:3px}
ul.edges li{font-size:12px;color:var(--muted)}
.status{color:var(--muted);margin:8px 0 0;font-size:13px}
.status.err{color:var(--danger);font-weight:600}
</style>
</head>
<body>
<header><h1>Memory</h1><span class="count" id="count"></span></header>
<ul class="cards" id="cards"></ul>
<p class="status" id="status">Waiting for results…</p>
<script>
  // The view is served from an opaque origin, so the SDK import is a network
  // fetch from the one origin the resource CSP declares. If it never resolves
  // (offline, blocked, stale pin) the module never runs; say so instead of
  // leaving "Waiting for results…" on screen forever.
  setTimeout(function () {
    if (window.__memoryAppLoaded) return;
    var status = document.getElementById("status");
    if (status) {
      status.textContent = "Could not load the Memory app.";
      status.className = "status err";
    }
  }, 8000);
</script>
<script type="module">
import { App } from "` + appsUIAppSDKURL + `";

const WEB_UI = ` + appsUIWebUIPlaceholder + `;

window.__memoryAppLoaded = true;

const app = new App({ name: "Memory entity card", version: "1.0.0" });
const cardsEl = document.getElementById("cards");
const statusEl = document.getElementById("status");
const countEl = document.getElementById("count");

// The host publishes its palette as CSS variables; applying them locally keeps
// the card on the host's theme instead of guessing from prefers-color-scheme.
function applyHostStyles(context) {
  if (!context) return;
  if (context.theme === "light" || context.theme === "dark") {
    document.documentElement.style.colorScheme = context.theme;
  }
  const variables = context.styles && context.styles.variables;
  if (!variables) return;
  Object.keys(variables).forEach(function (name) {
    const value = variables[name];
    if (name.indexOf("--") === 0 && typeof value === "string" && value) {
      document.documentElement.style.setProperty(name, value);
    }
  });
}

function esc(value) {
  return String(value == null ? "" : value).replace(/[&<>"']/g, function (ch) {
    return { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[ch];
  });
}

// The host hands the view the same result the model saw: structuredContent when
// the tool declared one, otherwise the text block parsed as JSON.
function unwrap(result) {
  if (!result) return null;
  if (result.structuredContent) return result.structuredContent;
  const text = (result.content || []).filter(function (c) { return c && c.type === "text"; })[0];
  if (!text || !text.text) return null;
  try { return JSON.parse(text.text); } catch (e) { return null; }
}

function rows(env) {
  if (!env) return [];
  const data = env.data === undefined ? env : env.data;
  const list = (data && (data.entities || data.results || data.items)) || [];
  return Array.isArray(list) ? list : [];
}

function propsOf(entity) {
  const props = entity.properties || {};
  return Object.keys(props).slice(0, 4).filter(function (key) {
    const value = props[key];
    return value != null && typeof value !== "object";
  }).map(function (key) {
    return '<span class="prop"><b>' + esc(key) + "</b> " + esc(props[key]) + "</span>";
  }).join("");
}

function setStatus(text, isError) {
  statusEl.textContent = text;
  statusEl.className = isError ? "status err" : "status";
  statusEl.hidden = !text;
}

function describeEdge(edge) {
  const kind = edge.relationship_type || edge.type || "related";
  const connected = edge.connected_entity || edge.target || edge.source || {};
  const other = connected.name || edge.target_name || edge.source_name || edge.entity_name || "";
  return other ? kind + " → " + other : kind;
}

function collectEdges(env) {
  const data = env && env.data === undefined ? env : env && env.data;
  if (!data) return [];
  const out = [];
  ["outgoing", "incoming"].forEach(function (key) {
    (data[key] || []).forEach(function (edge) { out.push(edge); });
  });
  (data.edges || data.relationships || []).forEach(function (edge) { out.push(edge); });
  return out;
}

async function loadEdges(card, button, entityId) {
  button.disabled = true;
  button.textContent = "Loading…";
  try {
    const result = await app.callServerTool({
      name: "` + appsUIToolName + `",
      arguments: { action: "edges", entity_id: entityId }
    });
    const edges = collectEdges(unwrap(result));
    const list = document.createElement("ul");
    list.className = "edges";
    if (!edges.length) {
      list.innerHTML = "<li>No relationships.</li>";
    } else {
      edges.slice(0, 8).forEach(function (edge) {
        const item = document.createElement("li");
        item.textContent = describeEdge(edge);
        list.appendChild(item);
      });
      if (edges.length > 8) {
        const more = document.createElement("li");
        more.textContent = "+" + (edges.length - 8) + " more";
        list.appendChild(more);
      }
    }
    card.appendChild(list);
    button.remove();
  } catch (e) {
    button.disabled = false;
    button.textContent = "Relationships";
    setStatus("Could not load relationships.", true);
  }
}

function card(entity) {
  const item = document.createElement("li");
  const type = entity.type_name || entity.type || "";
  const key = entity.key || "";
  const id = entity.entity_id || entity.id || "";
  const name = entity.name || (entity.properties && (entity.properties.name || entity.properties.title)) || type || "Untitled";
  item.innerHTML =
    '<p class="name">' + esc(name) + "</p>" +
    '<div class="meta">' +
      (type ? '<span class="pill">' + esc(type) + "</span>" : "") +
      (key ? '<span class="key">' + esc(key) + "</span>" : "") +
    "</div>" +
    '<div class="props">' + propsOf(entity) + "</div>" +
    '<div class="actions"></div>';

  const actions = item.querySelector(".actions");
  if (id) {
    const edgesButton = document.createElement("button");
    edgesButton.type = "button";
    edgesButton.textContent = "Relationships";
    edgesButton.addEventListener("click", function () { loadEdges(item, edgesButton, id); });
    actions.appendChild(edgesButton);
  }
  if (id && WEB_UI) {
    const openButton = document.createElement("button");
    openButton.type = "button";
    openButton.textContent = "Open in Memory";
    openButton.addEventListener("click", function () {
      app.openLink({ url: WEB_UI + "/objects/" + encodeURIComponent(id) }).catch(function () {
        setStatus("Could not open the link.", true);
      });
    });
    actions.appendChild(openButton);
  }
  return item;
}

function render(entities) {
  cardsEl.textContent = "";
  countEl.textContent = entities.length ? entities.length + " shown" : "";
  if (!entities.length) {
    setStatus("No entities in this result.", false);
    return;
  }
  setStatus("", false);
  entities.forEach(function (entity) { cardsEl.appendChild(card(entity)); });
}

app.ontoolresult = function (result) {
  const env = unwrap(result);
  if (env && env.ok === false) {
    setStatus(env.error || "The tool reported an error.", true);
    return;
  }
  render(rows(env));
};

app.onhostcontextchanged = applyHostStyles;

app.connect().then(function () {
  applyHostStyles(app.getHostContext());
}).catch(function () {
  setStatus("Could not connect to the host.", true);
});
</script>
</body>
</html>
`
