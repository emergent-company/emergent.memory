package main

import (
	"context"
	"io"

	"github.com/a-h/templ"
	components "github.com/emergent-company/emergent.memory/apps/web-ui/components"
	"github.com/emergent-company/go-daisy/components/form"
	ui "github.com/emergent-company/go-daisy/components/ui"
)

// gallerySeed returns the hand-maintained catalog seed: every reusable
// components/ package entry (L1 domain adapters + L2 app composites) and a
// curated subset of the go-daisy primitives the app renders (L0). A package-main
// composite earns a place only when reused across two or more page features or
// when it encapsulates an invariant; today none qualify, and the exclusion of
// single-page exported helpers (e.g. BoardColumns) is test-pinned.
//
// Fixtures are inert: href="#", type="button" buttons, no live endpoint ids,
// no real mutation wiring. Components with no curated fixture get an authored
// zero-value closure whose emptiness/panic is flagged "needs fixture".
// galleryPromptModels is the model picker fixture shared by the prompt-bar
// stories: providers grouped with their glyph and context metadata.
func galleryPromptModels() []form.PromptBarPickerItem {
	return []form.PromptBarPickerItem{
		{Value: "deepseek/v4-flash", Label: "DeepSeek V4 Flash", Icon: "lucide--brain-circuit", Group: "DeepSeek", Meta: "1M", Selected: true},
		{Value: "openai/gpt-5.4", Label: "GPT-5.4", Icon: "lucide--cpu", Group: "OpenAI", Meta: "400k"},
		{Value: "anthropic/claude-sonnet-4.5", Label: "Claude Sonnet 4.5", Icon: "lucide--sparkles", Group: "Anthropic", Meta: "200k"},
	}
}

