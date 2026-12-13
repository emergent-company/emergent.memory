@testable import Memory
import SwiftUI
import Testing

/// What a SwiftUI view builds, in the order it declares it — the structural
/// counterpart to the snapshot catalogue's pixels.
///
/// ## Why reflection and not the UIKit tree
///
/// A `UIHostingController`'s backing view has **no subviews** on iOS 27
/// (measured: `_UIHostingView<AnyView>` with `subviews.count == 0`), and
/// `accessibilityIdentifier` never reaches a `UIView` a unit test can walk.
/// Reflecting the view value does work: SwiftUI keeps a view's children as
/// stored properties (`VStack._tree.root` → `TupleView.value` → the tuple), so
/// declaration order survives into the value tree. Modifiers are
/// `ModifiedContent.content`; `if`/`switch` become `_ConditionalContent`, whose
/// stored branch is the one that renders.
///
/// ## What it records
///
/// The app's own views (a `Memory.` type conforming to `View`), plus `Text` so a
/// test can prove a line is still drawn. Recording a view does not hide its
/// children: the walk opens an **app** view's `body` so a whole turn
/// ("bubble + footer") counts the copy affordances inside both. SwiftUI
/// primitives are never opened — `Text.body` traps with "body() should not be
/// called on Text" — they are recorded and skipped.
///
/// ## Failure mode
///
/// A SwiftUI release that reshapes these wrappers would make the walk find
/// nothing, and `count("CopyButton") == 1` would fail loudly rather than pass
/// vacuously. A walk that cannot get past the root records an issue, so a test
/// never asserts against a silently empty leaf list.
struct ViewComposition {
    /// App views and `Text`, depth-first in declaration order. Duplicates are
    /// kept: two copy buttons appear twice.
    let leaves: [String]
    /// How many values the walk visited. Only a sanity signal that a body was
    /// actually reflected.
    let nodes: Int

    func count(_ type: String) -> Int {
        leaves.filter { $0 == type }.count
    }

    func contains(_ type: String) -> Bool {
        leaves.contains(type)
    }

    func firstIndex(of type: String) -> Int? {
        leaves.firstIndex(of: type)
    }

    /// Whether `first` is declared before `second`. False when either is absent,
    /// so a caller must assert presence separately.
    func precedes(_ first: String, _ second: String) -> Bool {
        guard let firstSlot = firstIndex(of: first), let secondSlot = firstIndex(of: second) else { return false }
        return firstSlot < secondSlot
    }
}

@MainActor
extension View {
    /// The composition of this view. Pass a concrete view, never `AnyView`:
    /// an erased view cannot be unwrapped, and the walk records an issue
    /// instead of guessing.
    func composition() -> ViewComposition {
        ViewComposition.of(self)
    }
}

extension ViewComposition {
    /// The deepest wrapper level the walk follows before giving up. A body
    /// nests about eight wrappers before its own children and an app view adds
    /// a body chain of its own, so the budget is generous; the node cap, not
    /// this, is what stops a pathological tree.
    private static let maxDepth = 32
    /// A global budget so a cyclic or enormous tree cannot hang a test run.
    private static let maxNodes = 8000

    @MainActor
    fileprivate static func of(_ view: some View) -> ViewComposition {
        var names: [String] = []
        var nodes = 0

        // A container (`VStack`, `ForEach`) carries its children directly; a
        // leaf view (`ChatMessageBubble`) carries only its inputs, and its
        // composition is `body`. Try the value first, then the body.
        walk(view, into: &names, nodes: &nodes, depth: 0)
        if names.isEmpty, !isErased(type(of: view)) {
            walk(view.body, into: &names, nodes: &nodes, depth: 0)
        }

        if nodes <= 1 {
            Issue.record("ViewComposition could not read \(type(of: view))'s value tree — pass a concrete view, and update the walk if SwiftUI changed its wrappers")
        }
        return ViewComposition(leaves: names, nodes: nodes)
    }

    /// Walks one value. Returns whether it recorded this value as a leaf, so the
    /// caller knows the subtree ended there.
    private static func walk(
        _ value: Any,
        into names: inout [String],
        nodes: inout Int,
        depth: Int
    ) -> Bool {
        guard depth <= maxDepth, nodes < maxNodes else { return false }
        nodes += 1

        let mirror = Mirror(reflecting: value)
        // The root is the view under test, never a child of it: record what it
        // *builds*, so a leaf view's own name does not shadow its body.
        if depth > 0, let name = recordedName(of: mirror.subjectType) {
            names.append(name)
            // Open an app view's body so nested chrome is counted; never open a
            // SwiftUI primitive (`Text.body` traps).
            if isAppView(mirror.subjectType), let child = value as? any View {
                walk(child.body, into: &names, nodes: &nodes, depth: depth + 1)
            }
            return true
        }
        for child in mirror.children {
            walk(child.value, into: &names, nodes: &nodes, depth: depth + 1)
        }
        return false
    }

    /// The name to record for `type`, or nil when it is a wrapper to descend
    /// through.
    private static func recordedName(of type: Any.Type) -> String? {
        let full = String(reflecting: type) // e.g. "Memory.CopyButton"
        if full.hasPrefix("SwiftUI.") {
            return full == "SwiftUI.Text" ? "Text" : nil
        }
        guard isAppView(type) else { return nil }
        // Drop the module and any enclosing-type path: "Memory.Chat.CopyButton".
        let bare = full.split(separator: "<").first.map(String.init) ?? full
        return bare.split(separator: ".").last.map(String.init) ?? bare
    }

    /// Whether `type` is one of the app's own views, whose `body` is safe to
    /// read.
    private static func isAppView(_ type: Any.Type) -> Bool {
        String(reflecting: type).hasPrefix("Memory.") && type is any View.Type
    }

    /// Whether `type` erases its content (`AnyView`), whose `body` is `Never`
    /// and traps when read.
    private static func isErased(_ type: Any.Type) -> Bool {
        String(reflecting: type).hasPrefix("SwiftUI.AnyView")
    }
}
