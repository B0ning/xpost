package translate

import (
	"context"
	"testing"
)

func TestWithUnitCarriesBoundedEntryPosition(t *testing.T) {
	ctx := WithUnit(context.Background(), UnitArticle, 3)
	unit, index, ok := UnitInfo(ctx)
	if !ok || unit != UnitArticle || index != 3 {
		t.Fatalf("unit = %q index=%d ok=%v", unit, index, ok)
	}
	unit, index, ok = UnitInfo(WithUnit(context.Background(), Unit("unknown"), 9))
	if !ok || unit != UnitStandalone || index != 0 {
		t.Fatalf("unknown unit = %q index=%d ok=%v", unit, index, ok)
	}
}