func gallerySeed() []GalleryEntry {
	return []GalleryEntry{
		// --- components/ package: domain adapters (L1) ---
		{
			ID: "StatusBadge", Slug: "status-badge", Name: "StatusBadge", Layer: LayerAdapter,
			Category: "Badges", Subcategory: "status", SourceFile: "components/badge.templ",
			PropsType:   "StatusBadgeOpts",
			Description: "A status badge from an explicit intent; the caller maps its domain status vocabulary to an intent and icon.",
			Render: func() templ.Component {
				return components.StatusBadge("Ready", ui.BadgeSuccess, "lucide--circle-check")
			},
			Stories: map[string]func() templ.Component{
				"warning": func() templ.Component {
					return components.StatusBadge("Pending", ui.BadgeWarning, "lucide--triangle-alert")
				},
				"error": func() templ.Component { return components.StatusBadge("Failed", ui.BadgeError, "lucide--circle-x") },
			},
		},
		{
			ID: "BadgeWithClass", Slug: "badge-with-class", Name: "BadgeWithClass", Layer: LayerAdapter,
			Category: "Badges", Subcategory: "utility hook", SourceFile: "components/badge.templ",
			PropsType:   "BadgeWithClassProps (ui.BadgeProps + Class string)",
			Description: "A DaisyUI badge whose class list accepts a caller utility. It exists because ui.Badge spreads Attrs after its own class attribute, so a class passed through Attrs is dropped (#855); delete it when go-daisy #150 adds BadgeProps.Class.",
			Render: func() templ.Component {
				return components.BadgeWithClass(components.BadgeWithClassProps{
					BadgeProps: ui.BadgeProps{Label: "3", Variant: ui.BadgeError, Size: ui.BadgeSizeXS},
					Class:      "ml-1",
				})
			},
			Stories: map[string]func() templ.Component{
				"link": func() templ.Component {
					return components.BadgeWithClass(components.BadgeWithClassProps{
						BadgeProps: ui.BadgeProps{Label: "run", Variant: ui.BadgeGhost, Href: "#", DirectLabel: true},
						Class:      "hover:opacity-70",
					})
				},
			},
		},
		{
			ID: "AlertWithClass", Slug: "alert-with-class", Name: "AlertWithClass", Layer: LayerAdapter,
			Category: "Feedback", Subcategory: "banner", SourceFile: "components/alert.templ",
			PropsType:   "AlertWithClassProps (ui.AlertProps + Class string)",
			Description: "A DaisyUI alert banner whose class list accepts a caller utility. It exists because ui.Alert spreads Attrs after its own class attribute, so a class passed through Attrs is dropped (#855); delete it when go-daisy #150 adds AlertProps.Class.",
			Render: func() templ.Component {
				return components.AlertWithClass(components.AlertWithClassProps{
					AlertProps: ui.AlertProps{
						Type:    ui.AlertError,
						Style:   ui.AlertStyleOutline,
						Icon:    "lucide--circle-x",
						Message: "This run failed: upstream timeout",
					},
					Class: "mb-4",
				})
			},
		},
		{
			ID: "MetaRow", Slug: "meta-row", Name: "MetaRow", Layer: LayerAdapter,
			Category: "Metadata", Subcategory: "definition-list", SourceFile: "components/meta.templ",
			PropsType:   "MetaRowOpts",
			Description: "One label/value pair of a definition list; the single definition of the meta row label style.",
			Render: func() templ.Component {
				return components.MetaRow("Project", "memory")
			},
		},

		// --- components/ package: app composites (L2) ---
		{
			ID: "PanelCard", Slug: "panel-card", Name: "PanelCard", Layer: LayerComposite,
			Category: "Cards", Subcategory: "panel", SourceFile: "components/panel.templ",
			PropsType:   "extraClass string, attrs templ.Attributes, opts ...PanelCardOpt",
			Description: "The standard bordered panel with the shared body padding.",
			Render: func() templ.Component {
				return withChildren(components.PanelCard("", nil), templ.Raw(`<p class="text-sm">Sample panel content</p>`))
			},
		},
		{
			ID: "CardHeader", Slug: "card-header", Name: "CardHeader", Layer: LayerComposite,
			Category: "Cards", Subcategory: "header", SourceFile: "components/card_header.templ",
			PropsType:   "Action templ.Component, Class string, Attrs templ.Attributes",
			Description: "A card/panel title-and-action header: the action sits in the second column from sm up and drops below the title, full width, on mobile.",
			Render: func() templ.Component {
				action := withChildren(ui.Button(ui.ButtonProps{
					Type:    ui.ButtonTypeButton,
					Variant: ui.ButtonPrimary,
					Size:    ui.ButtonSM,
				}), templ.Raw("Action"))
				return withChildren(components.CardHeader(components.CardHeaderProps{Action: action}),
					templ.Raw(`<h2 class="text-base font-semibold">Card title</h2>`))
			},
		},
		{
			ID: "TableCard", Slug: "table-card", Name: "TableCard", Layer: LayerComposite,
			Category: "Cards", Subcategory: "table", SourceFile: "components/table.templ",
			PropsType:   "attrs templ.Attributes",
			Description: "The bordered card that wraps a list table; the body carries no padding so the table meets the edges.",
			Render: func() templ.Component {
				return withChildren(components.TableCard(nil), templ.Raw(`
					<table class="table table-sm">
						<thead><tr><th>Name</th><th>Type</th></tr></thead>
						<tbody>
							<tr><td>memory</td><td>project</td></tr>
							<tr><td>voice-key</td><td>credential</td></tr>
						</tbody>
					</table>`))
			},
		},
		{
			ID: "MetaGrid", Slug: "meta-grid", Name: "MetaGrid", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "definition-list", SourceFile: "components/meta.templ",
			PropsType:   "MetaGridOpts",
			Description: "A definition-list grid of MetaRow / MetaRowCustom cells with a single layout definition.",
			Render: func() templ.Component {
				return withChildren(components.MetaGrid(),
					join(components.MetaRow("Project", "memory"), components.MetaRow("ID", "abc-123", components.MetaRowOpts{Mono: true})))
			},
		},
		{
			ID: "MetaRowCustom", Slug: "meta-row-custom", Name: "MetaRowCustom", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "definition-list", SourceFile: "components/meta.templ",
			PropsType:   "MetaRowOpts",
			Description: "A meta label with caller-supplied content in the value slot.",
			Render: func() templ.Component {
				return withChildren(components.MetaRowCustom("Status"), templ.Raw(`<span class="text-sm">Ready</span>`))
			},
		},
		{
			ID: "PropertyTable", Slug: "property-table", Name: "PropertyTable", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "property-table", SourceFile: "components/property_table.templ",
			PropsType:   "PropertyTableOpts",
			Description: "A record's fields as the app's small two-column lookup table: the label in a row header, the value in the cell beside it.",
			Render: func() templ.Component {
				row := func(label, value string) templ.Component {
					return withChildren(components.PropertyTableRow(label), templ.Raw(value))
				}
				return withChildren(components.PropertyTable(components.PropertyTableOpts{TestID: "gallery-property-table"}),
					join(row("Model", "litellm/deepseek-v4-flash"), row("Visibility", "project")))
			},
		},
		{
			ID: "PropertyTableRow", Slug: "property-table-row", Name: "PropertyTableRow", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "property-table", SourceFile: "components/property_table.templ",
			PropsType:   "PropertyTableRowOpts",
			Description: "One label/value row of a PropertyTable; the value slot accepts any component (a badge, mono text).",
			Render: func() templ.Component {
				return withChildren(components.PropertyTableRow("Model"), templ.Raw("litellm/deepseek-v4-flash"))
			},
		},
		{
			ID: "EmptyDash", Slug: "empty-dash", Name: "EmptyDash", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "fallback", SourceFile: "components/meta.templ",
			PropsType:   "—",
			Description: "The muted em-dash fallback for an absent value.",
			Render:      func() templ.Component { return components.EmptyDash() },
		},
		{
			ID: "MetaChip", Slug: "meta-chip", Name: "MetaChip", Layer: LayerComposite,
			Category: "Metadata", Subcategory: "chip", SourceFile: "components/chip.templ",
			PropsType:   "icon, text string",
			Description: "An inline icon-plus-text metadata chip.",
			Render:      func() templ.Component { return components.MetaChip("lucide--wrench", "3 tools") },
		},
		{
			ID: "LinkRow", Slug: "link-row", Name: "LinkRow", Layer: LayerComposite,
			Category: "Lists", Subcategory: "row", SourceFile: "components/list.templ",
			PropsType:   "href templ.SafeURL, leading templ.Component, title, meta string",
			Description: "A clickable list-page row: leading tile, title/meta column, trailing content, and an automatic chevron.",
			Render: func() templ.Component {
				leading := templ.Raw(`<span class="grid size-9 shrink-0 place-items-center rounded-box bg-primary/10 text-primary"><span class="iconify lucide--box size-4" aria-hidden="true"></span></span>`)
				return components.LinkRow(templ.SafeURL("#"), leading, "Object one", "person · 2h ago", components.LinkRowOpts{})
			},
		},
		{
			ID: "SubNav", Slug: "sub-nav", Name: "SubNav", Layer: LayerComposite,
			Category: "Navigation", Subcategory: "rail", SourceFile: "components/nav.templ",
			PropsType:   "label string",
			Description: "A sub-navigation rail: horizontal on small screens, vertical on desktop.",
			Render: func() templ.Component {
				return withChildren(components.SubNav("Sections"),
					join(components.SubNavItem("#", true, "lucide--layout-dashboard", "Dashboard"),
						components.SubNavItem("#", false, "lucide--box", "Sandbox")))
			},
		},
		{
			ID: "SubNavItem", Slug: "sub-nav-item", Name: "SubNavItem", Layer: LayerComposite,
			Category: "Navigation", Subcategory: "item", SourceFile: "components/nav.templ",
			PropsType:   "href string, isActive bool, icon, label string",
			Description: "One sub-navigation entry, marking the active destination.",
			Render: func() templ.Component {
				return components.SubNavItem("#", true, "lucide--layout-dashboard", "Dashboard")
			},
		},
		{
			ID: "SettingsRail", Slug: "settings-rail", Name: "SettingsRail", Layer: LayerComposite,
			Category: "Navigation", Subcategory: "rail", SourceFile: "components/nav.templ",
			PropsType:   "[]RailItem",
			Description: "A data-driven sub-navigation rail: the SubNav wrapper plus one SubNavItem per plain item.",
			Render: func() templ.Component {
				return components.SettingsRail("Settings sections", "general", []components.RailItem{
					{Key: "general", Href: "#", Icon: "lucide--settings", Label: "General"},
					{Key: "voice", Href: "#", Icon: "lucide--mic", Label: "Voice"},
				})
			},
		},
		{
			ID: "ToggleField", Slug: "toggle-field", Name: "ToggleField", Layer: LayerComposite,
			Category: "Forms", Subcategory: "toggle", SourceFile: "components/form.templ",
			PropsType:   "name, label, tip string, checked bool, attrs templ.Attributes",
			Description: "A settings row pairing a toggle with a label and optional explanatory tip.",
			Render: func() templ.Component {
				return components.ToggleField("gallery-demo", "Enable feature", "Master switch for the feature.", true, nil)
			},
		},
		{
			ID: "HelpTip", Slug: "help-tip", Name: "HelpTip", Layer: LayerComposite,
			Category: "Forms", Subcategory: "tooltip", SourceFile: "components/help_tip.templ",
			PropsType:   "tip string, HelpTipProps{Position, ID}",
			Description: "An info tooltip that also exposes its text to assistive tech: a visually-hidden description a control references, or a focusable note.",
			Render: func() templ.Component {
				return components.HelpTip("Deploys take ~2 minutes", components.HelpTipProps{ID: "gallery-help-tip"})
			},
		},
		{
			ID: "SelectOptionGroups", Slug: "select-option-groups", Name: "SelectOptionGroups", Layer: LayerComposite,
			Category: "Forms", Subcategory: "select", SourceFile: "components/form.templ",
			PropsType:   "[]SelectOptionGroup",
			Description: "Grouped options for a select control.",
			Render: func() templ.Component {
				return components.SelectOptionGroups([]components.SelectOptionGroup{
					{Label: "openai", Options: []components.SelectOption{{Value: "openai/gpt-4o", Label: "gpt-4o", Selected: true}}},
					{Label: "anthropic", Options: []components.SelectOption{{Value: "anthropic/claude", Label: "claude"}}},
				})
			},
		},
		{
			ID: "SaveChangesButton", Slug: "save-changes-button", Name: "SaveChangesButton", Layer: LayerComposite,
			Category: "Forms", Subcategory: "submit", SourceFile: "components/form.templ",
			PropsType:   "—",
			Description: "The shared primary submit button every settings and mutation form footer uses.",
			Render:      func() templ.Component { return components.SaveChangesButton() },
		},
		{
			ID: "InlineFormActions", Slug: "inline-form-actions", Name: "InlineFormActions", Layer: LayerComposite,
			Category: "Forms", Subcategory: "footer", SourceFile: "components/form.templ",
			PropsType:   "InlineFormActionsProps",
			Description: "The action row that ends an in-form form: main actions on the right, inline under the last field (StickyFormActions is the pinned variant).",
			Render: func() templ.Component {
				return withChildren(components.InlineFormActions(components.InlineFormActionsProps{}),
					join(
						withChildren(ui.Button(ui.ButtonProps{Type: ui.ButtonTypeButton, Variant: ui.ButtonGhost, Size: ui.ButtonSM}), templ.Raw("Cancel")),
						components.SaveChangesButton(),
					))
			},
		},
		{
			ID: "StickyFormActions", Slug: "sticky-form-actions", Name: "StickyFormActions", Layer: LayerComposite,
			Category: "Forms", Subcategory: "footer", SourceFile: "components/form.templ",
			PropsType:   "StickyFormActionsProps",
			Description: "The pinned footer for a page-level form: sticky to the bottom of the scroll area while the form is taller than the viewport, inline once it fits.",
			Render: func() templ.Component {
				return withChildren(components.StickyFormActions(components.StickyFormActionsProps{}),
					join(
						withChildren(ui.Button(ui.ButtonProps{Type: ui.ButtonTypeButton, Variant: ui.ButtonGhost, Size: ui.ButtonSM}), templ.Raw("Cancel")),
						components.SaveChangesButton(),
					))
			},
		},
		{
			ID: "IconCircle", Slug: "icon-circle", Name: "IconCircle", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "icon", SourceFile: "components/confirm.templ",
			PropsType:   "icon string, IconCircleTone",
			Description: "The tinted status circle that leads a dialog or callout heading: a 10×10 circle holding one icon, in a closed tone set.",
			Render: func() templ.Component {
				return components.IconCircle("lucide--trash-2", components.IconCircleToneError)
			},
			Stories: map[string]func() templ.Component{
				"error": func() templ.Component {
					return components.IconCircle("lucide--trash-2", components.IconCircleToneError)
				},
				"warning": func() templ.Component {
					return components.IconCircle("lucide--refresh-cw", components.IconCircleToneWarning)
				},
				"primary": func() templ.Component {
					return components.IconCircle("lucide--git-branch", components.IconCircleTonePrimary)
				},
				"info": func() templ.Component {
					return components.IconCircle("lucide--info", components.IconCircleToneInfo)
				},
				"success": func() templ.Component {
					return components.IconCircle("lucide--circle-check", components.IconCircleToneSuccess)
				},
			},
		},
		{
			ID: "DeleteWarning", Slug: "delete-warning", Name: "DeleteWarning", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "text", SourceFile: "components/confirm.templ",
			PropsType:   "DeleteWarningProps",
			Description: "The delete-confirm detail paragraph shared by destructive dialogs.",
			Render: func() templ.Component {
				return components.DeleteWarning("my skill", "and its content. Irreversible.")
			},
		},
		{
			ID: "SnippetCard", Slug: "snippet-card", Name: "SnippetCard", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "code", SourceFile: "components/snippet.templ",
			PropsType:   "label, value string",
			Description: "A client-configuration snippet with a copy control.",
			Render: func() templ.Component {
				return components.SnippetCard("Claude Desktop", `{"mcpServers":{"memory":{"url":"https://example.invalid"}}}`)
			},
		},
		{
			ID: "SecretRevealModal", Slug: "secret-reveal-modal", Name: "SecretRevealModal", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "secret", SourceFile: "components/secret.templ",
			PropsType:   "SecretRevealProps",
			Description: "The one-time secret reveal as a modal dialog.",
			// The catalog's one overlay entry: it needs app.js to open, so it is
			// marked interactive and opens on its "open" story, which sets
			// AutoOpen. The default render stays closed (AutoOpen false).
			Interactive:    true,
			DefaultVariant: "open",
			Render: func() templ.Component {
				return components.SecretRevealModal(secretRevealFixtureProps(false))
			},
			Stories: map[string]func() templ.Component{
				"open": func() templ.Component {
					return components.SecretRevealModal(secretRevealFixtureProps(true))
				},
			},
		},
		{
			ID: "AlertModal", Slug: "alert-modal", Name: "AlertModal", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "dialog", SourceFile: "components/alert_modal.templ",
			PropsType:   "attrs templ.Attributes",
			Description: "The app-wide result dialog MemoryApp.alert(kind, title, message) fills and opens in place; provider/model test outcomes stay readable instead of a transient toast.",
			// A native <dialog> is closed on render, so the preview needs app.js
			// to auto-open it. The default render stays closed; the "open" story
			// passes DialogAutoOpen, mirroring SecretRevealModal.
			Interactive:    true,
			DefaultVariant: "open",
			Render:         func() templ.Component { return components.AlertModal(nil) },
			Stories: map[string]func() templ.Component{
				"open": func() templ.Component { return components.AlertModal(components.DialogAutoOpen()) },
			},
		},
		{
			ID: "ApprovalCard", Slug: "approval-card", Name: "ApprovalCard", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "approval", SourceFile: "components/approval_card.templ",
			PropsType:   "ApprovalCardProps",
			Description: "The canonical pending-approval card: the gated tool, its redacted arguments, an optional decision badge, and the decision controls.",
			Render: func() templ.Component {
				return components.ApprovalCard(components.ApprovalCardProps{
					ToolName: "web_search",
					ArgsJSON: `{"query": "memory platform release notes"}`,
					Attrs:    templ.Attributes{"data-testid": "gallery-approval"},
				})
			},
			Stories: map[string]func() templ.Component{
				"approved": func() templ.Component {
					return components.ApprovalCard(components.ApprovalCardProps{
						ToolName: "set_field",
						Decision: "approved",
						Message:  "Approved after review.",
						Mode:     components.ApprovalCardDecided,
					})
				},
				"rejected": func() templ.Component {
					return components.ApprovalCard(components.ApprovalCardProps{
						ToolName: "set_field",
						Decision: "rejected",
						Message:  "The proposed value is out of scope.",
						Mode:     components.ApprovalCardDecided,
					})
				},
			},
		},
		{
			ID: "QuestionCard", Slug: "question-card", Name: "QuestionCard", Layer: LayerComposite,
			Category: "Feedback", Subcategory: "question", SourceFile: "components/question_card.templ",
			PropsType:   "QuestionCardProps",
			Description: "The canonical pending-question card: the prompt, the answer controls (choice rows or free text), and the submit footer.",
			Render: func() templ.Component {
				return components.QuestionCard(components.QuestionCardProps{
					Prompt: "Which environment should I deploy to?",
					Options: []components.QuestionCardOption{
						{Label: "Staging", Value: "staging", Description: "The staging cluster"},
						{Label: "Production", Value: "production"},
					},
					Attrs: templ.Attributes{"data-testid": "gallery-question"},
				})
			},
			Stories: map[string]func() templ.Component{
				"free-text": func() templ.Component {
					return components.QuestionCard(components.QuestionCardProps{
						Prompt: "What should the new project be called?",
						Text:   &components.QuestionCardText{Placeholder: "Project name", MaxLength: 120, AriaLabel: "Project name"},
					})
				},
				"answered": func() templ.Component {
					return components.QuestionCard(components.QuestionCardProps{
						Prompt:   "Which environment should I deploy to?",
						Options:  []components.QuestionCardOption{{Label: "Staging", Value: "staging"}},
						Mode:     components.QuestionCardAnswered,
						Selected: []string{"staging"},
					})
				},
			},
		},

		// --- go-daisy primitives (L0) — curated subset ---
		{
			ID: "PromptBar", Slug: "prompt-bar", Name: "PromptBar — Paseo", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "form", SourceFile: "<go-daisy form>",
			PropsType:   "PromptBarProps",
			Description: "Paseo's real composer: combined model picker, thinking picker, voice controls, and send/stop.",
			Render: func() templ.Component {
				return form.PromptBar(form.PromptBarProps{
					Placeholder:      "Message the agent, tag @files, or use /commands and /skills",
					Models:           galleryPromptModels(),
					SelectedModel:    "DeepSeek V4 Flash",
					ModelName:        "model",
					AllowEmptySubmit: true,
					LeftSlot: form.PromptBarPicker(form.PromptBarPickerProps{
						Label:    "Select thinking option (High)",
						Icon:     "lucide--brain",
						Selected: "High",
						Name:     "thinking",
						Items: []form.PromptBarPickerItem{
							{Value: "low", Label: "Low"},
							{Value: "medium", Label: "Medium"},
							{Value: "high", Label: "High", Selected: true},
							{Value: "max", Label: "Max"},
						},
					}),
					ShowVoice: true,
					Attrs:     templ.Attributes{"data-testid": "gallery-prompt-bar"},
				})
			},
			Stories: map[string]func() templ.Component{
				"running": func() templ.Component {
					return form.PromptBar(form.PromptBarProps{
						Placeholder:   "Message the agent, tag @files, or use /commands and /skills",
						Models:        galleryPromptModels(),
						SelectedModel: "DeepSeek V4 Flash",
						ModelName:     "model",
						Running:       true,
						ShowVoice:     true,
						Attrs:         templ.Attributes{"data-testid": "gallery-prompt-bar-running"},
					})
				},
			},
		},
		{
			ID: "Button", Slug: "button", Name: "Button", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "action", SourceFile: "<go-daisy ui>",
			PropsType:   "ButtonProps",
			Description: "A full-featured daisyUI button using typed props.",
			Render: func() templ.Component {
				return withChildren(ui.Button(ui.ButtonProps{Type: ui.ButtonTypeButton, Variant: ui.ButtonPrimary, Size: ui.ButtonSM, Icon: "lucide--save"}), templ.Raw("Save changes"))
			},
		},
		{
			ID: "Badge", Slug: "badge", Name: "Badge", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "badge", SourceFile: "<go-daisy ui>",
			PropsType:   "BadgeProps",
			Description: "A daisyUI badge with intent, style, size, icon, and dot variants.",
			Render: func() templ.Component {
				return ui.Badge(ui.BadgeProps{Label: "Ready", Variant: ui.BadgeSuccess, Size: ui.BadgeSizeSM, Icon: "lucide--circle-check"})
			},
		},
		{
			ID: "CardRaw", Slug: "card-raw", Name: "CardRaw", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "card", SourceFile: "<go-daisy ui>",
			PropsType:   "CardRawProps",
			Description: "A raw card with explicit card/body classes.",
			Render: func() templ.Component {
				return withChildren(ui.CardRaw(ui.CardRawProps{BodyClass: "memory-density-comfortable"}), templ.Raw(`<p class="text-sm">Card content</p>`))
			},
		},
		{
			ID: "IconSpan", Slug: "icon-span", Name: "IconSpan", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "icon", SourceFile: "<go-daisy ui>",
			PropsType:   "name, size string, color ...string",
			Description: "An Iconify icon span with configurable size and optional color.",
			Render:      func() templ.Component { return ui.IconSpan("lucide--box", "size-5") },
		},
		{
			ID: "IconTile", Slug: "icon-tile", Name: "IconTile", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "icon", SourceFile: "<go-daisy ui>",
			PropsType:   "IconTileProps",
			Description: "A colored rounded-square icon tile holding an icon.",
			Render: func() templ.Component {
				return ui.IconTile("lucide--key-round", ui.IconTileProps{Tone: "primary"})
			},
		},
		{
			ID: "Alert", Slug: "alert", Name: "Alert", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "feedback", SourceFile: "<go-daisy ui>",
			PropsType:   "AlertProps",
			Description: "A daisyUI alert banner.",
			Render: func() templ.Component {
				return ui.Alert(ui.AlertProps{Type: ui.AlertWarning, Style: ui.AlertStyleOutline, Icon: "lucide--triangle-alert", Message: "Something needs attention"})
			},
		},
		{
			ID: "Eyebrow", Slug: "eyebrow", Name: "Eyebrow", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "heading", SourceFile: "<go-daisy ui>",
			PropsType:   "EyebrowProps",
			Description: "An uppercase kicker label above a section heading or value.",
			Render: func() templ.Component {
				return ui.Eyebrow("Overview", ui.EyebrowProps{Size: "text-xs"})
			},
		},
		{
			ID: "InfoTip", Slug: "info-tip", Name: "InfoTip", Layer: LayerDaisy,
			Category: "go-daisy", Subcategory: "tooltip", SourceFile: "<go-daisy ui>",
			PropsType:   "InfoTipProps",
			Description: "A CSS-only daisyUI tooltip wrapping an info icon.",
			Render:      func() templ.Component { return ui.InfoTip("Deploys take ~2 minutes") },
		},
	}
}

