package schemas

import "github.com/emergent-company/emergent.memory/domain/catalog"

// RootTypeName is the single reserved root of every project's object-type
// tree. It aliases catalog.RootTypeName so the literal lives in exactly one
// package — the one that owns the shipped vocabulary and validates it — while
// every caller in the type model compares against this constant.
//
// The root is reserved by name and implicit: it resolves as a parent and as a
// terminal ancestor in every project whether or not it is installed, and it is
// never offered to extraction merely because it is the root (design D3).
const RootTypeName = catalog.RootTypeName
