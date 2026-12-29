package translate

import "context"

// Unit identifies the bounded source position of a translation. The index is
// local to the caller: main is 0, parent/quote use depth, and article uses its
// 0-based block index (title -2, preview -1).
type Unit string

const (
	UnitStandalone Unit = "standalone"
	UnitMain       Unit = "main"
	UnitParent     Unit = "parent"
	UnitQuote      Unit = "quote"
	UnitArticle    Unit = "article"
)

type unitContextKey struct{}

type unitContext struct {
	Unit  Unit
	Index int
}

// WithUnit annotates a translation request for structured diagnostics. It does
// not change the existing request, cache, or cancellation semantics.
func WithUnit(ctx context.Context, unit Unit, index int) context.Context {
	switch unit {
	case UnitMain, UnitParent, UnitQuote, UnitArticle:
	default:
		unit, index = UnitStandalone, 0
	}
	return context.WithValue(ctx, unitContextKey{}, unitContext{Unit: unit, Index: index})
}

// UnitInfo returns the server-side unit position carried by ctx.
func UnitInfo(ctx context.Context) (Unit, int, bool) {
	value, ok := ctx.Value(unitContextKey{}).(unitContext)
	return value.Unit, value.Index, ok
}

func UnitCode(unit Unit) int {
	switch unit {
	case UnitMain:
		return 1
	case UnitParent:
		return 2
	case UnitQuote:
		return 3
	case UnitArticle:
		return 4
	default:
		return 0
	}
}