// secretRevealFixtureProps builds inert sample props for the secret reveal
// dialog. autoOpen sets the dialog's AutoOpen flag (used only by the
// interactive "open" story). It carries no live endpoint ids so the preview
// cannot mutate the backend.
func secretRevealFixtureProps(autoOpen bool) components.SecretRevealProps {
	return components.SecretRevealProps{
		Heading:    "MCP share created",
		Name:       "share-a",
		SecretID:   "gallery-secret",
		Secret:     "emt_this-is-an-inert-sample-value",
		CopyLabel:  "Copy key",
		EndpointID: "gallery-endpoint",
		Endpoint:   "https://example.invalid/mcp",
		Warning:    "This key will not be shown again.",
		DialogID:   "gallery-reveal-modal",
		Snippets:   templ.Raw(`<div class="snippet-slot">{"mcpServers":{"memory":{"url":"https://example.invalid/mcp"}}}</div>`),
		AutoOpen:   autoOpen,
	}
}

// withChildren wraps a component so it renders with the given child content.
func withChildren(c templ.Component, child templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		return c.Render(templ.WithChildren(ctx, child), w)
	})
}

// join renders a sequence of components as one component.
func join(comps ...templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		for _, c := range comps {
			if err := c.Render(ctx, w); err != nil {
				return err
			}
		}
		return nil
	})
}
