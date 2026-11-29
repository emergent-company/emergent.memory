package catalog

// RootTypeName is the single reserved root of every project's object-type tree.
//
// It is the one literal in the server: the type model aliases it
// (schemas.RootTypeName), catalog.Load verifies the shipped vocabulary has
// exactly one parentless type and that it is this name, and
// scripts/preflight/type-root-literal.sh fails the build when a comparison
// against "Thing" appears outside this package (or the alias that names it).
//
// The root is reserved by name and implicit: it resolves as a parent and as a
// terminal ancestor in every project whether or not it is installed, and it is
// never offered to extraction merely because it is the root (design D3).
const RootTypeName = "Thing"
